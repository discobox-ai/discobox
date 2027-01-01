package sshd

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	apimodel "github.com/discobox-ai/discobox/api/model"
	"github.com/discobox-ai/discobox/pkg/sandboxconfig"

	"github.com/coder/websocket"
	"github.com/discobox-ai/discobox/pkg/sourcecache"
	"github.com/go-chi/chi/v5"
	"golang.org/x/crypto/ssh"

	"github.com/discobox-ai/discobox/pkg/sandboxmeta"
	"github.com/discobox-ai/discobox/server/internal/auth"
	"github.com/discobox-ai/discobox/server/internal/model"
	"github.com/discobox-ai/discobox/server/internal/services"
)

// fakeSandboxService implements services.SandboxService with only
// AcquireSandboxHTTPClient functional, recording the principal and scopes it
// was called with. Every other method panics: the handshake tests never
// reach them.
type fakeSandboxService struct {
	// mu guards acquireCalls: every SSH connection is served on its own
	// goroutine, so the recording and the assertions are concurrent.
	mu           sync.Mutex
	acquireCalls []acquireCall
	acquireErr   error
	// acquireResult, when set, is returned instead of acquireErr — for tests
	// that need a real lease pointed at a fake sandbox-agent/pool-agent HTTP
	// server.
	acquireResult func() (*services.HTTPClientLease, *model.Sandbox, error)
}

// calls is a snapshot of what has been recorded so far.
func (f *fakeSandboxService) calls() []acquireCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.acquireCalls)
}

type acquireCall struct {
	principal auth.Principal
	ok        bool
	projectID string
	sandboxID string
	scopes    []string
	use       services.SandboxUse
}

func (f *fakeSandboxService) AcquireSandboxHTTPClient(ctx context.Context, projectID, sandboxID string, scopes []string, use services.SandboxUse) (*services.HTTPClientLease, *model.Sandbox, error) {
	principal, ok := auth.PrincipalFromContext(ctx)
	f.mu.Lock()
	f.acquireCalls = append(f.acquireCalls, acquireCall{principal: principal, ok: ok, projectID: projectID, sandboxID: sandboxID, scopes: scopes, use: use})
	f.mu.Unlock()
	if f.acquireResult != nil {
		return f.acquireResult()
	}
	if f.acquireErr != nil {
		return nil, nil, f.acquireErr
	}
	return nil, nil, errors.New("fakeSandboxService: no lease configured")
}

func (f *fakeSandboxService) AcquireRunningSandboxHTTPClient(context.Context, string, string, []string, services.SandboxUse) (*services.HTTPClientLease, *model.Sandbox, error) {
	panic("not implemented")
}
func (f *fakeSandboxService) SandboxProcesses(context.Context, string, string) (*apimodel.SandboxProcesses, error) {
	return nil, errors.New("not used")
}

func (f *fakeSandboxService) SandboxNotRunning(context.Context, string, string) error {
	panic("not implemented")
}
func (f *fakeSandboxService) UpgradeBasis(context.Context, string) (services.SandboxUpgradeBasis, error) {
	return services.SandboxUpgradeBasis{}, nil
}
func (f *fakeSandboxService) SandboxModelUsage(context.Context, ...string) (map[string]model.RawJSON, error) {
	panic("not implemented")
}

func (f *fakeSandboxService) SandboxReports(context.Context, string) (model.SandboxReports, error) {
	return model.SandboxReports{}, nil
}

