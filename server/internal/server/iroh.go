package server

import (
	"context"
	"fmt"
	"log"
	"net/netip"

	"github.com/discobox-ai/discobox/pkg/endpoint"
	"github.com/discobox-ai/discobox/server/internal/config"
	"github.com/discobox-ai/discobox/server/internal/encryption"
	"github.com/discobox-ai/discobox/server/internal/irohd"
	"github.com/discobox-ai/discobox/server/internal/services"
)

// configureIroh loads this server's identity and, when any listen endpoint
// asks for one, installs its iroh endpoint and admission policy.
//
// The identity is loaded on every start, whatever the server listens on
// (ADR 0117): an ed25519 key kept sealed in the database (ADR 26-11-24-664),
// whose public half is the peer ID `GET /api/server/peer` serves (ADR 0098).
// Loading it binds nothing. What is skipped without an iroh endpoint is the
// endpoint — the native library, the UDP socket, the relay — none of which a
// server that was not asked to serve iroh should open.
//
// It runs once the database and keyring are open and before the iroh
// endpoints bind, because binding them needs the identity.
func configureIroh(ctx context.Context, keys irohd.KeyStore, keyring *encryption.Keyring, dataDir string, irohEndpoints []string, settings config.IrohSettings) (*irohd.Admission, endpoint.IrohID, *irohd.ListenerWatch, error) {
	key, err := irohd.LoadOrCreateEndpointKey(ctx, keys, keyring, dataDir)
	if err != nil {
		return nil, endpoint.IrohID{}, nil, fmt.Errorf("server identity key: %w", err)
	}
	id, err := irohd.EndpointID(key)
	if err != nil {
		return nil, endpoint.IrohID{}, nil, fmt.Errorf("server peer ID: %w", err)
	}
	// Printed on every start, and before the iroh endpoint binds: for the one
	// caller GET /peer cannot serve — a client whose only transport is the
	// endpoint it is trying to find (ADR 0052 §6) — and for an operator
	// comparing it against what a client recorded. Every other caller asks for
	// it (ADR 0098).
	log.Printf("this server's peer ID is %s", id)
	if len(irohEndpoints) == 0 {
		return nil, id, nil, nil
	}
	level, err := endpoint.ParseIrohLogLevel(settings.LogLevel)
	if err != nil {
		return nil, endpoint.IrohID{}, nil, fmt.Errorf("iroh.logLevel: %w", err)
	}
	// Ahead of everything else, so a failure to load the library or bind the
	// socket is itself logged at the level that was asked for. log.Writer() is
	// this server's own log destination, which for an autolaunched server is
	// the file `discobox admin server logs` prints.
	if err := endpoint.SetIrohLogging(level, log.Writer()); err != nil {
		return nil, endpoint.IrohID{}, nil, fmt.Errorf("configure iroh logging: %w", err)
	}
	bindAddrs, preferredBindAddrs, err := irohBindAddrs(dataDir, settings)
	if err != nil {
		return nil, endpoint.IrohID{}, nil, err
	}
	// Built here and handed its store once NewApp returns, where ADR 0095 §4
	// (enrolled iroh IDs) puts the managed layer's arrival; the store it is
	// handed is the one the server's identity is read through, on the
	// current-read handle. Both layers are consulted per connection, and
	// again per request by auth.IrohPeerAuthenticator, rather than cached, so
	// enrolling or revoking takes effect without a
	// restart — the contract sshd's authorized_keys has. Revoking also ends
	// what the peer holds open (auth.HoldIrohPeerRequests).
	admission := irohd.NewAdmission(dataDir)
	// Once, here, where somebody who has just upgraded is reading.
	irohd.LogAuthorizedIDProblems(dataDir)
	if err := endpoint.ConfigureIroh(endpoint.IrohConfig{
		SecretKey: key,
		Authorize: admission.Authorize,
		// Empty keeps n0's public relays, which are free but rate-limited and
		// carry no uptime guarantee. A deployment on its own relays has to
		// configure its clients too: the address carries a peer ID and does
		// not name ours (ADR 0096 §6, configuration file).
		RelayURLs: settings.RelayURLs,
		// Set, exactly these sockets, and a bind failure fails startup:
		// there is no fallback to a port nobody published.
		BindAddrs:          bindAddrs,
		PreferredBindAddrs: preferredBindAddrs,
		Bound: func(sockets []netip.AddrPort) {
			if err := irohd.RememberSockets(dataDir, preferredBindAddrs, sockets); err != nil {
				log.Printf("iroh: could not remember this server's sockets for the next start: %v", err)
			}
		},
	}); err != nil {
		return nil, endpoint.IrohID{}, nil, fmt.Errorf("configure iroh: %w", err)
	}
	watch := irohd.NewListenerWatch()
	watch.Start(ctx)
	return admission, id, watch, nil
}

