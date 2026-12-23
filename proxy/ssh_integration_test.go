package proxy

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/discobox-ai/discobox/pkg/sandboxconfig"
	"github.com/discobox-ai/discobox/proxy/internal/audit"
	"github.com/discobox-ai/discobox/proxy/internal/secrets"
	"github.com/discobox-ai/x/gormdb"
	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/knownhosts"
	netproxy "golang.org/x/net/proxy"
)

// sshRemote is an SSH server standing in for a forge: it takes publickey
// authentication with one key, and answers an exec by echoing the command on
// stdout, a line on stderr, and exit status 3.
type sshRemote struct {
	addr    string
	hostKey ssh.Signer
	user    chan string
	// agentAsked is closed when a session asks for agent forwarding.
	agentAsked chan struct{}
	// ran receives each command an exec request carried.
	ran chan string
	// forwards receives the type of each forward, or request it does not
	// expect, that reached the remote, which grants every forward.
	forwards chan string
	// conns receives the remote's side of each connection, for a test that
	// opens channels and sends requests toward the box.
	conns chan ssh.Conn
	// probed receives whether the box answered yes to the request the
	// remote sends on a session that runs "probe", which the pool does not
	// carry.
	probed chan bool
	close  func()
}

// forwarded notes a forward that reached the remote, never blocking it: one
// is enough to fail the test that looks.
func (r *sshRemote) forwarded(kind string) {
	select {
	case r.forwards <- kind:
	default:
	}
}

func newSSHRemote(t *testing.T, authorized ssh.PublicKey) *sshRemote {
	t.Helper()
	return newSSHRemoteOn(t, "127.0.0.1:0", authorized, newSSHTestSigner(t))
}

// newSSHRemoteOn is a remote listening on addr whose host key is hostKey, a
// certificate's signer when the remote presents one. The listener is closed
// by its close, or when the test ends.
func newSSHRemoteOn(t *testing.T, addr string, authorized ssh.PublicKey, hostKey ssh.Signer) *sshRemote {
	t.Helper()
	listener, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	remote := &sshRemote{addr: listener.Addr().String(), hostKey: hostKey, user: make(chan string, 8), agentAsked: make(chan struct{}), ran: make(chan string, 8), forwards: make(chan string, 8), conns: make(chan ssh.Conn, 8), probed: make(chan bool, 1), close: func() { _ = listener.Close() }}
	config := &ssh.ServerConfig{
		PublicKeyCallback: func(_ ssh.ConnMetadata, key ssh.PublicKey) (*ssh.Permissions, error) {
			if authorized != nil && bytes.Equal(key.Marshal(), authorized.Marshal()) {
				return nil, nil
			}
			return nil, errors.New("unknown key")
		},
	}
	config.AddHostKey(remote.hostKey)
	var once sync.Once
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			go func() {
				server, channels, requests, err := ssh.NewServerConn(conn, config)
				if err != nil {
					return
				}
				remote.user <- server.User()
				remote.conns <- server
				go func() {
					for req := range requests {
						if req.Type != "keepalive@openssh.com" {
							remote.forwarded(req.Type)
						}
						if req.WantReply {
							_ = req.Reply(true, nil)
						}
					}
				}()
				for incoming := range channels {
					if kind := incoming.ChannelType(); kind != "session" {
						remote.forwarded(kind)
					}
					channel, requests, err := incoming.Accept()
					if err != nil {
						continue
					}
					go func() {
						defer channel.Close()
						for req := range requests {
							switch req.Type {
							case "auth-agent-req@openssh.com":
								once.Do(func() { close(remote.agentAsked) })
								_ = req.Reply(true, nil)
							case "x11-req":
								remote.forwarded(req.Type)
								_ = req.Reply(true, nil)
							case "exec":
								var command struct{ Value string }
								_ = ssh.Unmarshal(req.Payload, &command)
								remote.ran <- command.Value
								_ = req.Reply(true, nil)
								if command.Value == "probe" {
									ok, _ := channel.SendRequest("example-remote@vendor.test", true, nil)
									remote.probed <- ok
									_, _ = channel.SendRequest("keepalive@openssh.com", true, nil)
									_, _ = channel.SendRequest("exit-status", false, ssh.Marshal(struct{ Status uint32 }{0}))
									return
								}
								_, _ = fmt.Fprintf(channel, "ran: %s\n", command.Value)
								_, _ = fmt.Fprintln(channel.Stderr(), "remote says hello")
								_, _ = channel.SendRequest("exit-status", false, ssh.Marshal(struct{ Status uint32 }{3}))
								return
							default:
								remote.forwarded(req.Type)
								if req.WantReply {
									_ = req.Reply(false, nil)
								}
							}
						}
					}()
				}
			}()
		}
	}()
	return remote
}

func newSSHTestSigner(t *testing.T) ssh.Signer {
	t.Helper()
	_, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := ssh.NewSignerFromKey(key)
	if err != nil {
		t.Fatal(err)
	}
	return signer
}

func sshTestKeyPEM(t *testing.T) (ssh.Signer, string) {
	t.Helper()
	_, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := ssh.NewSignerFromKey(key)
	if err != nil {
		t.Fatal(err)
	}
	block, err := ssh.MarshalPrivateKey(key, "fixture")
	if err != nil {
		t.Fatal(err)
	}
	return signer, string(pem.EncodeToMemory(block))
}

type sshProxyFixture struct {
	server   *Server
	certs    *PreparedCertificates
	database string
	close    func()
	addr     net.Addr
}

func startSSHProxy(t *testing.T, cfg Config, resolver SecretResolver) *sshProxyFixture {
	t.Helper()
	dir := t.TempDir()
	certs, err := PrepareCertificates(PrepareOptions{
		Dir:         filepath.Join(dir, "certs"),
		ProxyURL:    "https://127.0.0.1:0",
		ServerHosts: []string{"127.0.0.1"},
		ClientIDs:   []string{"sandbox-1", "sandbox-2"},
	})
	if err != nil {
		t.Fatal(err)
	}
	database := filepath.Join(dir, "audit.db")
	cfg.ListenAddress = "127.0.0.1:0"
	cfg.AllowLoopbackDestinations = true
	cfg.CertDir = certs.Bundle.Dir
	cfg.DatabaseDSN = database
	cfg.Recording = RecordingConfig{Enabled: true, QueueSize: 64}
	if cfg.SSHKnownHostsPath == "" {
		cfg.SSHKnownHostsPath = filepath.Join(dir, "ssh_known_hosts")
	}
	server, err := NewServer(t.Context(), cfg, certs.Bundle, resolver)
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- server.ListenAndServe() }()
	closeServer := closeProxyServer(t, server, done)
	t.Cleanup(closeServer)
	return &sshProxyFixture{server: server, certs: certs, database: database, close: closeServer, addr: waitForAddr(t, server)}
}

// dial opens address through the proxy's SOCKS as client, by name,
// presenting client's SOCKS credential as discobox-ssh-proxy does.
func (f *sshProxyFixture) dial(t *testing.T, client, address string) net.Conn {
	t.Helper()
	credential, err := SOCKSCredential(f.certs.Bundle, client)
	if err != nil {
		t.Fatal(err)
	}
	conn, err := f.dialWith(t, client, address, &netproxy.Auth{User: sandboxconfig.SOCKSCredentialUser, Password: credential})
	if err != nil {
		t.Fatal(err)
	}
	return conn
}