func (f *fakeSandboxService) ListSandboxReports(context.Context, ...string) (map[string]model.SandboxReports, error) {
	return nil, nil
}
func (f *fakeSandboxService) PurgeSandbox(context.Context, string, string) error {
	panic("not implemented")
}
func (f *fakeSandboxService) ProtectSandbox(context.Context, string, string) error {
	panic("not implemented")
}
func (f *fakeSandboxService) UnprotectSandbox(context.Context, string, string) error {
	panic("not implemented")
}
func (f *fakeSandboxService) ListSandboxes(context.Context, string, string, []string, []sandboxmeta.Selector, string) ([]model.Sandbox, error) {
	panic("not implemented")
}
func (f *fakeSandboxService) CreateSandbox(context.Context, string, services.CreateSandboxBody) (*model.Sandbox, error) {
	panic("not implemented")
}
func (f *fakeSandboxService) GetSandbox(context.Context, string, string) (*model.Sandbox, error) {
	panic("not implemented")
}
func (f *fakeSandboxService) UpdateSandbox(context.Context, string, string, services.UpdateSandboxBody) (*model.Sandbox, error) {
	panic("not implemented")
}
func (f *fakeSandboxService) DeleteSandbox(context.Context, string, string) (services.SandboxArchive, error) {
	panic("not implemented")
}
func (f *fakeSandboxService) StartSandbox(context.Context, string, string, services.StartSandboxBody) (*model.Sandbox, error) {
	panic("not implemented")
}
func (f *fakeSandboxService) StopSandbox(context.Context, string, string, services.StopSandboxBody) (*model.Sandbox, error) {
	panic("not implemented")
}
func (f *fakeSandboxService) RestartSandbox(context.Context, string, string, services.RestartSandboxBody) (*model.Sandbox, error) {
	panic("not implemented")
}
func (f *fakeSandboxService) SuspendSandbox(context.Context, string, string, services.SuspendSandboxBody) (*model.Sandbox, error) {
	panic("not implemented")
}
func (f *fakeSandboxService) RepairSandbox(context.Context, string, string) (*model.Sandbox, error) {
	panic("not implemented")
}
func (f *fakeSandboxService) UpgradeSandbox(context.Context, string, string, services.UpgradeSandboxBody) (*model.Sandbox, error) {
	panic("not implemented")
}
func (f *fakeSandboxService) CompleteSandboxSourcePush(context.Context, string, string, services.CompleteSandboxSourcePushBody) (*model.Sandbox, error) {
	panic("not implemented")
}
func (f *fakeSandboxService) UpdateSandboxMeta(context.Context, string, string, services.UpdateSandboxMetaBody) (*model.Sandbox, error) {
	panic("not implemented")
}
func (f *fakeSandboxService) ReconcileSandbox(context.Context, string, string) (*model.Sandbox, error) {
	panic("not implemented")
}
func (f *fakeSandboxService) AssignSandboxHarnessSecrets(context.Context, string, string, string) (map[string]string, error) {
	panic("not implemented")
}

// testHarness wires a Server against an in-memory store fixture and a
// fakeSandboxService, and serves it the way production does: behind
// `GET /ssh/connect` on an httptest server. That is the only front door there
// is (ADR 0057), so a test that dials it is testing the real path rather than a
// listener kept alive for tests.
type testHarness struct {
	t         *testing.T
	server    *Server
	grants    *Grants
	sandboxes *fakeSandboxService
	url       string
	// ends receives, for each connection, what ends the request that
	// carries it, as revoking the peer that opened it does.
	ends chan context.CancelFunc
}

func newTestHarness(t *testing.T) *testHarness {
	t.Helper()
	return newTestHarnessRecheckingEvery(t, 0)
}

// newTestHarnessRecheckingEvery is newTestHarness with the interval its
// grants are re-checked on; zero keeps the server's.
func newTestHarnessRecheckingEvery(t *testing.T, interval time.Duration) *testHarness {
	t.Helper()
	dataDir := t.TempDir()

	db := newRouteTestStore(t)
	hostKey, err := LoadOrCreateHostKey(context.Background(), db, nil, dataDir)
	if err != nil {
		t.Fatalf("host key: %v", err)
	}
	sandboxes := &fakeSandboxService{acquireErr: errors.New("stub: attach not exercised by this test")}

	grants := NewGrants(GrantsOptions{DataDir: dataDir, Keys: db, RecheckInterval: interval})
	srv, err := NewServer(Options{
		HostKey:       hostKey,
		DataDir:       dataDir,
		Store:         db,
		Sandboxes:     sandboxes,
		DefaultUserID: "user_default",
		Grants:        grants,
	})
	if err != nil {
		t.Fatalf("new server: %v", err)
	}

	ends := make(chan context.CancelFunc, 16)
	router := chi.NewRouter()
	router.Use(func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			ctx, end := context.WithCancel(r.Context())
			defer end()
			select {
			case ends <- end:
			default:
				// Only a test that reads ends reads them; the rest send
				// as many requests as they like.
			}
			next.ServeHTTP(w, r.WithContext(ctx))
		})
	})
	RegisterConnectRoute(router, srv)
	httpServer := httptest.NewServer(router)
	t.Cleanup(httpServer.Close)

	return &testHarness{
		t: t, server: srv, grants: grants, sandboxes: sandboxes, ends: ends,
		url: "ws" + strings.TrimPrefix(httpServer.URL, "http") + "/api/ssh/connect",
	}
}

