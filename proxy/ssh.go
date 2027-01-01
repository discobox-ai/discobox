package proxy

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/discobox-ai/discobox/pkg/secretroute"
	"github.com/discobox-ai/discobox/proxy/internal/audit"
	"golang.org/x/crypto/ssh"
)

// The pool terminates SSH on a SOCKS connection, as it terminates TLS on a
// CONNECT (ADR 26-12-12-398 §5): to the sandbox it is the server, with a host
// certificate its SSH CA signs for the name the sandbox dialed; to the remote
// it is the client, checking the remote's host key against its own record
// and authenticating with the sandbox's bound SSH keys. Everything after
// authentication is relayed channel by channel.

const (
	// sshHandshakeTimeout bounds each side's key exchange and authentication.
	sshHandshakeTimeout = 30 * time.Second
	// sshCertificateLifetime is how long a host certificate is good for. One
	// is signed for every connection, so it needs to outlive only the
	// handshake; the margin before covers a sandbox's clock behind the pool's.
	sshCertificateLifetime = 10 * time.Minute
	sshCertificateSkew     = 5 * time.Minute
	// sshServerVersion is the identification the pool sends a sandbox.
	sshServerVersion = "SSH-2.0-discobox"
	// sshUnproven is why a session whose SOCKS connect presented no SOCKS
	// credential of the sandbox's is refused: no key is spent for it.
	sshUnproven = "the connection did not present this sandbox's SOCKS credential, which only discobox-ssh-proxy in the sandbox sends"
)

// The requests a terminated session refuses rather than relays, and records.
const (
	// The sandbox has no agent the remote should reach through the pool.
	sshAgentForwarding = "auth-agent-req@openssh.com"
	sshAgentChannel    = "auth-agent@openssh.com"
)

// A terminated session carries only what is the session's own (ADR
// 26-12-12-398 §5): the sandbox's session channels and the global requests
// that keep a connection, nothing it does not name. Every forward is refused:
// one would carry the sandbox's traffic past the pool's egress policy to
// whatever the remote can reach (ssh -L, -D, -w, and ProxyJump), or bring
// the remote's into the sandbox (ssh -R, -X).
const (
	sshForwardingRefused = "port forwarding is not available in a discobox"
	// The one channel type the sandbox opens that is carried.
	sshSessionChannel = "session"
	// Channels the sandbox opens to a destination the remote dials, whose
	// row names it.
	sshDirectTCPIP       = "direct-tcpip"
	sshDirectStreamLocal = "direct-streamlocal@openssh.com"
	// Global requests the sandbox makes for the remote to listen for it.
	sshTCPIPForward       = "tcpip-forward"
	sshStreamLocalForward = "streamlocal-forward@openssh.com"
	// A session's request for the remote's X11 clients to reach it.
	sshX11Forwarding = "x11-req"
)

// sshSandboxGlobals are the sandbox's global requests carried to the remote:
// those that keep the connection, and nothing that opens anything.
var sshSandboxGlobals = map[string]bool{
	"keepalive@openssh.com":        true,
	"no-more-sessions@openssh.com": true,
}

// sshSandboxSessionRequests are the requests on the sandbox's session
// channel carried to the remote: those that run its shell, command or
// subsystem on a terminal and steer it (RFC 4254 §6). Any other is refused
// and recorded, agent and X11 forwarding among them.
var sshSandboxSessionRequests = map[string]bool{
	"pty-req":         true,
	"env":             true,
	"shell":           true,
	"exec":            true,
	"subsystem":       true,
	"window-change":   true,
	"signal":          true,
	"break":           true,
	"eow@openssh.com": true,
}

