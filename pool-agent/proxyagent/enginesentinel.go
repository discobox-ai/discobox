package proxyagent

import (
	"context"
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"slices"
	"strings"
	"sync"

	"github.com/discobox-ai/vm/pkg/machine"

	"github.com/discobox-ai/discobox/pkg/layout"
	"github.com/discobox-ai/discobox/pkg/secretroute"
	"github.com/discobox-ai/discobox/proxy"
	"github.com/discobox-ai/discobox/proxy/bridge"
)

// engineProxyURL is where the engine, and a bound source pull's GitProxy,
// reach the pool's proxy: on this machine, at ListenAddress's port, verified
// as ServerName.
const engineProxyURL = "https://127.0.0.1:17080"

// EngineSentinel is how a machine pool's engine calls its driver's service when
// the provisioning key file holds a sentinel for the driver's key (ADR
// 26-11-11-080 §9): every connection to a host the driver sends the key to
// goes through the pool's proxy, as the engine's own client
// (EngineClientID), and the proxy swaps the provider's key in at
// the place the driver declares it goes. The sentinel is registered with the
// proxy, held to a grant of those places alone.
//
// Every other connection the driver makes (Archil's process WebSocket, at a
// host each connection names) is dialed direct, never through the proxy: it
// carries no key, and its URL carries a credential the audit must not keep.
// The engine trusts the proxy's MITM CA beside the system's roots, restated
// with name constraints for the hosts the key goes to (ConstrainedMITMCA): a
// driver is given one set of roots, and a certificate the proxy's CA signs
// for any other host is believed by none of the engine's connections.
type EngineSentinel struct {
	root              layout.Root
	projectID, poolID string
	hosts             []string
	grants            []secretroute.Grant
	// RootCAs are what the engine trusts: the system's roots and the
	// pool proxy's MITM CA.
	RootCAs *x509.CertPool
	proxy   *bridge.Dialer
	direct  net.Dialer
	// registered is the sentinel last registered with the proxy.
	registerMu sync.Mutex
	registered string
}

// NewEngineSentinel reads where the pool's driver sends a key of the form of
// the sentinel source holds (disco-vm's SecretSends, under the provider's
// configuration the bootstrap carries), and issues the engine's client
// certificate. The server places the sentinel before it starts the agent.
func NewEngineSentinel(ctx context.Context, root layout.Root, projectID, poolID, driver string, driverConfig []byte, source machine.KeySource) (*EngineSentinel, error) {
	key, err := source(ctx)
	if err != nil {
		return nil, err
	}
	sentinel, err := sentinelOf(key)
	if err != nil {
		return nil, err
	}
	return newEngineSentinel(root, projectID, poolID, driver, driverConfig, sentinel, engineProxyURL)
}

func newEngineSentinel(root layout.Root, projectID, poolID, driver string, driverConfig []byte, sentinel, proxyURL string) (*EngineSentinel, error) {
	sends, err := DriverKeySends(driver, driverConfig, sentinel)
	if err != nil {
		return nil, err
	}
	routes, hosts, err := sendRoutes(sends)
	if err != nil {
		return nil, fmt.Errorf("the %s driver's key: %w", driver, err)
	}
	material, err := EnsureEngineMaterial(root, projectID, poolID)
	if err != nil {
		return nil, err
	}
	bundle, err := PrepareBundle(root, projectID, poolID)
	if err != nil {
		return nil, err
	}
	// The proxy's MITM CA, restated to vouch for the hosts the key goes to
	// alone (ADR 26-11-11-080 §9: the engine trusts the proxy's CA for those
	// hosts alone).
	system, err := x509.SystemCertPool()
	if err != nil {
		system = x509.NewCertPool()
	}
	roots, err := engineRoots(system, bundle, hosts)
	if err != nil {
		return nil, err
	}
	dialer, err := bridge.NewDialer(bridge.DialConfig{
		URL:            proxyURL,
		ServerName:     ServerName,
		MTLSCAPath:     material.MTLSCAPath,
		ClientCertPath: material.ClientCertPath,
		ClientKeyPath:  material.ClientKeyPath,
	})
	if err != nil {
		return nil, fmt.Errorf("the pool proxy's dialer: %w", err)
	}
	k := &EngineSentinel{
		root:      root,
		projectID: projectID,
		poolID:    poolID,
		hosts:     hosts,
		grants:    []secretroute.Grant{{Lists: [][]secretroute.Route{routes}}},
		RootCAs:   roots,
		proxy:     dialer,
	}
	return k, nil
}