// dial opens an SSH connection the way a client does: a websocket onto
// /ssh/connect, with the SSH protocol spoken over its byte stream.
func (h *testHarness) dial(user string, signer ssh.Signer) (*ssh.Client, error) {
	handshake, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	wsConn, resp, err := websocket.Dial(handshake, h.url, nil)
	if resp != nil && resp.Body != nil {
		_ = resp.Body.Close()
	}
	if err != nil {
		return nil, err
	}
	// Not the handshake context: it is canceled when this returns, and the
	// connection outlives the dial that opened it.
	conn := websocket.NetConn(context.Background(), wsConn, websocket.MessageBinary)
	config := &ssh.ClientConfig{
		User:            user,
		Auth:            []ssh.AuthMethod{ssh.PublicKeys(signer)},
		HostKeyCallback: ssh.InsecureIgnoreHostKey(), //nolint:gosec // test dials our own freshly generated local server; nothing to verify against
		Timeout:         5 * time.Second,
	}
	sshConn, chans, reqs, err := ssh.NewClientConn(conn, h.url, config)
	if err != nil {
		_ = conn.Close()
		return nil, err
	}
	return ssh.NewClient(sshConn, chans, reqs), nil
}

func newTestSigner(t *testing.T) ssh.Signer {
	t.Helper()
	pemBytes, err := generateHostKeyPEM()
	if err != nil {
		t.Fatalf("generate test key: %v", err)
	}
	key, err := parseHostKey(pemBytes)
	if err != nil {
		t.Fatalf("parse test key: %v", err)
	}
	return key
}

func writeAuthorizedKeys(t *testing.T, dataDir string, signers ...ssh.Signer) {
	t.Helper()
	var content string
	for _, s := range signers {
		content += string(ssh.MarshalAuthorizedKey(s.PublicKey()))
	}
	if err := os.WriteFile(filepath.Join(dataDir, authorizedKeysFileName), []byte(content), 0o600); err != nil {
		t.Fatalf("write authorized_keys: %v", err)
	}
}

func TestHandshakeFileKeyAuthenticatesAsDefaultUserWithFullScope(t *testing.T) {
	h := newTestHarness(t)
	signer := newTestSigner(t)
	writeAuthorizedKeys(t, h.server.dataDir, signer)

	acme := createRouteFixtureProject(t, h.server.store, "proj_acme00000000", "Acme")
	sandbox := createRouteFixtureSandbox(t, h.server.store, acme, "devbox")

	client, err := h.dial(sandbox.ID, signer)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer client.Close()

	// Trigger a session channel so AcquireSandboxHTTPClient runs and we can
	// inspect the Principal it saw.
	session, err := client.NewSession()
	if err != nil {
		t.Fatalf("new session: %v", err)
	}
	defer session.Close()
	_ = session.Shell() // the fake service errors; only the principal matters here

	call := waitForCalls(t, h.sandboxes, 1)[0]
	if !call.ok {
		t.Fatalf("expected a principal in context")
	}
	if call.principal.Type != auth.PrincipalTypeUser || call.principal.UserID != "user_default" {
		t.Fatalf("principal = %+v, want default user", call.principal)
	}
	if want := ssh.FingerprintSHA256(signer.PublicKey()); call.principal.SSHKey != want {
		t.Fatalf("SSHKey = %q, want the admitting key's fingerprint %q", call.principal.SSHKey, want)
	}
	if len(call.principal.Scopes) != 1 || call.principal.Scopes[0] != auth.ScopeAll {
		t.Fatalf("scopes = %v, want [%s]", call.principal.Scopes, auth.ScopeAll)
	}
	if call.projectID != acme || call.sandboxID != sandbox.ID {
		t.Fatalf("acquired for (%q, %q), want (%q, %q)", call.projectID, call.sandboxID, acme, sandbox.ID)
	}
}