// dialWith opens address through the proxy's SOCKS as client, presenting
// auth, or no credential when it is nil, as anything else reaching the pool
// with the sandbox's mTLS identity does (a nested container, a build step).
func (f *sshProxyFixture) dialWith(t *testing.T, client, address string, auth *netproxy.Auth) (net.Conn, error) {
	t.Helper()
	material := f.certs.Clients[client]
	cert, err := tls.LoadX509KeyPair(material.ClientCertPath, material.ClientKeyPath)
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(material.MTLSCAPath)
	if err != nil {
		t.Fatal(err)
	}
	roots := x509.NewCertPool()
	roots.AppendCertsFromPEM(data)
	dialer := &tls.Dialer{Config: &tls.Config{RootCAs: roots, Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS12}}
	socks, err := netproxy.SOCKS5("tcp", f.addr.String(), auth, socksTLSDialer{dialer})
	if err != nil {
		t.Fatal(err)
	}
	conn, err := socks.(netproxy.ContextDialer).DialContext(t.Context(), "tcp", address)
	if err != nil {
		return nil, err
	}
	t.Cleanup(func() { _ = conn.Close() })
	return conn, nil
}

// sandboxSSH is the sandbox's own client: it trusts the pool's SSH CA and
// nothing else, and signs in with "none", what OpenSSH tries first: the
// connect it rides is what proves it.
func (f *sshProxyFixture) sandboxSSH(conn net.Conn, address, user string) (*ssh.Client, error) {
	c, chans, reqs, err := f.sandboxSSHConn(conn, address, user)
	if err != nil {
		return nil, err
	}
	return ssh.NewClient(c, chans, reqs), nil
}

// sandboxSSHConn is the box's SSH connection before a client takes it: what
// the remote opens and asks of the box is the caller's to read.
func (f *sshProxyFixture) sandboxSSHConn(conn net.Conn, address, user string) (ssh.Conn, <-chan ssh.NewChannel, <-chan *ssh.Request, error) {
	return f.sandboxSSHWith(conn, address, user)
}

// sandboxSSHWith is the sandbox's SSH signing in with auth alone.
func (f *sshProxyFixture) sandboxSSHWith(conn net.Conn, address, user string, auth ...ssh.AuthMethod) (ssh.Conn, <-chan ssh.NewChannel, <-chan *ssh.Request, error) {
	ca := f.certs.Bundle.SSHCA.PublicKey()
	checker := &ssh.CertChecker{IsHostAuthority: func(auth ssh.PublicKey, _ string) bool {
		return bytes.Equal(auth.Marshal(), ca.Marshal())
	}}
	var banner strings.Builder
	c, chans, reqs, err := ssh.NewClientConn(conn, address, &ssh.ClientConfig{
		User:            user,
		Auth:            auth,
		HostKeyCallback: checker.CheckHostKey,
		BannerCallback:  func(message string) error { banner.WriteString(message); return nil },
		Timeout:         10 * time.Second,
	})
	if err != nil {
		return nil, nil, nil, fmt.Errorf("%w (banner %q)", err, banner.String())
	}
	return c, chans, reqs, nil
}

func (f *sshProxyFixture) rows(t *testing.T, client string) []audit.SOCKSConnect {
	t.Helper()
	f.close()
	pools, err := gormdb.Open(gormdb.Config{DSN: f.database})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = pools.Close() })
	var rows []audit.SOCKSConnect
	if err := pools.Read.Where("client_id = ?", client).Order("id").Find(&rows).Error; err != nil {
		t.Fatal(err)
	}
	return rows
}

func sshRemoteName(t *testing.T, remote *sshRemote) (string, string) {
	t.Helper()
	_, port, err := net.SplitHostPort(remote.addr)
	if err != nil {
		t.Fatal(err)
	}
	return "localhost", net.JoinHostPort("localhost", port)
}

// The pool terminates the sandbox's SSH: the sandbox verifies a certificate
// the pool's CA signed for the name it dialed and offers no key, and the pool
// authenticates to the remote with the bound key. A session's data, its
// stderr and its exit status come through, and the rows say what happened.
func TestSSHTerminatedSessionAuthenticatesWithTheBoundKey(t *testing.T) {
	key, keyPEM := sshTestKeyPEM(t)
	remote := newSSHRemote(t, key.PublicKey())
	f := startSSHProxy(t, Config{Secrets: SecretsConfig{Clients: []SecretClient{{ClientID: "sandbox-1", SSHHandles: map[string]string{"handle-1": "sbd-1"}}}}},
		stubResolver{value: keyPEM, secretID: "secret-1"})
	_, address := sshRemoteName(t, remote)

	client, err := f.sandboxSSH(f.dial(t, "sandbox-1", address), address, "git")
	if err != nil {
		t.Fatal(err)
	}
	if got := <-remote.user; got != "git" {
		t.Fatalf("remote saw user %q, want git", got)
	}
	session, err := client.NewSession()
	if err != nil {
		t.Fatal(err)
	}
	var stdout, stderr bytes.Buffer
	session.Stdout, session.Stderr = &stdout, &stderr
	if ok, err := session.SendRequest("auth-agent-req@openssh.com", true, nil); err != nil || ok {
		t.Fatalf("agent forwarding = %v, %v; want refused", ok, err)
	}
	err = session.Run("git-upload-pack 'owner/repo.git'")
	var exit *ssh.ExitError
	if !errors.As(err, &exit) || exit.ExitStatus() != 3 {
		t.Fatalf("run = %v, want exit status 3", err)
	}
	if stdout.String() != "ran: git-upload-pack 'owner/repo.git'\n" || stderr.String() != "remote says hello\n" {
		t.Fatalf("stdout %q, stderr %q", stdout.String(), stderr.String())
	}
	select {
	case <-remote.agentAsked:
		t.Fatal("agent forwarding reached the remote")
	default:
	}
	_ = client.Close()

	// The same remote again: its key is the one the pool recorded.
	again, err := f.sandboxSSH(f.dial(t, "sandbox-1", address), address, "git")
	if err != nil {
		t.Fatal(err)
	}
	_ = again.Close()

	got := map[string][]audit.SOCKSConnect{}
	for _, row := range f.rows(t, "sandbox-1") {
		got[row.Operation] = append(got[row.Operation], row)
	}
	fingerprint := ssh.FingerprintSHA256(remote.hostKey.PublicKey())
	if hk := got["ssh-host-key"]; len(hk) != 2 || hk[0].Detail != "recorded" || hk[1].Detail != "matched" || hk[0].HostKeyFingerprint != fingerprint {
		t.Fatalf("host key rows = %+v", hk)
	}
	if auth := got["ssh-auth"]; len(auth) != 2 || !auth[0].Allowed || auth[0].BindingID != "sbd-1" || auth[0].SecretID != "secret-1" || auth[0].Detail != "git" {
		t.Fatalf("auth rows = %+v", auth)
	}
	// The box reads its own rows: they name the key's binding, never the
	// handle the pool authenticates with.
	for _, rows := range got {
		for _, row := range rows {
			if strings.Contains(fmt.Sprintf("%+v", row), "handle-1") {
				t.Fatalf("a row names the SSH key's handle: %+v", row)
			}
		}
	}
	if exec := got["ssh-exec"]; len(exec) != 1 || exec[0].Detail != "git-upload-pack 'owner/repo.git'" {
		t.Fatalf("exec rows = %+v", exec)
	}
	if agent := got["ssh-agent-forwarding"]; len(agent) != 1 || agent[0].Allowed {
		t.Fatalf("agent rows = %+v", agent)
	}
	connect := got["connect"]
	if len(connect) != 2 || connect[0].ConnectionID == "" || connect[0].ConnectionID != got["ssh-exec"][0].ConnectionID {
		t.Fatalf("connect rows = %+v", connect)
	}
}