// DriverKeySends is where a driver sends its one secret, its key, when the
// secret is of key's form, under a configuration (disco-vm's SecretSends): the
// places a pool's proxy swaps a sentinel for the key at, and nowhere else (ADR
// 26-11-11-080 §9, ADR 26-12-23-322 §3). A driver with no secret or more than
// one, one that sends a key of this form nowhere, or one that sends it to
// hosts its service names only at run time (Listed), which no route can name,
// has no such place, and takes no sentinel. The server decides by it, with the
// provider's key, whether a driver's pools can hold a sentinel and which hosts
// it resolves the key for; the pool agent, with the sentinel, which is shaped
// like the key, the routes its engine's sentinel is held to.
func DriverKeySends(driver string, config []byte, key string) ([]machine.SecretSend, error) {
	all, err := machine.SecretSends(driver, config)
	if err != nil {
		return nil, fmt.Errorf("where the %s driver sends its key: %w", driver, err)
	}
	if len(all) != 1 {
		return nil, fmt.Errorf("the %s driver takes %d secrets, and a sentinel stands for one key", driver, len(all))
	}
	var sends []machine.SecretSend
	for _, declared := range all {
		sends = sendsOf(declared, key)
	}
	if len(sends) == 0 {
		return nil, fmt.Errorf("the %s driver declares no place it sends a key of this form", driver)
	}
	for _, send := range sends {
		if send.Listed {
			return nil, fmt.Errorf("the %s driver sends a key of this form to hosts its service names at run time, which no route can name", driver)
		}
	}
	return sends, nil
}

// sendsOf is the places of sends that key goes to, by disco-vm's rule for
// SecretSend.Prefix: a place with a prefix takes a key that starts with it,
// and a place with none takes a key that no other place's prefix matches.
func sendsOf(sends []machine.SecretSend, key string) []machine.SecretSend {
	var prefixed, plain []machine.SecretSend
	for _, send := range sends {
		switch {
		case send.Prefix == "":
			plain = append(plain, send)
		case strings.HasPrefix(key, send.Prefix):
			prefixed = append(prefixed, send)
		}
	}
	if len(prefixed) > 0 {
		return prefixed
	}
	return plain
}

// sendRoutes is the route list a sentinel is held to, one route per place the
// driver sends its key (disco-vm's SecretSend), and the hosts they name: its
// host names, its method, and its path, exact or, ending in "/", everything
// below it. A header send is the request's headers; a JSON field send is that
// body place, and nothing else.
func sendRoutes(sends []machine.SecretSend) ([]secretroute.Route, []string, error) {
	var routes []secretroute.Route
	var hosts []string
	for _, send := range sends {
		route := secretroute.Route{}
		for _, hostPort := range send.Hosts {
			host, _, err := net.SplitHostPort(hostPort)
			if err != nil {
				return nil, nil, fmt.Errorf("host %q: %w", hostPort, err)
			}
			host = strings.ToLower(host)
			route.Hosts = append(route.Hosts, host)
			if !slices.Contains(hosts, host) {
				hosts = append(hosts, host)
			}
		}
		if len(route.Hosts) == 0 {
			return nil, nil, fmt.Errorf("a place it is sent names no host")
		}
		if send.Method != "" {
			route.Methods = []string{strings.ToUpper(send.Method)}
		} else if send.Protocol == machine.SendGRPC {
			route.Methods = []string{"POST"}
		}
		switch {
		case send.Path == "" || send.Path == "/":
			route.Paths = []string{"/**"}
		case strings.HasSuffix(send.Path, "/"):
			route.Paths = []string{send.Path + "**"}
		default:
			route.Paths = []string{send.Path}
		}
		if send.JSONField != "" {
			pointer := "/" + strings.NewReplacer("~", "~0", "/", "~1").Replace(send.JSONField)
			route.Body = &secretroute.Body{Places: []string{pointer}}
		}
		normalized, err := secretroute.Normalize(route)
		if err != nil {
			return nil, nil, fmt.Errorf("a place it is sent: %w", err)
		}
		routes = append(routes, normalized)
	}
	return routes, hosts, nil
}