func TestHandshakeProjectKeyGetsScopedBundle(t *testing.T) {
	h := newTestHarness(t)
	signer := newTestSigner(t)

	acme := createRouteFixtureProject(t, h.server.store, "proj_acme00000000", "Acme")
	sandbox := createRouteFixtureSandbox(t, h.server.store, acme, "devbox")

	pub := signer.PublicKey()
	key := &model.SSHKey{
		ProjectID:   acme,
		PublicKey:   string(ssh.MarshalAuthorizedKey(pub)),
		Fingerprint: ssh.FingerprintSHA256(pub),
		CreatedBy:   "user_enrolled",
	}
	if err := h.server.store.CreateSSHKey(context.Background(), key); err != nil {
		t.Fatalf("create ssh key: %v", err)
	}

	client, err := h.dial(sandbox.ID, signer)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer client.Close()

	session, err := client.NewSession()
	if err != nil {
		t.Fatalf("new session: %v", err)
	}
	defer session.Close()
	_ = session.Shell()

	call := waitForCalls(t, h.sandboxes, 1)[0]
	if call.principal.UserID != "user_enrolled" {
		t.Fatalf("UserID = %q, want the enrolling user", call.principal.UserID)
	}
	if call.principal.SSHKey != key.ID || key.ID == "" {
		t.Fatalf("SSHKey = %q, want the project key's ID %q", call.principal.SSHKey, key.ID)
	}
	wantScopes := map[string]bool{"exec:read": true, "exec:write": true, "tcp:connect": true, "unix:connect": true}
	if len(call.principal.Scopes) != len(wantScopes) {
		t.Fatalf("scopes = %v, want exactly %v", call.principal.Scopes, wantScopes)
	}
	for _, s := range call.principal.Scopes {
		if !wantScopes[s] {
			t.Fatalf("unexpected scope %q in %v", s, call.principal.Scopes)
		}
	}
}

func TestHandshakeUnknownKeyRejected(t *testing.T) {
	h := newTestHarness(t)
	acme := createRouteFixtureProject(t, h.server.store, "proj_acme00000000", "Acme")
	sandbox := createRouteFixtureSandbox(t, h.server.store, acme, "devbox")

	stranger := newTestSigner(t)
	if _, err := h.dial(sandbox.ID, stranger); err == nil {
		t.Fatalf("expected an unenrolled key to be rejected")
	}
}

func TestGlobalRequestsAreRejected(t *testing.T) {
	h := newTestHarness(t)
	signer := newTestSigner(t)
	writeAuthorizedKeys(t, h.server.dataDir, signer)
	acme := createRouteFixtureProject(t, h.server.store, "proj_acme00000000", "Acme")
	sandbox := createRouteFixtureSandbox(t, h.server.store, acme, "devbox")

	client, err := h.dial(sandbox.ID, signer)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer client.Close()

	// tcpip-forward is the remote-forwarding request ADR 0024 §8 keeps out of
	// scope; it must come back refused, not merely unanswered.
	ok, _, err := client.SendRequest("tcpip-forward", true, nil)
	if err != nil {
		t.Fatalf("send global request: %v", err)
	}
	if ok {
		t.Fatalf("expected tcpip-forward to be refused")
	}
}

func TestUnknownChannelTypeRejected(t *testing.T) {
	h := newTestHarness(t)
	signer := newTestSigner(t)
	writeAuthorizedKeys(t, h.server.dataDir, signer)
	acme := createRouteFixtureProject(t, h.server.store, "proj_acme00000000", "Acme")
	sandbox := createRouteFixtureSandbox(t, h.server.store, acme, "devbox")

	client, err := h.dial(sandbox.ID, signer)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer client.Close()

	if _, _, err := client.OpenChannel("bogus-channel-type", nil); err == nil {
		t.Fatalf("expected an unknown channel type to be rejected")
	}
}