// A sandbox with no key for the host is refused, and told why and how to
// ask, in the banner its SSH shows; a key the remote refuses is recorded so.
func TestSSHTerminatedSessionWithoutAKeyIsRefusedWithWhy(t *testing.T) {
	key, _ := sshTestKeyPEM(t)
	_, otherPEM := sshTestKeyPEM(t)
	remote := newSSHRemote(t, key.PublicKey())
	f := startSSHProxy(t, Config{Secrets: SecretsConfig{Clients: []SecretClient{{ClientID: "sandbox-2", SSHHandles: map[string]string{"handle-2": "sbd-2"}}}}},
		stubResolver{value: otherPEM})
	host, address := sshRemoteName(t, remote)

	_, err := f.sandboxSSH(f.dial(t, "sandbox-1", address), address, "git")
	// The remote listens on a port other than 22, which the request it
	// suggests names, as --hosts would ask for port 22 alone.
	_, port, _ := net.SplitHostPort(address)
	if err == nil || !strings.Contains(err.Error(), "holds no SSH key for "+host) || !strings.Contains(err.Error(), "discobox-access request --ssh --name "+host+" --route '"+host+" ssh=auth:"+port+"'") {
		t.Fatalf("no key: %v", err)
	}
	_, err = f.sandboxSSH(f.dial(t, "sandbox-2", address), address, "git")
	if err == nil || !strings.Contains(err.Error(), "accepted none of the SSH keys") {
		t.Fatalf("wrong key: %v", err)
	}
	var refused bool
	for _, row := range f.rows(t, "sandbox-2") {
		if row.Operation == "ssh-auth" && !row.Allowed && row.BindingID == "sbd-2" && row.BlockedReason == "the remote did not accept this key" {
			refused = true
		}
	}
	if !refused {
		t.Fatal("the refused key has no row")
	}
}

// A key whose binding's routes refuse the host is not offered.
func TestSSHTerminatedSessionOffersNoKeyTheRoutesRefuse(t *testing.T) {
	key, keyPEM := sshTestKeyPEM(t)
	remote := newSSHRemote(t, key.PublicKey())
	f := startSSHProxy(t, Config{Secrets: SecretsConfig{Clients: []SecretClient{{ClientID: "sandbox-1", SSHHandles: map[string]string{"handle-1": "sbd-1"}}}}},
		stubResolver{value: keyPEM, deny: "this credential has no SSH route to localhost"})
	_, address := sshRemoteName(t, remote)
	_, err := f.sandboxSSH(f.dial(t, "sandbox-1", address), address, "git")
	if err == nil || !strings.Contains(err.Error(), "no SSH route to localhost") {
		t.Fatalf("route refusal: %v", err)
	}
	select {
	case user := <-remote.user:
		t.Fatalf("the remote authenticated %q", user)
	default:
	}
}