// sshRemoteSessionRequests are the remote's requests on a session channel
// carried to the sandbox: how its command ended, and those that keep or
// pace the channel. sshRemoteGlobals are its global requests carried: a
// keepalive alone, never its host keys (hostkeys-00@openssh.com), which the
// sandbox can't prove against the session it holds, whose host key is the
// pool's.
var (
	sshRemoteSessionRequests = map[string]bool{
		"exit-status":           true,
		"exit-signal":           true,
		"eow@openssh.com":       true,
		"keepalive@openssh.com": true,
		"xon-xoff":              true,
	}
	sshRemoteGlobals = map[string]bool{
		"keepalive@openssh.com": true,
	}
)

// sshIdentitySource resolves the SSH keys a client may authenticate to a host
// with: each authorized against its binding's routes and resolved as a swap
// is. A key the client holds but may not use there is reported, with why.
type sshIdentitySource interface {
	sshSigners(ctx context.Context, clientID, host string, port int) ([]sshIdentitySigner, []sshIdentityRefusal)
}

// sshIdentitySigner is a key the client may offer, under the binding its
// audit row names: never its handle, which never leaves the pool.
type sshIdentitySigner struct {
	bindingID, secretID string
	signer              ssh.Signer
}

type sshIdentityRefusal struct {
	bindingID, secretID, reason string
}

type sshTerminator struct {
	ca      ssh.Signer
	hostKey ssh.Signer
	known   *sshKnownHosts
	keys    sshIdentitySource
	audit   *audit.Recorder
}

func newSSHTerminator(ca ssh.Signer, known *sshKnownHosts, keys sshIdentitySource, recorder *audit.Recorder) (*sshTerminator, error) {
	if ca == nil {
		return nil, errors.New("an SSH CA is required to terminate SSH")
	}
	_, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return nil, fmt.Errorf("generate SSH host key: %w", err)
	}
	hostKey, err := ssh.NewSignerFromKey(key)
	if err != nil {
		return nil, err
	}
	return &sshTerminator{ca: ca, hostKey: hostKey, known: known, keys: keys, audit: recorder}, nil
}

// sshSession is one terminated connection: who opened it and where to.
type sshSession struct {
	ctx          context.Context
	clientID     string
	host         string
	port         int
	connectionID string
	// proven is whether the SOCKS connect the session rides presented the
	// client's SOCKS credential: only then is a key spent for it, and only
	// toward host and port, which that connect named (ADR 26-12-12-398 §5).
	proven bool
	// event is the connection's SOCKS row, which every row about it copies.
	event audit.SOCKSEvent
}

func (s *sshSession) record(operation string, allowed bool, reason, detail string, fill func(*audit.SOCKSEvent)) audit.SOCKSEvent {
	event := s.event
	event.Time = time.Now().UTC()
	event.Operation = operation
	event.Allowed = allowed
	event.BlockedReason = reason
	event.Detail = detail
	if fill != nil {
		fill(&event)
	}
	return event
}

// admit reserves room for event's row before what it records goes to the remote,
// and gives event the admission, which the caller releases once the row is
// recorded. It reports false, and records the refusal, when the row would not
// fit the sandbox's audit limit: event must then not be sent (ADR 26-12-21-741
// §2). One connection carries any number of commands, so the connect's own
// admission does not cover them.
func (t *sshTerminator) admit(event *audit.SOCKSEvent) bool {
	admission, ok := t.audit.AdmitSOCKS(*event)
	if !ok {
		refused := *event
		refused.Allowed, refused.BlockedReason = false, auditLimitReason
		t.audit.RecordSOCKS(refused)
		return false
	}
	event.Admission = admission
	return true
}

// errSSHAuditLimit is what the sandbox is told when an operation of its session
// is refused because it reached its audit limit.
var errSSHAuditLimit = errors.New(auditLimitText)

