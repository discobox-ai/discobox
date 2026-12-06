package sshd

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"

	poolagentauth "github.com/discobox-ai/discobox/server/internal/auth/poolagent"
	"github.com/discobox-ai/discobox/server/internal/model"
	"github.com/discobox-ai/discobox/server/internal/services"
	"github.com/discobox-ai/discobox/server/internal/transport"
)

func TestDirectStreamLocalChannelRecognized(t *testing.T) {
	h := newTestHarness(t)
	project := createRouteFixtureProject(t, h.server.store, "proj_acme00000000", "Acme")
	sandbox := createRouteFixtureSandbox(t, h.server.store, project, "devbox")
	signer := newTestSigner(t)
	writeAuthorizedKeys(t, h.server.dataDir, signer)

	client, err := h.dial(sandbox.ID, signer)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer client.Close()

	conn, err := client.Dial("unix", "/tmp/service.sock")
	if err == nil {
		defer conn.Close()
	}

	var rejected *ssh.OpenChannelError
	if errors.As(err, &rejected) && rejected.Reason == ssh.UnknownChannelType {
		t.Fatalf("Unix socket forwarding channel was not recognized: %v", err)
	}
}

func TestDirectStreamLocalTunnelRoundTrip(t *testing.T) {
	const path = "/tmp/service + test.sock"
	h := newTestHarness(t)
	project := createRouteFixtureProject(t, h.server.store, "proj_acme00000000", "Acme")
	sandbox := createRouteFixtureSandbox(t, h.server.store, project, "devbox")

	agent := &fakeTCPAttachAgent{refuseHost: "unused"}
	agentDone := make(chan struct{})
	agentServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/project/"+project+"/pool/pool-1/sandboxes/"+sandbox.ID+"/unix/attach" || r.URL.Query().Get("path") != path {
			http.Error(w, "unexpected socket target", http.StatusBadRequest)
			return
		}
		defer close(agentDone)
		agent.ServeHTTP(w, r)
	}))
	defer agentServer.Close()
	h.sandboxes.acquireResult = func() (*services.HTTPClientLease, *model.Sandbox, error) {
		lease := &transport.HTTPClientLease{Client: agentServer.Client(), BaseURL: agentServer.URL}
		return lease, &model.Sandbox{ID: sandbox.ID, ProjectID: project, PoolID: "pool-1"}, nil
	}
	signer := newTestSigner(t)
	writeAuthorizedKeys(t, h.server.dataDir, signer)

	client, err := h.dial(sandbox.ID, signer)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	conn, err := client.Dial("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if _, err := conn.Write([]byte("ping")); err != nil {
		t.Fatal(err)
	}
	echo := make([]byte, 4)
	if _, err := readFull(conn, echo); err != nil || string(echo) != "ping" {
		t.Fatalf("echo = %q, %v", echo, err)
	}
	calls := h.sandboxes.calls()
	if len(calls) != 1 || calls[0].projectID != project || calls[0].sandboxID != sandbox.ID ||
		!slices.Equal(calls[0].scopes, []string{poolagentauth.ScopeUnixConnect}) {
		t.Fatalf("unexpected sandbox authorization: %+v", calls)
	}

	_ = conn.Close()
	select {
	case <-agentDone:
	case <-time.After(5 * time.Second):
		t.Fatal("closing the SSH channel did not close the agent websocket")
	}
}