func waitForCalls(t *testing.T, svc *fakeSandboxService, n int) []acquireCall {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if calls := svc.calls(); len(calls) >= n {
			return calls
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %d AcquireSandboxHTTPClient call(s), got %d", n, len(svc.calls()))
	return nil
}

func (f *fakeSandboxService) UnarchiveSandbox(context.Context, string, string) error {
	panic("not implemented")
}

func (*fakeSandboxService) ExportSandbox(context.Context, string, string) (io.ReadCloser, error) {
	return nil, errors.New("not implemented")
}

func (*fakeSandboxService) ImportSandbox(context.Context, string, io.Reader, services.SandboxImportOptions) (*services.SandboxImportResult, error) {
	return nil, errors.New("not implemented")
}

func (*fakeSandboxService) OpenSandboxEvents(context.Context, string, *int64) (services.SandboxEventStream, error) {
	return nil, errors.New("not implemented")
}

func (f *fakeSandboxService) PullSandboxSource(context.Context, string, string, string, services.PullSandboxSourceBody) (*model.Sandbox, *sourcecache.Refresh, error) {
	panic("not implemented")
}

func (*fakeSandboxService) CreateAdoptionRequest(context.Context, string, services.CreateAdoptionRequestBody) (*model.AdoptionRequest, error) {
	return nil, nil
}
func (*fakeSandboxService) ListAdoptionRequests(context.Context, string, string) ([]model.AdoptionRequest, error) {
	return []model.AdoptionRequest{}, nil
}
func (*fakeSandboxService) GetAdoptionRequest(context.Context, string, string) (*model.AdoptionRequest, error) {
	return nil, nil
}
func (*fakeSandboxService) ApproveAdoptionRequest(context.Context, string, string) (*model.AdoptionRequest, error) {
	return nil, nil
}

func (*fakeSandboxService) DenyAdoptionRequest(context.Context, string, string, string) (*model.AdoptionRequest, error) {
	return nil, nil
}
func (*fakeSandboxService) ReleaseSandbox(context.Context, string, string) error { return nil }

func (*fakeSandboxService) CreateAPIAccessRequest(context.Context, string, services.CreateAPIAccessRequestBody) (*model.APIAccessRequest, error) {
	return nil, nil
}
func (*fakeSandboxService) ListAPIAccessRequests(context.Context, string, string) ([]model.APIAccessRequest, error) {
	return []model.APIAccessRequest{}, nil
}
func (*fakeSandboxService) GetAPIAccessRequest(context.Context, string, string) (*model.APIAccessRequest, error) {
	return nil, nil
}
func (*fakeSandboxService) ApproveAPIAccessRequest(context.Context, string, string) (*model.APIAccessRequest, error) {
	return nil, nil
}

func (*fakeSandboxService) DenyAPIAccessRequest(context.Context, string, string, string) (*model.APIAccessRequest, error) {
	return nil, nil
}

// An SSH connection ends with the request that carried it in, although its
// session does not take that request's context: ending the request is how
// revoking the enrolled peer that opened it ends it.
func TestConnectionEndsWithItsRequest(t *testing.T) {
	h := newTestHarness(t)
	signer := newTestSigner(t)
	writeAuthorizedKeys(t, h.server.dataDir, signer)
	acme := createRouteFixtureProject(t, h.server.store, "proj_acme00000000", "Acme")
	sandbox := createRouteFixtureSandbox(t, h.server.store, acme, "devbox")

	client, err := h.dial(sandbox.ID, signer)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer client.Close()

	(<-h.ends)()
	closed := make(chan error, 1)
	go func() { closed <- client.Wait() }()
	select {
	case <-closed:
	case <-time.After(10 * time.Second):
		t.Fatal("the SSH connection is still open after its request ended")
	}
}

func (*fakeSandboxService) GetSandboxSkills(context.Context, string, string) (model.SandboxManagedSkills, error) {
	panic("unexpected GetSandboxSkills")
}
func (*fakeSandboxService) MutateSandboxSkills(context.Context, string, string, sandboxconfig.SkillMutation) (model.SandboxManagedSkills, error) {
	panic("unexpected MutateSandboxSkills")
}

func (*fakeSandboxService) GetSandboxSourceReset(context.Context, string, string, string) (model.SandboxSourceReset, error) {
	return model.SandboxSourceReset{}, nil
}
func (*fakeSandboxService) PostSandboxSourceReset(context.Context, string, string, string, int64, string) (model.SandboxSourceReset, error) {
	return model.SandboxSourceReset{}, nil
}