// hostCertificate is a certificate for the session's host, signed by the CA.
func (t *sshTerminator) hostCertificate(host string) (ssh.Signer, error) {
	now := time.Now()
	serial := make([]byte, 8)
	if _, err := rand.Read(serial); err != nil {
		return nil, err
	}
	cert := &ssh.Certificate{
		Key:             t.hostKey.PublicKey(),
		Serial:          binary.BigEndian.Uint64(serial),
		CertType:        ssh.HostCert,
		KeyId:           "discobox pool for " + host,
		ValidPrincipals: []string{host},
		ValidAfter:      uint64(now.Add(-sshCertificateSkew).Unix()),
		ValidBefore:     uint64(now.Add(sshCertificateLifetime).Unix()),
	}
	if err := cert.SignCert(rand.Reader, t.ca); err != nil {
		return nil, fmt.Errorf("sign SSH host certificate: %w", err)
	}
	return ssh.NewCertSigner(cert, t.hostKey)
}

// serve terminates the SSH session the sandbox opened on client toward
// remote, which the proxy has already dialed, and relays it until either end
// closes. It closes both.
func (t *sshTerminator) serve(s *sshSession, client, remote net.Conn) {
	defer client.Close()
	defer remote.Close()
	certificate, err := t.hostCertificate(s.host)
	if err != nil {
		t.audit.RecordSOCKS(s.record("ssh-session", false, err.Error(), "", nil))
		return
	}
	var upstream *sshUpstream
	var once sync.Once
	var upstreamErr error
	refused := false
	config := &ssh.ServerConfig{
		// The mTLS client certificate names the sandbox, but anything that
		// reaches the pool with it does: a build step, a nested container, or
		// one relaying the sandbox's own SSH stream. What proves the sandbox
		// is the SOCKS connect this session rides, which presented the
		// credential only the sandbox's user reads and discobox-ssh-proxy
		// alone sends (ADR 26-12-12-398 §5). So the sandbox signs in with
		// "none", and the pool reaches the remote as the user it names only
		// on a proven connect, toward the host and port that connect named.
		// No other method is offered: whatever else the sandbox's SSH would
		// send proves nothing more.
		NoClientAuth: true,
		NoClientAuthCallback: func(meta ssh.ConnMetadata) (*ssh.Permissions, error) {
			if !s.proven {
				refused = true
				err := errors.New(sshUnproven)
				return nil, &ssh.BannerError{Err: err, Message: "discobox: " + sshUnproven + "\n"}
			}
			once.Do(func() { upstream, upstreamErr = t.dialUpstream(s, remote, meta.User()) })
			if upstreamErr != nil {
				return nil, &ssh.BannerError{Err: upstreamErr, Message: "discobox: " + upstreamErr.Error() + "\n"}
			}
			return nil, nil
		},
		ServerVersion: sshServerVersion,
	}
	config.AddHostKey(certificate)
	_ = client.SetDeadline(time.Now().Add(2 * sshHandshakeTimeout))
	conn, channels, requests, err := ssh.NewServerConn(client, config)
	if err != nil {
		if upstream != nil {
			_ = upstream.conn.Close()
		}
		// A session on a connect that proved nothing is what a build step,
		// a nested container or a relay of the sandbox's stream reaching the
		// pool looks like: its row says so.
		if refused {
			t.audit.RecordSOCKS(s.record("ssh-session", false, sshUnproven, "", nil))
		}
		return
	}
	_ = client.SetDeadline(time.Time{})
	defer conn.Close()
	defer upstream.conn.Close()
	go t.relayGlobal(requests, upstream.conn, func(req *ssh.Request) bool { return t.sandboxGlobal(s, req) })
	go t.relayGlobal(upstream.requests, conn, func(req *ssh.Request) bool { return !sshRemoteGlobals[req.Type] })
	go t.relayChannels(s, channels, upstream.conn, true)
	go t.relayChannels(s, upstream.channels, conn, false)
	// Either end going ends the session: the other is closed by the defers,
	// which ends the relays.
	done := make(chan struct{}, 2)
	go func() { _ = conn.Wait(); done <- struct{}{} }()
	go func() { _ = upstream.conn.Wait(); done <- struct{}{} }()
	<-done
}