// A passthrough host's SSH is spliced: the sandbox sees the remote's own host
// key, not a certificate.
func TestSSHToAPassthroughHostIsSpliced(t *testing.T) {
	key, keyPEM := sshTestKeyPEM(t)
	remote := newSSHRemote(t, key.PublicKey())
	f := startSSHProxy(t, Config{
		Passthrough: PassthroughConfig{Clients: map[string][]string{"sandbox-1": {"localhost"}}},
		Secrets:     SecretsConfig{Clients: []SecretClient{{ClientID: "sandbox-1", SSHHandles: map[string]string{"handle-1": "sbd-1"}}}},
	}, stubResolver{value: keyPEM})
	_, address := sshRemoteName(t, remote)
	var seen ssh.PublicKey
	c, chans, reqs, err := ssh.NewClientConn(f.dial(t, "sandbox-1", address), address, &ssh.ClientConfig{
		User: "git",
		Auth: []ssh.AuthMethod{ssh.PublicKeys(key)},
		HostKeyCallback: func(_ string, _ net.Addr, key ssh.PublicKey) error {
			seen = key
			return nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	_ = ssh.NewClient(c, chans, reqs).Close()
	if !bytes.Equal(seen.Marshal(), remote.hostKey.PublicKey().Marshal()) {
		t.Fatalf("passthrough showed %s, want the remote's own key", seen.Type())
	}
}

// What is not SSH is spliced unread, whichever end speaks first.
func TestSOCKSSplicesWhatIsNotSSH(t *testing.T) {
	for _, tc := range []struct {
		name         string
		serverFirst  string
		clientSends  string
		serverAnswer string
	}{
		{name: "client first", clientSends: "PING\n", serverAnswer: "PONG\n"},
		{name: "server first", serverFirst: "220 ready\n", clientSends: "HELO\n", serverAnswer: "250 ok\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			listener, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			defer listener.Close()
			go func() {
				conn, err := listener.Accept()
				if err != nil {
					return
				}
				defer conn.Close()
				_, _ = io.WriteString(conn, tc.serverFirst)
				buf := make([]byte, len(tc.clientSends))
				if _, err := io.ReadFull(conn, buf); err == nil && string(buf) == tc.clientSends {
					_, _ = io.WriteString(conn, tc.serverAnswer)
				}
			}()
			f := startSSHProxy(t, Config{}, nil)
			conn := f.dial(t, "sandbox-1", listener.Addr().String())
			_ = conn.SetDeadline(time.Now().Add(10 * time.Second))
			want := tc.serverFirst + tc.serverAnswer
			if tc.serverFirst != "" {
				got := make([]byte, len(tc.serverFirst))
				if _, err := io.ReadFull(conn, got); err != nil || string(got) != tc.serverFirst {
					t.Fatalf("greeting %q, %v", got, err)
				}
				want = tc.serverAnswer
			}
			if _, err := io.WriteString(conn, tc.clientSends); err != nil {
				t.Fatal(err)
			}
			got := make([]byte, len(want))
			if _, err := io.ReadFull(conn, got); err != nil || string(got) != want {
				t.Fatalf("answer %q, %v", got, err)
			}
		})
	}
}

// The record keeps the first key a remote shows and refuses another after,
// also when another proxy of the pool recorded it.
func TestSSHKnownHostsRecordsOnFirstUse(t *testing.T) {
	path := filepath.Join(t.TempDir(), "known_hosts")
	first, err := newSSHKnownHosts(path)
	if err != nil {
		t.Fatal(err)
	}
	second, err := newSSHKnownHosts(path)
	if err != nil {
		t.Fatal(err)
	}
	key := newSSHTestSigner(t).PublicKey()
	other := newSSHTestSigner(t).PublicKey()
	if verdict, err := first.check("git.example:2222", key); err != nil || verdict != sshHostRecorded {
		t.Fatalf("first use = %s, %v", verdict, err)
	}
	if verdict, err := second.check("git.example:2222", other); err == nil || verdict != sshHostRefused {
		t.Fatalf("another key from the other proxy = %s, %v", verdict, err)
	}
	if verdict, err := second.check("git.example:2222", key); err != nil || verdict != sshHostMatched {
		t.Fatalf("the recorded key = %s, %v", verdict, err)
	}
	if verdict, err := first.check("git.example:22", other); err != nil || verdict != sshHostRecorded {
		t.Fatalf("another port = %s, %v", verdict, err)
	}
	if got := first.algorithms("git.example:2222"); strings.Join(got, ",") != ssh.KeyAlgoED25519+","+ssh.CertAlgoED25519v01 {
		t.Fatalf("algorithms = %v", got)
	}
	reopened, err := newSSHKnownHosts(path)
	if err != nil {
		t.Fatal(err)
	}
	if verdict, _ := reopened.check("git.example:22", other); verdict != sshHostMatched {
		t.Fatalf("after reopening = %s", verdict)
	}
}

// The pool's host certificate names only the host the sandbox dialed, so a
// sandbox's SSH refuses it for any other name.
func TestSSHHostCertificateNamesTheDialedHost(t *testing.T) {
	ca := newSSHTestSigner(t)
	terminator, err := newSSHTerminator(ca, &sshKnownHosts{keys: map[string][]ssh.PublicKey{}}, sshSwapperKeys{}, &audit.Recorder{})
	if err != nil {
		t.Fatal(err)
	}
	signer, err := terminator.hostCertificate("git.example")
	if err != nil {
		t.Fatal(err)
	}
	checker := &ssh.CertChecker{IsHostAuthority: func(auth ssh.PublicKey, _ string) bool {
		return bytes.Equal(auth.Marshal(), ca.PublicKey().Marshal())
	}}
	if err := checker.CheckHostKey("git.example:22", nil, signer.PublicKey()); err != nil {
		t.Fatalf("dialed host: %v", err)
	}
	if err := checker.CheckHostKey("other.example:22", nil, signer.PublicKey()); err == nil {
		t.Fatal("certificate accepted for another host")
	}
}

// handleResolver resolves each SSH handle to its own key.
type handleResolver struct {
	stubResolver
	values map[string]string
}

func (r handleResolver) Resolve(_ context.Context, req secrets.ResolveRequest) (secrets.ResolveResult, error) {
	value, ok := r.values[req.Sentinel]
	if !ok {
		return secrets.ResolveResult{}, secrets.ErrDenied
	}
	return secrets.ResolveResult{Value: value, SecretID: "secret-" + req.Sentinel, ExpiresAt: time.Now().Add(time.Hour)}, nil
}

// A key after the one the remote accepted is never offered, and has no row:
// a row says the remote was offered a key.
func TestSSHAuthRowsAreForKeysOffered(t *testing.T) {
	accepted, acceptedPEM := sshTestKeyPEM(t)
	_, laterPEM := sshTestKeyPEM(t)
	remote := newSSHRemote(t, accepted.PublicKey())
	f := startSSHProxy(t, Config{Secrets: SecretsConfig{Clients: []SecretClient{{ClientID: "sandbox-1", SSHHandles: map[string]string{"a-first": "sbd-a", "b-later": "sbd-b"}}}}},
		handleResolver{values: map[string]string{"a-first": acceptedPEM, "b-later": laterPEM}})
	_, address := sshRemoteName(t, remote)
	client, err := f.sandboxSSH(f.dial(t, "sandbox-1", address), address, "git")
	if err != nil {
		t.Fatal(err)
	}
	_ = client.Close()
	var auth []audit.SOCKSConnect
	for _, row := range f.rows(t, "sandbox-1") {
		if row.Operation == "ssh-auth" {
			auth = append(auth, row)
		}
	}
	if len(auth) != 1 || !auth[0].Allowed || auth[0].BindingID != "sbd-a" {
		t.Fatalf("auth rows = %+v, want the accepted key's alone", auth)
	}
}

// The pool spends a key only on a SOCKS connect that presented the
// sandbox's own SOCKS credential, which only its user reads and only
// discobox-ssh-proxy sends: anything else reaching the pool with the
// sandbox's mTLS identity (a build step, a nested container, or one relaying
// the sandbox's own SSH stream) opens a connect of its own, without it. A
// connect with no credential is terminated and refused before the remote is
// signed in to or a key resolved, whatever the SSH on it offers, and its row
// says why; another sandbox's credential, or one that is no credential, is
// refused at the connect.
func TestSSHSpendsNoKeyWithoutTheSandboxsSOCKSCredential(t *testing.T) {
	key, keyPEM := sshTestKeyPEM(t)
	remote := newSSHRemote(t, key.PublicKey())
	_, address := sshRemoteName(t, remote)
	var resolved atomic.Int64
	f := startSSHProxy(t, Config{Secrets: SecretsConfig{Clients: []SecretClient{{ClientID: "sandbox-1", SSHHandles: map[string]string{"handle-1": "sbd-1"}}}}},
		stubResolver{value: keyPEM, resolved: &resolved})
	for _, tc := range []struct {
		name string
		auth []ssh.AuthMethod
	}{
		{name: "none"},
		{name: "a plain key", auth: []ssh.AuthMethod{ssh.PublicKeys(newSSHTestSigner(t))}},
		{name: "the remote's own key", auth: []ssh.AuthMethod{ssh.PublicKeys(key)}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			conn, err := f.dialWith(t, "sandbox-1", address, nil)
			if err != nil {
				t.Fatal(err)
			}
			_, _, _, err = f.sandboxSSHWith(conn, address, "git", tc.auth...)
			if err == nil {
				t.Fatal("signed in")
			}
			if !strings.Contains(err.Error(), "SOCKS credential") {
				t.Fatalf("err = %v, want the banner saying why", err)
			}
		})
	}
	other, err := SOCKSCredential(f.certs.Bundle, "sandbox-2")
	if err != nil {
		t.Fatal(err)
	}
	for name, password := range map[string]string{"another sandbox's credential": other, "no credential at all": "guess"} {
		t.Run(name, func(t *testing.T) {
			if _, err := f.dialWith(t, "sandbox-1", address, &netproxy.Auth{User: sandboxconfig.SOCKSCredentialUser, Password: password}); err == nil {
				t.Fatal("connected")
			}
		})
	}
	if n := resolved.Load(); n != 0 {
		t.Fatalf("resolved %d keys for sessions that proved nothing", n)
	}
	select {
	case user := <-remote.user:
		t.Fatalf("the remote was signed in to as %q", user)
	default:
	}
	// The sandbox's own connect, with its credential, is signed in, and
	// its rows are read after: reading them closes the proxy.
	client, err := f.sandboxSSH(f.dial(t, "sandbox-1", address), address, "git")
	if err != nil {
		t.Fatal(err)
	}
	_ = client.Close()
	rows := f.rows(t, "sandbox-1")
	unproven := map[string]bool{}
	credentials := 0
	for _, row := range rows {
		switch {
		case row.Operation == "ssh-session" && row.Allowed:
			if row.Detail != "git" {
				t.Fatalf("session row = %+v", row)
			}
		case row.Operation == "ssh-session":
			if !strings.Contains(row.BlockedReason, "SOCKS credential") {
				t.Fatalf("session row = %+v", row)
			}
			unproven[row.ConnectionID] = true
		case row.Operation == "connect" && row.BlockedReason == socksCredentialRefused:
			credentials++
		}
	}
	if len(unproven) != 3 || credentials != 2 {
		t.Fatalf("%d sessions and %d credentials refused, want 3 and 2", len(unproven), credentials)
	}
	for _, row := range rows {
		if (row.Operation == "ssh-host-key" || row.Operation == "ssh-auth") && unproven[row.ConnectionID] {
			t.Fatalf("row %+v for a session that proved nothing", row)
		}
	}
}

// A key is authorized for the port the sandbox dialed as well as the host:
// an SSH route opens only the ports it names, so a key for a host's port 22
// is never spent on whatever answers at another of its ports.
func TestSSHKeyIsAuthorizedForTheDialedPort(t *testing.T) {
	key, keyPEM := sshTestKeyPEM(t)
	remote := newSSHRemote(t, key.PublicKey())
	_, address := sshRemoteName(t, remote)
	_, portText, _ := net.SplitHostPort(address)
	port, err := strconv.Atoi(portText)
	if err != nil {
		t.Fatal(err)
	}
	var asked []secrets.AuthorizeRequest
	f := startSSHProxy(t, Config{Secrets: SecretsConfig{Clients: []SecretClient{{ClientID: "sandbox-1", SSHHandles: map[string]string{"handle-1": "sbd-1"}}}}},
		stubResolver{value: keyPEM, asked: &asked})
	client, err := f.sandboxSSH(f.dial(t, "sandbox-1", address), address, "git")
	if err != nil {
		t.Fatal(err)
	}
	_ = client.Close()
	if len(asked) == 0 {
		t.Fatal("the key was never authorized")
	}
	for _, req := range asked {
		if !req.SSH || req.Host != "localhost" || req.Port != port {
			t.Fatalf("authorized %+v, want SSH to localhost:%d", req, port)
		}
	}
}

// A remote whose host key is not the recorded one is refused before any key
// is resolved, and no key is recorded as offered to it.
func TestSSHRefusedHostKeyOffersNoKey(t *testing.T) {
	key, keyPEM := sshTestKeyPEM(t)
	remote := newSSHRemote(t, key.PublicKey())
	_, address := sshRemoteName(t, remote)
	known := filepath.Join(t.TempDir(), "known_hosts")
	if err := os.WriteFile(known, []byte(knownhostsLine(t, address, newSSHTestSigner(t).PublicKey())), 0o600); err != nil {
		t.Fatal(err)
	}
	var resolved atomic.Int64
	f := startSSHProxy(t, Config{SSHKnownHostsPath: known, Secrets: SecretsConfig{Clients: []SecretClient{{ClientID: "sandbox-1", SSHHandles: map[string]string{"handle-1": "sbd-1"}}}}},
		stubResolver{value: keyPEM, resolved: &resolved})
	_, err := f.sandboxSSH(f.dial(t, "sandbox-1", address), address, "git")
	if err == nil || !strings.Contains(err.Error(), "not the one this pool recorded") {
		t.Fatalf("changed host key: %v", err)
	}
	if n := resolved.Load(); n != 0 {
		t.Fatalf("resolved %d keys for a refused host", n)
	}
	for _, row := range f.rows(t, "sandbox-1") {
		if row.Operation == "ssh-auth" {
			t.Fatalf("an auth row for a refused host: %+v", row)
		}
	}
}

func knownhostsLine(t *testing.T, address string, key ssh.PublicKey) string {
	t.Helper()
	host, port, err := net.SplitHostPort(address)
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	_, _ = fmt.Sscan(port, &n)
	return knownhosts.Line([]string{knownhosts.Normalize(sshAddress(host, n))}, key) + "\n"
}

// A remote that presents a host certificate is recorded by the key it
// certifies, so a reissued certificate still matches.
func TestSSHRemoteHostCertificateIsRecordedByItsKey(t *testing.T) {
	key, keyPEM := sshTestKeyPEM(t)
	hostKey := newSSHTestSigner(t)
	authority := newSSHTestSigner(t)
	certified := func(serial uint64) ssh.Signer {
		cert := &ssh.Certificate{Key: hostKey.PublicKey(), Serial: serial, CertType: ssh.HostCert, ValidPrincipals: []string{"localhost"}, ValidBefore: ssh.CertTimeInfinity}
		if err := cert.SignCert(rand.Reader, authority); err != nil {
			t.Fatal(err)
		}
		signer, err := ssh.NewCertSigner(cert, hostKey)
		if err != nil {
			t.Fatal(err)
		}
		return signer
	}
	remote := newSSHRemoteOn(t, "127.0.0.1:0", key.PublicKey(), certified(1))
	_, address := sshRemoteName(t, remote)
	f := startSSHProxy(t, Config{Secrets: SecretsConfig{Clients: []SecretClient{{ClientID: "sandbox-1", SSHHandles: map[string]string{"handle-1": "sbd-1"}}}}},
		stubResolver{value: keyPEM})
	client, err := f.sandboxSSH(f.dial(t, "sandbox-1", address), address, "git")
	if err != nil {
		t.Fatal(err)
	}
	_ = client.Close()
	// The same remote, its certificate reissued.
	remote.close()
	newSSHRemoteOn(t, remote.addr, key.PublicKey(), certified(2))
	again, err := f.sandboxSSH(f.dial(t, "sandbox-1", address), address, "git")
	if err != nil {
		t.Fatalf("after the certificate was reissued: %v", err)
	}
	_ = again.Close()
	var verdicts []string
	for _, row := range f.rows(t, "sandbox-1") {
		if row.Operation == "ssh-host-key" {
			if row.HostKeyFingerprint != ssh.FingerprintSHA256(hostKey.PublicKey()) {
				t.Fatalf("recorded %s, want the certified key", row.HostKeyFingerprint)
			}
			verdicts = append(verdicts, row.Detail)
		}
	}
	if strings.Join(verdicts, ",") != "recorded,matched" {
		t.Fatalf("host key verdicts = %v", verdicts)
	}
}

// A client that waits for the server's identification before sending its own
// (ssh-keyscan, a banner probe) is answered: the server's SSH- is enough to
// terminate.
func TestSSHClientThatWaitsForTheServerIsAnswered(t *testing.T) {
	remote := newSSHRemote(t, nil)
	f := startSSHProxy(t, Config{}, nil)
	_, address := sshRemoteName(t, remote)
	conn := f.dial(t, "sandbox-1", address)
	_ = conn.SetDeadline(time.Now().Add(10 * time.Second))
	line, err := bufio.NewReader(conn).ReadString('\n')
	if err != nil || !strings.HasPrefix(line, sshServerVersion) {
		t.Fatalf("identification %q, %v", line, err)
	}
}

// An exec request whose command can't be read is refused and recorded, not
// carried to a remote the audit never saw it reach.
func TestSSHUnreadableExecIsRefused(t *testing.T) {
	key, keyPEM := sshTestKeyPEM(t)
	remote := newSSHRemote(t, key.PublicKey())
	f := startSSHProxy(t, Config{Secrets: SecretsConfig{Clients: []SecretClient{{ClientID: "sandbox-1", SSHHandles: map[string]string{"handle-1": "sbd-1"}}}}},
		stubResolver{value: keyPEM})
	_, address := sshRemoteName(t, remote)
	client, err := f.sandboxSSH(f.dial(t, "sandbox-1", address), address, "git")
	if err != nil {
		t.Fatal(err)
	}
	session, err := client.NewSession()
	if err != nil {
		t.Fatal(err)
	}
	payload := append(ssh.Marshal(struct{ Value string }{"id"}), "trailing"...)
	if ok, err := session.SendRequest("exec", true, payload); err != nil || ok {
		t.Fatalf("unreadable exec = %v, %v; want refused", ok, err)
	}
	_ = client.Close()
	select {
	case command := <-remote.ran:
		t.Fatalf("the remote ran %q", command)
	default:
	}
	var refused bool
	for _, row := range f.rows(t, "sandbox-1") {
		if row.Operation == "ssh-exec" && !row.Allowed {
			refused = true
		}
	}
	if !refused {
		t.Fatal("the refused exec has no row")
	}
}

// A raw value the sandbox holds is kept out of every SSH row, its user
// included.
func TestSSHRowsAreRedactedOfRawValues(t *testing.T) {
	const rawSentinel = "raw-sentinel-0000000000000000"
	const rawValue = "rawsecretvalue1234567890"
	key, keyPEM := sshTestKeyPEM(t)
	remote := newSSHRemote(t, key.PublicKey())
	f := startSSHProxy(t, Config{Secrets: SecretsConfig{Clients: []SecretClient{{ClientID: "sandbox-1", SSHHandles: map[string]string{"handle-1": "sbd-1"}, Raw: []string{rawSentinel}}}}},
		stubResolver{value: keyPEM, raw: map[string]secrets.RawResult{rawSentinel: {Value: rawValue, SecretID: "sec_raw", BindingID: "sbd_raw"}}})
	if handed := f.server.RawSecrets(t.Context(), "sandbox-1"); len(handed) != 1 {
		t.Fatalf("raw secrets = %+v", handed)
	}
	_, address := sshRemoteName(t, remote)
	client, err := f.sandboxSSH(f.dial(t, "sandbox-1", address), address, rawValue)
	if err != nil {
		t.Fatal(err)
	}
	session, err := client.NewSession()
	if err != nil {
		t.Fatal(err)
	}
	_ = session.Run("echo " + rawValue)
	_ = client.Close()
	for _, row := range f.rows(t, "sandbox-1") {
		if strings.Contains(row.Detail+row.BlockedReason+row.Destination, rawValue) {
			t.Fatalf("a row keeps the raw value: %+v", row)
		}
	}
}

// The record keeps a certificate's key, so a reissued certificate matches
// it, and the remote is asked for that key's own type.
func TestSSHKnownHostsRecordsACertificatesKey(t *testing.T) {
	known, err := newSSHKnownHosts(filepath.Join(t.TempDir(), "known_hosts"))
	if err != nil {
		t.Fatal(err)
	}
	hostKey := newSSHTestSigner(t)
	authority := newSSHTestSigner(t)
	certificate := func(serial uint64) ssh.PublicKey {
		cert := &ssh.Certificate{Key: hostKey.PublicKey(), Serial: serial, CertType: ssh.HostCert, ValidPrincipals: []string{"git.example"}, ValidBefore: ssh.CertTimeInfinity}
		if err := cert.SignCert(rand.Reader, authority); err != nil {
			t.Fatal(err)
		}
		return cert
	}
	if verdict, err := known.check("git.example:22", certificate(1)); err != nil || verdict != sshHostRecorded {
		t.Fatalf("first certificate = %s, %v", verdict, err)
	}
	if verdict, err := known.check("git.example:22", certificate(2)); err != nil || verdict != sshHostMatched {
		t.Fatalf("reissued certificate = %s, %v", verdict, err)
	}
	if got := known.algorithms("git.example:22"); strings.Join(got, ",") != ssh.KeyAlgoED25519+","+ssh.CertAlgoED25519v01 {
		t.Fatalf("algorithms = %v", got)
	}
}

// A remote whose key changed is refused until an operator removes its line
// from the record, and then its new key is recorded on the next connect,
// with no restart of the proxy.
func TestSSHKnownHostsTakesARemovedLineWithoutARestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "known_hosts")
	known, err := newSSHKnownHosts(path)
	if err != nil {
		t.Fatal(err)
	}
	old := newSSHTestSigner(t).PublicKey()
	kept := newSSHTestSigner(t).PublicKey()
	if verdict, err := known.check("git.example:22", old); err != nil || verdict != sshHostRecorded {
		t.Fatalf("first use = %s, %v", verdict, err)
	}
	if verdict, err := known.check("other.example:22", kept); err != nil || verdict != sshHostRecorded {
		t.Fatalf("another host = %s, %v", verdict, err)
	}
	// The remote's new key is of another type, so the record must also stop
	// asking for the old one's.
	ecdsaKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	changed, err := ssh.NewSignerFromKey(ecdsaKey)
	if err != nil {
		t.Fatal(err)
	}
	if verdict, err := known.check("git.example:22", changed.PublicKey()); err == nil || verdict != sshHostRefused {
		t.Fatalf("a changed key = %s, %v", verdict, err)
	}

	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var lines []string
	for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
		if !strings.HasPrefix(line, "git.example ") {
			lines = append(lines, line)
		}
	}
	if err := os.WriteFile(path, []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	if got := known.algorithms("git.example:22"); got != nil {
		t.Fatalf("algorithms after the line is removed = %v, want the client's own", got)
	}
	if verdict, err := known.check("git.example:22", changed.PublicKey()); err != nil || verdict != sshHostRecorded {
		t.Fatalf("the new key after the line is removed = %s, %v", verdict, err)
	}
	if verdict, err := known.check("git.example:22", old); err == nil || verdict != sshHostRefused {
		t.Fatalf("the old key after the new one is recorded = %s, %v", verdict, err)
	}
	if verdict, err := known.check("other.example:22", kept); err != nil || verdict != sshHostMatched {
		t.Fatalf("the host whose line was kept = %s, %v", verdict, err)
	}
}