// irohBindAddrs is which sockets the endpoint binds and which it tries
// first.
//
// Unset, iroh's own wildcard sockets, preferring the ports of the last start
// so the clients that remembered them can still dial this server directly
// after a restart. Set, exactly the configured sockets and no preference: a
// preferred socket is tried first, so a remembered port would win over the
// one the operator named, which is the only one anything was told to reach.
// The configuration was validated when it loaded; it is parsed again here
// because it keeps the addresses as the operator wrote them.
func irohBindAddrs(dataDir string, settings config.IrohSettings) (bind, preferred []netip.AddrPort, err error) {
	bind, err = settings.BindAddrPorts()
	if err != nil {
		return nil, nil, err
	}
	if len(bind) > 0 {
		return bind, nil, nil
	}
	return nil, irohd.LoadSockets(dataDir), nil
}

// splitIrohEndpoints separates the listen endpoints iroh serves from the
// rest, which bind before the database opens.
func splitIrohEndpoints(listen []string) (others, iroh []string) {
	for _, raw := range listen {
		if config.IsIrohEndpoint(raw) {
			iroh = append(iroh, raw)
		} else {
			others = append(others, raw)
		}
	}
	return others, iroh
}

// irohFallbackURL renders a listener's address with this host's direct socket
// addresses attached, and reports an error for every other scheme so the
// caller can simply not print one.
//
// It is printed beside the address rather than instead of it. The address is
// what an operator reads, pastes and enrolls; this is what a peer dials when
// discovery cannot resolve that address — a deployment with no route to a
// discovery service, or two peers on one host that should not wait for one
// (ADR 0097 §3).
func irohFallbackURL(display string) (string, error) {
	parsed, err := endpoint.Parse(display)
	if err != nil {
		return "", err
	}
	if parsed.Scheme != "iroh" {
		return "", fmt.Errorf("endpoint %q is not reached over iroh", display)
	}
	return endpoint.LocalIrohFallbackURL()
}

// irohListenerService is how GET /api/server/peer answers what this server's listener is
// doing right now, as opposed to who it is.
//
// It is a func rather than a value because that is the difference that matters:
// the peer ID is loaded once and cannot change, while whether the listener has
// a relay changes underneath a running server and is exactly the thing nobody
// could see. A server with no iroh endpoint returns nil, and the API reports
// nothing rather than a listener that is down.
func irohListenerService(watch *irohd.ListenerWatch) services.IrohListenerService {
	if watch == nil {
		return nil
	}
	return func() (services.IrohListener, bool) {
		state, since, read := watch.State()
		if !read {
			return services.IrohListener{}, false
		}
		return services.IrohListener{
			Online:      state.Online,
			HomeRelay:   state.HomeRelay,
			Since:       since,
			Sockets:     joinAddrPorts(state.Sockets),
			DirectAddrs: state.DirectAddrs,
		}, true
	}
}

func joinAddrPorts(addrs []netip.AddrPort) []string {
	out := make([]string, 0, len(addrs))
	for _, addr := range addrs {
		out = append(out, addr.String())
	}
	return out
}

// serverPeer is what GET /api/server/peer answers with. A server that never configured an
// iroh endpoint reports no ID rather than a zero one: the peer ID form of the
// zero key is a real-looking address that reaches nothing.
func serverPeer(id endpoint.IrohID) services.ServerPeer {
	if id.IsZero() {
		return services.ServerPeer{}
	}
	return services.ServerPeer{ID: id.String()}
}