// sshUpstream is the pool's own session with the remote.
type sshUpstream struct {
	conn     ssh.Conn
	channels <-chan ssh.NewChannel
	requests <-chan *ssh.Request
}

// dialUpstream runs the key exchange with the remote over the connection the
// proxy dialed, checks its host key, and authenticates as user with the
// client's SSH keys for the host. Its error is what the sandbox is told.
//
// The keys are resolved only once the remote's host key has been checked
// (ADR 26-12-12-398 §5), and a row records each key that was offered to the
// remote, accepted or not: x/crypto offers keys in turn and stops at the
// first the remote accepts, so a key after it is never offered and has no
// row. A key the client holds but may not use there is recorded only when no
// key was offered at all, as why the session was refused.
//
// The host key's row, the sign-in's and each key's are admitted first (admit). The remote can
// ask for its host key to be checked again at any time, and each check is a row,
// so a check past the audit limit ends the session.
func (t *sshTerminator) dialUpstream(s *sshSession, remote net.Conn, user string) (*sshUpstream, error) {
	address := sshAddress(s.host, s.port)
	var hostKeyErr error
	hostKeyChecked := false
	signingIn := false
	callback := func(_ string, _ net.Addr, key ssh.PublicKey) error {
		hostKeyChecked = true
		// sshHostRecorded is the longest verdict.
		event := s.record("ssh-host-key", true, "", string(sshHostRecorded), func(e *audit.SOCKSEvent) {
			e.HostKeyFingerprint = ssh.FingerprintSHA256(sshHostPlainKey(key))
		})
		if !t.admit(&event) {
			hostKeyErr = errSSHAuditLimit
			return hostKeyErr
		}
		defer event.Admission.Release()
		verdict, err := t.known.check(address, key)
		hostKeyErr = err
		event.Allowed, event.Detail = err == nil, string(verdict)
		if err != nil {
			event.BlockedReason = err.Error()
		}
		t.audit.RecordSOCKS(event)
		if err != nil || signingIn {
			return err
		}
		// The remote is sent the user name next, before any key is resolved:
		// x/crypto first asks to sign in with "none". This row keeps the name
		// whole whatever becomes of the keys.
		signIn := s.record("ssh-session", true, "", user, nil)
		if !t.admit(&signIn) {
			hostKeyErr = errSSHAuditLimit
			return hostKeyErr
		}
		defer signIn.Admission.Release()
		signingIn = true
		t.audit.RecordSOCKS(signIn)
		return nil
	}
	var mu sync.Mutex
	var identities []*recordingSigner
	var refusals []sshIdentityRefusal
	resolved := false
	var limitErr error
	keys := func() ([]ssh.Signer, error) {
		mu.Lock()
		defer mu.Unlock()
		if !resolved {
			resolved = true
			var signers []sshIdentitySigner
			signers, refusals = t.keys.sshSigners(s.ctx, s.clientID, s.host, s.port)
			for _, identity := range signers {
				event := s.record("ssh-auth", true, "", user, func(e *audit.SOCKSEvent) {
					e.BindingID, e.SecretID = identity.bindingID, identity.secretID
				})
				if !t.admit(&event) {
					limitErr = errSSHAuditLimit
					break
				}
				identities = append(identities, &recordingSigner{Signer: identity.signer, identity: identity, event: event})
			}
		}
		if limitErr != nil {
			return nil, limitErr
		}
		out := make([]ssh.Signer, 0, len(identities))
		for _, identity := range identities {
			out = append(out, identity)
		}
		return out, nil
	}
	config := &ssh.ClientConfig{
		User:              user,
		HostKeyCallback:   callback,
		HostKeyAlgorithms: t.known.algorithms(address),
		Auth:              []ssh.AuthMethod{ssh.PublicKeysCallback(keys)},
		Timeout:           sshHandshakeTimeout,
	}
	_ = remote.SetDeadline(time.Now().Add(sshHandshakeTimeout))
	conn, channels, requests, err := ssh.NewClientConn(remote, address, config)
	_ = remote.SetDeadline(time.Time{})
	mu.Lock()
	defer mu.Unlock()
	offered := 0
	for _, identity := range identities {
		defer identity.event.Admission.Release()
		if !identity.wasOffered() {
			continue
		}
		offered++
		accepted := err == nil && identity.wasSigned()
		reason := ""
		switch {
		case accepted:
		case err != nil && !strings.Contains(err.Error(), "unable to authenticate"):
			reason = "the session ended before the remote accepted a key"
		default:
			reason = "the remote did not accept this key"
		}
		event := identity.event
		event.Time, event.Allowed, event.BlockedReason = time.Now().UTC(), accepted, reason
		t.audit.RecordSOCKS(event)
	}
	if err != nil && offered == 0 {
		for _, refusal := range refusals {
			t.audit.RecordSOCKS(s.record("ssh-auth", false, refusal.reason, user, func(e *audit.SOCKSEvent) {
				e.BindingID, e.SecretID = refusal.bindingID, refusal.secretID
			}))
		}
	}
	switch {
	case err == nil:
		return &sshUpstream{conn: conn, channels: channels, requests: requests}, nil
	case hostKeyErr != nil:
		return nil, hostKeyErr
	case limitErr != nil:
		return nil, limitErr
	case !hostKeyChecked || !resolved:
		return nil, fmt.Errorf("could not open an SSH session with %s: %w", address, err)
	case len(identities) == 0 && len(refusals) == 0:
		return nil, fmt.Errorf("this discobox holds no SSH key for %s. Ask for one with: %s", s.host, secretroute.SSHKeyRequest(s.host, s.port))
	case len(identities) == 0:
		return nil, fmt.Errorf("no SSH key this discobox holds may be used for %s: %s", s.host, refusals[0].reason)
	default:
		return nil, fmt.Errorf("%s accepted none of the SSH keys this discobox holds for it, as user %q", s.host, user)
	}
}