// An operator who deletes the whole record clears every pin: the next connect
// to a remote whose key changed records the new key, without a restart.
func TestSSHKnownHostsTakesADeletedFileWithoutARestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "known_hosts")
	known, err := newSSHKnownHosts(path)
	if err != nil {
		t.Fatal(err)
	}
	old := newSSHTestSigner(t).PublicKey()
	changed := newSSHTestSigner(t).PublicKey()
	if verdict, err := known.check("git.example:22", old); err != nil || verdict != sshHostRecorded {
		t.Fatalf("first use = %s, %v", verdict, err)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if got := known.algorithms("git.example:22"); got != nil {
		t.Fatalf("algorithms after the file is deleted = %v, want the client's own", got)
	}
	if verdict, err := known.check("git.example:22", changed); err != nil || verdict != sshHostRecorded {
		t.Fatalf("the new key after the file is deleted = %s, %v", verdict, err)
	}
	if verdict, err := known.check("git.example:22", old); err == nil || verdict != sshHostRefused {
		t.Fatalf("the old key after the new one is recorded = %s, %v", verdict, err)
	}
}

// A record an operator edited may end without a newline: the next line is
// recorded on a line of its own, so neither it nor the operator's last line
// is lost when the file is read again.
func TestSSHKnownHostsAppendsAfterALastLineWithoutANewline(t *testing.T) {
	path := filepath.Join(t.TempDir(), "known_hosts")
	kept := newSSHTestSigner(t).PublicKey()
	if err := os.WriteFile(path, []byte(knownhosts.Line([]string{"other.example"}, kept)), 0o600); err != nil {
		t.Fatal(err)
	}
	known, err := newSSHKnownHosts(path)
	if err != nil {
		t.Fatal(err)
	}
	added := newSSHTestSigner(t).PublicKey()
	if verdict, err := known.check("git.example:22", added); err != nil || verdict != sshHostRecorded {
		t.Fatalf("first use = %s, %v", verdict, err)
	}
	reread, err := newSSHKnownHosts(path)
	if err != nil {
		t.Fatal(err)
	}
	if verdict, err := reread.check("other.example:22", kept); err != nil || verdict != sshHostMatched {
		t.Fatalf("the operator's last line, read again = %s, %v", verdict, err)
	}
	if verdict, err := reread.check("git.example:22", added); err != nil || verdict != sshHostMatched {
		t.Fatalf("the recorded line, read again = %s, %v", verdict, err)
	}
}