// Dial is the engine's machine.DialFunc: a connection to a host the key is
// sent to is a CONNECT through the pool's proxy; any other is direct.
func (k *EngineSentinel) Dial(ctx context.Context, network, address string) (net.Conn, error) {
	host, _, err := net.SplitHostPort(address)
	if err != nil {
		return nil, err
	}
	if !slices.Contains(k.hosts, strings.ToLower(strings.TrimSuffix(host, "."))) {
		return k.direct.DialContext(ctx, network, address)
	}
	// A certificate past its renewal point is reissued before the handshake
	// reads it.
	if _, err := EnsureEngineMaterial(k.root, k.projectID, k.poolID); err != nil {
		return nil, err
	}
	conn, err := k.proxy.Dial(ctx)
	if err != nil {
		return nil, fmt.Errorf("reach the pool's proxy for %s: %w", address, err)
	}
	tunneled, err := connectThrough(ctx, conn, address)
	if err != nil {
		_ = conn.Close()
		return nil, err
	}
	return tunneled, nil
}

// engineRoots are what the engine trusts: system, the machine's own roots,
// and the proxy's MITM CA restated for hosts alone (ConstrainedMITMCA). A
// system store that already trusts the MITM CA itself would undo that
// restriction, so it is refused, by asking whether it believes a certificate
// the MITM CA signs for a host no driver sends its key to: nothing of the
// pool's puts the CA there, but the machine's base is the provider's.
func engineRoots(system *x509.CertPool, bundle *proxy.CertificateBundle, hosts []string) (*x509.CertPool, error) {
	const probe = "engine-trust-probe.discobox.invalid"
	leaf, err := bundle.SignHost("", probe)
	if err != nil {
		return nil, err
	}
	cert, err := x509.ParseCertificate(leaf.Certificate[0])
	if err != nil {
		return nil, err
	}
	if _, err := cert.Verify(x509.VerifyOptions{Roots: system, DNSName: probe}); err == nil {
		return nil, errors.New("this machine's system trust store trusts the pool proxy's MITM CA, which would let the engine believe the proxy for any host: take it out of the machine's base")
	}
	mitm, err := bundle.ConstrainedMITMCA(hosts)
	if err != nil {
		return nil, err
	}
	roots := system.Clone()
	roots.AddCert(mitm)
	return roots, nil
}

// EngineSentinelKeyName names the provisioning key file the server places a
// sentinel in (machine.Key.Name): what tells a sentinel from a key. The
// engine registers only such a file's secret with the proxy, and calls with
// nothing else: a real key there would be written to SecretsFile, and sent
// through the proxy as it is.
const EngineSentinelKeyName = "discobox-sentinel"

// sentinelOf is the sentinel key holds, or an error for a key that is not
// one the server placed.
func sentinelOf(key machine.Key) (string, error) {
	if key.Name != EngineSentinelKeyName || key.Secret == "" {
		return "", fmt.Errorf("the provisioning key file holds no sentinel (it is not named %s), and this pool's engine calls with a sentinel alone", EngineSentinelKeyName)
	}
	return key.Secret, nil
}

// Register registers the sentinel source reads now with the pool's proxy.
// The agent calls it before the proxy unit starts, which reads SecretsFile
// as it starts, so the engine's first call through the proxy finds its
// sentinel there (Keys registers one that changes later, which the proxy's
// watcher takes up within moments).
func (k *EngineSentinel) Register(ctx context.Context, source machine.KeySource) error {
	key, err := source(ctx)
	if err != nil {
		return err
	}
	sentinel, err := sentinelOf(key)
	if err != nil {
		return err
	}
	return k.register(ctx, sentinel)
}

// Keys is source, with any sentinel it reads that is not the one registered
// with the pool's proxy registered before it is used: a pool whose record of
// its sentinel was lost may be placed another.
func (k *EngineSentinel) Keys(source machine.KeySource) machine.KeySource {
	return func(ctx context.Context) (machine.Key, error) {
		key, err := source(ctx)
		if err != nil {
			return key, err
		}
		sentinel, err := sentinelOf(key)
		if err != nil {
			return machine.Key{}, err
		}
		if err := k.register(ctx, sentinel); err != nil {
			return machine.Key{}, fmt.Errorf("register the provisioning key's sentinel with the pool's proxy: %w", err)
		}
		return key, nil
	}
}

func (k *EngineSentinel) register(ctx context.Context, sentinel string) error {
	k.registerMu.Lock()
	defer k.registerMu.Unlock()
	if sentinel == "" || sentinel == k.registered {
		return nil
	}
	if err := UpdateSandboxPolicy(ctx, k.root, k.projectID, k.poolID, EngineClientID, SandboxPolicy{Sentinels: &SandboxSentinels{
		Sentinels: []string{sentinel},
		Grants:    map[string][]secretroute.Grant{sentinel: k.grants},
	}}); err != nil {
		return err
	}
	k.registered = sentinel
	return nil
}