// recordingSigner is one of the client's keys as the remote saw it: offered
// once x/crypto reads its public key to offer it, signed with once the
// remote said it would take it.
type recordingSigner struct {
	ssh.Signer
	identity sshIdentitySigner
	// event is the key's row, admitted before the key can be offered.
	event   audit.SOCKSEvent
	mu      sync.Mutex
	offered bool
	signed  bool
}

func (s *recordingSigner) PublicKey() ssh.PublicKey {
	s.mu.Lock()
	s.offered = true
	s.mu.Unlock()
	return s.Signer.PublicKey()
}

func (s *recordingSigner) wasOffered() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.offered
}

func (s *recordingSigner) wasSigned() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.signed
}

func (s *recordingSigner) markSigned() {
	s.mu.Lock()
	s.signed = true
	s.mu.Unlock()
}

func (s *recordingSigner) Sign(r io.Reader, data []byte) (*ssh.Signature, error) {
	s.markSigned()
	return s.Signer.Sign(r, data)
}

func (s *recordingSigner) SignWithAlgorithm(r io.Reader, data []byte, algorithm string) (*ssh.Signature, error) {
	s.markSigned()
	if signer, ok := s.Signer.(ssh.AlgorithmSigner); ok {
		return signer.SignWithAlgorithm(r, data, algorithm)
	}
	return s.Signer.Sign(r, data)
}

// relayGlobal carries one side's global requests to the other, and its
// answers back. A request refuse refuses is answered no and not carried.
func (t *sshTerminator) relayGlobal(in <-chan *ssh.Request, out ssh.Conn, refuse func(*ssh.Request) bool) {
	for req := range in {
		if refuse(req) {
			if req.WantReply {
				_ = req.Reply(false, nil)
			}
			continue
		}
		ok, payload, err := out.SendRequest(req.Type, req.WantReply, req.Payload)
		if req.WantReply {
			if err != nil {
				ok, payload = false, nil
			}
			_ = req.Reply(ok, payload)
		}
	}
}