// A box's forwards are refused at the pool, each with a row naming what it
// asked for, and none reaches the remote, which would grant every one: a
// forward would carry the box's traffic past the pool's egress policy (ssh
// -L, -D, -w and ProxyJump), or bring the remote's in (ssh -R, -X). A global
// request the pool does not name is refused too, and the session carries on.
func TestSSHPortForwardsAreRefusedAndRecorded(t *testing.T) {
	key, keyPEM := sshTestKeyPEM(t)
	remote := newSSHRemote(t, key.PublicKey())
	f := startSSHProxy(t, Config{Secrets: SecretsConfig{Clients: []SecretClient{{ClientID: "sandbox-1", SSHHandles: map[string]string{"handle-1": "sbd-1"}}}}},
		stubResolver{value: keyPEM, secretID: "secret-1"})
	_, address := sshRemoteName(t, remote)
	client, err := f.sandboxSSH(f.dial(t, "sandbox-1", address), address, "git")
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	<-remote.user

	if conn, err := client.Dial("tcp", "10.0.0.7:5432"); err == nil || !strings.Contains(err.Error(), "port forwarding is not available") {
		t.Fatalf("a local forward = %v, %v; want refused, saying why", conn, err)
	}
	if conn, err := client.Dial("unix", "/run/docker.sock"); err == nil {
		_ = conn.Close()
		t.Fatal("a local socket forward was opened")
	}
	if listener, err := client.Listen("tcp", "127.0.0.1:8022"); err == nil {
		_ = listener.Close()
		t.Fatal("a remote forward was granted")
	}
	if listener, err := client.ListenUnix("/tmp/remote.sock"); err == nil {
		_ = listener.Close()
		t.Fatal("a remote socket forward was granted")
	}
	if channel, _, err := client.OpenChannel("tun@openssh.com", ssh.Marshal(struct{ Mode, Unit uint32 }{1, 0x7fffffff})); err == nil {
		_ = channel.Close()
		t.Fatal("a tunnel was opened")
	}
	if ok, _, err := client.SendRequest("example-open@vendor.test", true, nil); err != nil || ok {
		t.Fatalf("a global request the pool does not name = %v, %v; want refused", ok, err)
	}
	if ok, _, err := client.SendRequest("keepalive@openssh.com", true, nil); err != nil || !ok {
		t.Fatalf("a keepalive = %v, %v; want carried to the remote, which answers yes", ok, err)
	}
	session, err := client.NewSession()
	if err != nil {
		t.Fatalf("a session after the refused forwards: %v", err)
	}
	if ok, err := session.SendRequest("example-session@vendor.test", true, nil); err != nil || ok {
		t.Fatalf("a session request the pool does not name = %v, %v; want refused", ok, err)
	}
	if ok, err := session.SendRequest("x11-req", true, ssh.Marshal(struct {
		Single   bool
		Protocol string
		Cookie   string
		Screen   uint32
	}{false, "MIT-MAGIC-COOKIE-1", "00", 0})); err != nil || ok {
		t.Fatalf("X11 forwarding = %v, %v; want refused", ok, err)
	}
	if err := session.Run("git-upload-pack 'owner/repo.git'"); err == nil || !strings.Contains(err.Error(), "status 3") {
		t.Fatalf("run = %v, want the remote's exit status 3", err)
	}
	select {
	case kind := <-remote.forwards:
		t.Fatalf("a %s forward reached the remote", kind)
	default:
	}

	var targets, requests []string
	for _, row := range f.rows(t, "sandbox-1") {
		if row.Operation == "ssh-request" {
			if row.Allowed {
				t.Fatalf("request row = %+v, want refused", row)
			}
			requests = append(requests, row.Detail)
			continue
		}
		if row.Operation != "ssh-port-forwarding" {
			continue
		}
		if row.Allowed || !strings.Contains(row.BlockedReason, "port forwarding is not available") {
			t.Fatalf("forward row = %+v, want refused, saying why", row)
		}
		targets = append(targets, row.Detail)
	}
	if want := []string{"10.0.0.7:5432", "/run/docker.sock", "127.0.0.1:8022", "/tmp/remote.sock", "tun@openssh.com", "x11"}; strings.Join(targets, " ") != strings.Join(want, " ") {
		t.Fatalf("forward rows name %q, want %q", targets, want)
	}
	if want := []string{"example-open@vendor.test", "example-session@vendor.test"}; strings.Join(requests, " ") != strings.Join(want, " ") {
		t.Fatalf("request rows name %q, want %q", requests, want)
	}
}