// relayChannels opens each channel one side opens on the other, with the
// same type and data, and relays it. fromSandbox says the channels are the
// sandbox's, of which a session alone is carried; the remote's are all
// refused.
func (t *sshTerminator) relayChannels(s *sshSession, in <-chan ssh.NewChannel, out ssh.Conn, fromSandbox bool) {
	for incoming := range in {
		// Every channel the remote opens is for something forwarded to the
		// sandbox (an agent, a listener, X11), which the pool never grants;
		// of the sandbox's, only a session is carried.
		kind := incoming.ChannelType()
		if !fromSandbox {
			if kind == sshAgentChannel {
				_ = incoming.Reject(ssh.Prohibited, "agent forwarding is not available in a discobox")
			} else {
				_ = incoming.Reject(ssh.Prohibited, sshForwardingRefused)
			}
			continue
		}
		if kind != sshSessionChannel {
			t.audit.RecordSOCKS(s.record("ssh-port-forwarding", false, sshForwardingRefused, sshForwardTarget(kind, incoming.ExtraData()), nil))
			_ = incoming.Reject(ssh.Prohibited, sshForwardingRefused)
			continue
		}
		go t.relayChannel(s, incoming, out)
	}
}

// relayChannel carries one of the sandbox's session channels: the requests
// each side names on it (sshSandboxSessionRequests, sshRemoteSessionRequests),
// and its data.
func (t *sshTerminator) relayChannel(s *sshSession, incoming ssh.NewChannel, out ssh.Conn) {
	far, farRequests, err := out.OpenChannel(incoming.ChannelType(), incoming.ExtraData())
	if err != nil {
		var refused *ssh.OpenChannelError
		if errors.As(err, &refused) {
			_ = incoming.Reject(refused.Reason, refused.Message)
		} else {
			_ = incoming.Reject(ssh.ConnectionFailed, err.Error())
		}
		return
	}
	near, nearRequests, err := incoming.Accept()
	if err != nil {
		_ = far.Close()
		return
	}
	// A request is answered on the channel it came on, by the direction that
	// carries it, while the other direction may be closing that channel: a
	// remote that answers an exec and then closes at once would otherwise
	// have its close reach the sandbox before its answer, which the sandbox
	// reads as the session lost. So each channel's answers hold its read
	// lock while owed, and its close waits for them.
	var nearAnswers, farAnswers sync.RWMutex
	// Each direction ends with its data, its extended data and its requests
	// all carried, and only then closes the far channel: a remote's exit
	// status is a request that may come after its last data.
	pipe := func(from, to ssh.Channel, requests <-chan *ssh.Request, judge func(*ssh.Request) bool, fromAnswers, toAnswers *sync.RWMutex) {
		// EOF ends data and extended data alike, so it is sent once both
		// are carried.
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			_, _ = io.Copy(to, from)
		}()
		go func() {
			defer wg.Done()
			_, _ = io.Copy(to.Stderr(), from.Stderr())
		}()
		eof := make(chan struct{})
		go func() {
			wg.Wait()
			_ = to.CloseWrite()
			close(eof)
		}()
		for req := range requests {
			fromAnswers.RLock()
			if !judge(req) {
				if req.WantReply {
					_ = req.Reply(false, nil)
				}
				fromAnswers.RUnlock()
				continue
			}
			ok, err := to.SendRequest(req.Type, req.WantReply, req.Payload)
			if req.WantReply {
				_ = req.Reply(ok && err == nil, nil)
			}
			fromAnswers.RUnlock()
		}
		<-eof
		toAnswers.Lock()
		_ = to.Close()
		toAnswers.Unlock()
	}
	go pipe(near, far, nearRequests, func(req *ssh.Request) bool { return t.sandboxRequest(s, req) }, &nearAnswers, &farAnswers)
	pipe(far, near, farRequests, func(req *ssh.Request) bool { return sshRemoteSessionRequests[req.Type] }, &farAnswers, &nearAnswers)
}