// Nothing the remote opens reaches the box: an agent, a remote forward's
// connection or an X11 client would each bring the remote's traffic in. Of
// its requests only those the pool names are carried: a keepalive and how a
// command ended, never its host keys or one the pool does not name.
func TestSSHRemoteOpensNothingTowardTheBox(t *testing.T) {
	key, keyPEM := sshTestKeyPEM(t)
	remote := newSSHRemote(t, key.PublicKey())
	f := startSSHProxy(t, Config{Secrets: SecretsConfig{Clients: []SecretClient{{ClientID: "sandbox-1", SSHHandles: map[string]string{"handle-1": "sbd-1"}}}}},
		stubResolver{value: keyPEM, secretID: "secret-1"})
	_, address := sshRemoteName(t, remote)
	box, chans, globals, err := f.sandboxSSHConn(f.dial(t, "sandbox-1", address), address, "git")
	if err != nil {
		t.Fatal(err)
	}
	defer box.Close()
	<-remote.user
	server := <-remote.conns

	reached := make(chan string, 16)
	go func() {
		for incoming := range chans {
			reached <- "channel " + incoming.ChannelType()
			_ = incoming.Reject(ssh.Prohibited, "the test box opens nothing")
		}
	}()
	go func() {
		for req := range globals {
			reached <- "global " + req.Type
			if req.WantReply {
				_ = req.Reply(true, nil)
			}
		}
	}()

	for _, open := range []struct {
		kind string
		data []byte
	}{
		{"forwarded-tcpip", ssh.Marshal(struct {
			Addr       string
			Port       uint32
			Origin     string
			OriginPort uint32
		}{"127.0.0.1", 8022, "203.0.113.9", 40000})},
		{"auth-agent@openssh.com", nil},
		{"x11", ssh.Marshal(struct {
			Origin     string
			OriginPort uint32
		}{"203.0.113.9", 6010})},
	} {
		channel, _, err := server.OpenChannel(open.kind, open.data)
		if err == nil {
			_ = channel.Close()
			t.Fatalf("the remote opened a %s channel toward the box", open.kind)
		}
		var refused *ssh.OpenChannelError
		if !errors.As(err, &refused) || refused.Reason != ssh.Prohibited {
			t.Fatalf("the remote's %s channel = %v; want refused as prohibited", open.kind, err)
		}
	}
	for _, global := range []struct {
		kind string
		want bool
	}{{"hostkeys-00@openssh.com", false}, {"example-global@vendor.test", false}, {"keepalive@openssh.com", true}} {
		if ok, _, err := server.SendRequest(global.kind, true, nil); err != nil || ok != global.want {
			t.Fatalf("the remote's %s = %v, %v; want answered %v", global.kind, ok, err, global.want)
		}
	}

	session, requests, err := box.OpenChannel("session", nil)
	if err != nil {
		t.Fatal(err)
	}
	go func() { _, _ = io.Copy(io.Discard, session) }()
	if ok, err := session.SendRequest("exec", true, ssh.Marshal(struct{ Value string }{"probe"})); err != nil || !ok {
		t.Fatalf("exec = %v, %v", ok, err)
	}
	var carried []string
	for req := range requests {
		carried = append(carried, req.Type)
		if req.WantReply {
			_ = req.Reply(true, nil)
		}
	}
	if ok := <-remote.probed; ok {
		t.Fatal("the remote's session request the pool does not name was answered yes")
	}
	if want := []string{"keepalive@openssh.com", "exit-status"}; strings.Join(carried, " ") != strings.Join(want, " ") {
		t.Fatalf("the box was sent %q on its session, want %q", carried, want)
	}
	var got []string
	for len(reached) > 0 {
		got = append(got, <-reached)
	}
	if want := []string{"global keepalive@openssh.com"}; strings.Join(got, " ") != strings.Join(want, " ") {
		t.Fatalf("the box was reached by %q, want %q", got, want)
	}
}

// The remote is sent the user name before any key is offered, so it is recorded
// whole when the sandbox holds no key, and when the key it holds may not be used
// there.
func TestSSHUserNameIsRecordedWholeWithoutAUsableKey(t *testing.T) {
	user := strings.Repeat("u", 100<<10)
	for name, clients := range map[string][]SecretClient{
		"no key":      nil,
		"refused key": {{ClientID: "sandbox-1", SSHHandles: map[string]string{"handle-1": "sbd-1"}}},
	} {
		t.Run(name, func(t *testing.T) {
			remote := newSSHRemote(t, nil)
			f := startSSHProxy(t, Config{Secrets: SecretsConfig{Clients: clients}}, stubResolver{deny: "not here"})
			_, address := sshRemoteName(t, remote)
			if _, err := f.sandboxSSH(f.dial(t, "sandbox-1", address), address, user); err == nil {
				t.Fatal("signed in without a key")
			}
			recorded := 0
			for _, row := range f.rows(t, "sandbox-1") {
				if row.Operation == "ssh-session" && row.Allowed && row.Admitted && row.Detail == user {
					recorded++
				}
			}
			if recorded != 1 {
				t.Fatalf("%d rows hold the whole user name, want 1", recorded)
			}
		})
	}
}

// fillingResolver uses up sandbox-1's audit limit as it resolves a key.
type fillingResolver struct {
	stubResolver
	fill func()
}

func (r *fillingResolver) Resolve(ctx context.Context, req secrets.ResolveRequest) (secrets.ResolveResult, error) {
	r.fill()
	return r.stubResolver.Resolve(ctx, req)
}

// Each SSH operation is admitted against the sandbox's audit limit before it
// reaches the remote, because one connection can carry any number of them. Past
// the limit a command is not run, a key is not offered, and a session is not
// opened, on connections that were made before the limit was reached.
func TestSSHPastTheAuditLimitSendsNothing(t *testing.T) {
	key, keyPEM := sshTestKeyPEM(t)
	config := Config{Secrets: SecretsConfig{Clients: []SecretClient{{ClientID: "sandbox-1", SSHHandles: map[string]string{"handle-1": "sbd-1"}}}}}
	stub := stubResolver{value: keyPEM, secretID: "secret-1"}
	// fill leaves too little room for any SSH operation.
	fill := func(t *testing.T, f *sshProxyFixture) {
		t.Helper()
		fillBound(t, f.server)
		for range 1000 {
			if _, ok := f.server.audit.AdmitSOCKS(audit.SOCKSEvent{ClientID: "sandbox-1"}); !ok {
				return
			}
		}
		t.Fatal("the bound was never reached")
	}

	t.Run("command", func(t *testing.T) {
		remote := newSSHRemote(t, key.PublicKey())
		f := startSSHProxy(t, config, stub)
		_, address := sshRemoteName(t, remote)
		client, err := f.sandboxSSH(f.dial(t, "sandbox-1", address), address, "git")
		if err != nil {
			t.Fatal(err)
		}
		run := func(command string) error {
			session, err := client.NewSession()
			if err != nil {
				t.Fatal(err)
			}
			defer session.Close()
			return session.Run(command)
		}
		// A command is kept whole, however long.
		long := "echo " + strings.Repeat("x", 100<<10)
		var exit *ssh.ExitError
		if err := run(long); !errors.As(err, &exit) {
			t.Fatalf("run = %v, want the remote's exit status", err)
		}
		<-remote.ran
		waitForTrail(t, f.server)
		fillBound(t, f.server)
		// It fits what is left only as a refused row, whose text is cut.
		if err := run(long); err == nil || errors.As(err, &exit) {
			t.Fatalf("run past the limit = %v, want it refused", err)
		}
		select {
		case command := <-remote.ran:
			t.Fatalf("the remote ran a command of %d bytes past the audit limit", len(command))
		default:
		}
		_ = client.Close()
		var commands []audit.SOCKSConnect
		for _, row := range f.rows(t, "sandbox-1") {
			if row.Operation == "ssh-exec" {
				commands = append(commands, row)
			}
		}
		if len(commands) != 2 {
			t.Fatalf("%d commands recorded, want 2", len(commands))
		}
		if ran := commands[0]; !ran.Allowed || !ran.Admitted || ran.Detail != long {
			t.Fatalf("the command that ran: allowed %v, admitted %v, %d bytes recorded of %d", ran.Allowed, ran.Admitted, len(ran.Detail), len(long))
		}
		if refused := commands[1]; refused.Allowed || refused.Admitted || refused.BlockedReason != auditLimitReason || len(refused.Detail) >= len(long) {
			t.Fatalf("the refused command: allowed %v, admitted %v, reason %q, %d bytes recorded", refused.Allowed, refused.Admitted, refused.BlockedReason, len(refused.Detail))
		}
	})

	t.Run("session", func(t *testing.T) {
		remote := newSSHRemote(t, key.PublicKey())
		f := startSSHProxy(t, config, stub)
		_, address := sshRemoteName(t, remote)
		conn := f.dial(t, "sandbox-1", address)
		waitForTrail(t, f.server)
		fill(t, f)
		if _, err := f.sandboxSSH(conn, address, "git"); err == nil || !strings.Contains(err.Error(), auditLimitText) {
			t.Fatalf("sign in = %v, want the audit limit named", err)
		}
		if len(remote.user) != 0 {
			t.Fatal("the sandbox was signed in to the remote")
		}
	})

	t.Run("user name", func(t *testing.T) {
		remote := newSSHRemote(t, key.PublicKey())
		f := startSSHProxy(t, config, stub)
		_, address := sshRemoteName(t, remote)
		conn := f.dial(t, "sandbox-1", address)
		waitForTrail(t, f.server)
		// What is left holds the host key's row, and not one with this name.
		fillBound(t, f.server)
		if _, err := f.sandboxSSH(conn, address, strings.Repeat("u", 100<<10)); err == nil || !strings.Contains(err.Error(), auditLimitText) {
			t.Fatalf("sign in = %v, want the audit limit named", err)
		}
		operations := map[string]bool{}
		for _, row := range f.rows(t, "sandbox-1") {
			operations[row.Operation] = row.Allowed
		}
		if allowed, ok := operations["ssh-session"]; !operations["ssh-host-key"] || !ok || allowed {
			t.Fatalf("operations allowed = %v, want the host key's and not the session's", operations)
		}
		if _, ok := operations["ssh-auth"]; ok {
			t.Fatal("a key was resolved after the sign-in was refused")
		}
	})

	t.Run("key", func(t *testing.T) {
		remote := newSSHRemote(t, key.PublicKey())
		resolver := &fillingResolver{stubResolver: stub}
		f := startSSHProxy(t, config, resolver)
		resolver.fill = func() { fill(t, f) }
		_, address := sshRemoteName(t, remote)
		if _, err := f.sandboxSSH(f.dial(t, "sandbox-1", address), address, "git"); err == nil || !strings.Contains(err.Error(), auditLimitText) {
			t.Fatalf("sign in = %v, want the audit limit named", err)
		}
		if len(remote.user) != 0 {
			t.Fatal("the sandbox was signed in to the remote")
		}
		for _, row := range f.rows(t, "sandbox-1") {
			if row.Operation == "ssh-auth" && row.Allowed {
				t.Fatalf("a key was offered past the audit limit: %+v", row)
			}
		}
	})
}