// sandboxRequest judges a request on one of the sandbox's channels: only
// sshSandboxSessionRequests are carried, a command recorded before it is (the
// recorder redacts the client's raw values from it), and any other is refused
// and recorded. A command whose row would pass the audit limit is refused.
func (t *sshTerminator) sandboxRequest(s *sshSession, req *ssh.Request) bool {
	if !sshSandboxSessionRequests[req.Type] {
		t.refuseRequest(s, req.Type)
		return false
	}
	switch req.Type {
	case "exec", "subsystem":
		// A request whose command can't be read is refused, not carried
		// unrecorded: a remote reading only its leading string would run a
		// command the audit never saw.
		var command struct{ Value string }
		if err := ssh.Unmarshal(req.Payload, &command); err != nil {
			t.audit.RecordSOCKS(s.record("ssh-"+req.Type, false, "the request's command could not be read", "", nil))
			return false
		}
		event := s.record("ssh-"+req.Type, true, "", command.Value, nil)
		if !t.admit(&event) {
			return false
		}
		defer event.Admission.Release()
		t.audit.RecordSOCKS(event)
	}
	return true
}

// sandboxGlobal reports whether a global request of the sandbox's is
// refused: all but sshSandboxGlobals, each recorded.
func (t *sshTerminator) sandboxGlobal(s *sshSession, req *ssh.Request) bool {
	if sshSandboxGlobals[req.Type] {
		return false
	}
	if req.Type == sshTCPIPForward || req.Type == sshStreamLocalForward {
		// A request for the remote to listen for the sandbox (ssh -R).
		t.audit.RecordSOCKS(s.record("ssh-port-forwarding", false, sshForwardingRefused, sshForwardTarget(req.Type, req.Payload), nil))
		return true
	}
	t.refuseRequest(s, req.Type)
	return true
}

// refuseRequest records a request of the sandbox's the session does not
// carry: agent forwarding and X11 forwarding by the rows that name them, and
// any other by its type.
func (t *sshTerminator) refuseRequest(s *sshSession, kind string) {
	switch kind {
	case sshAgentForwarding:
		t.audit.RecordSOCKS(s.record("ssh-agent-forwarding", false, "agent forwarding is not available in a discobox", "", nil))
	case sshX11Forwarding:
		t.audit.RecordSOCKS(s.record("ssh-port-forwarding", false, sshForwardingRefused, "x11", nil))
	default:
		t.audit.RecordSOCKS(s.record("ssh-request", false, "the request is not carried in a discobox", kind, nil))
	}
}

// sshForwardTarget is what a forward names, for its audit row: the host and
// port a direct-tcpip channel asks the remote to dial or a tcpip-forward to
// listen on, the socket path of their streamlocal forms, or the channel type
// of any other kind (a tun@openssh.com tunnel). A request too short to read
// names nothing, and is refused all the same.
func sshForwardTarget(kind string, payload []byte) string {
	switch kind {
	case sshDirectTCPIP, sshTCPIPForward:
		var target struct {
			Host string
			Port uint32
			Rest []byte `ssh:"rest"`
		}
		if ssh.Unmarshal(payload, &target) == nil {
			return net.JoinHostPort(target.Host, strconv.FormatUint(uint64(target.Port), 10))
		}
	case sshDirectStreamLocal, sshStreamLocalForward:
		var target struct {
			Path string
			Rest []byte `ssh:"rest"`
		}
		if ssh.Unmarshal(payload, &target) == nil {
			return target.Path
		}
	default:
		return kind
	}
	return ""
}

// sshDestination is the host and port a SOCKS connect named, as the record
// and the certificate name them.
func sshDestination(addr string) (string, int, error) {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return "", 0, err
	}
	n, err := strconv.Atoi(port)
	if err != nil {
		return "", 0, err
	}
	return host, n, nil
}
