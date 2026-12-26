package poolruntime

import (
	"bufio"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	poolagent "github.com/discobox-ai/discobox/pool-agent"
	"github.com/discobox-ai/discobox/pool-agent/cpchannel"
	"github.com/discobox-ai/discobox/server/internal/model"
	sandbox "github.com/discobox-ai/discobox/server/internal/sandbox"
	"github.com/discobox-ai/discobox/server/internal/transport"
)

// channelRuntime reaches one pool agent's API at url, which is all a
// control-plane channel asks of a runtime.
type channelRuntime struct {
	RuntimeProvider
	url string
}

func (r channelRuntime) AcquirePoolAgentClient(context.Context, *model.Pool) (*transport.HTTPClientLease, error) {
	return transport.NewHTTPClientLeaseWithBaseURL(http.DefaultClient, r.url, nil), nil
}

func (r channelRuntime) AcquirePoolAgentChannelClient(ctx context.Context, pool *model.Pool) (*transport.HTTPClientLease, error) {
	return r.AcquirePoolAgentClient(ctx, pool)
}

func (channelRuntime) Close() error { return nil }

// startingAgentRuntime is a runtime whose pool agent's healthcheck has not
// passed yet: it refuses the API's lease, as the local Docker driver does,
// and hands out the channel's.
type startingAgentRuntime struct{ channelRuntime }

func (startingAgentRuntime) AcquirePoolAgentClient(context.Context, *model.Pool) (*transport.HTTPClientLease, error) {
	return nil, fmt.Errorf("%w: container abc health check is starting", sandbox.ErrPoolNotReachable)
}

// recordingSink is the carrier hub: it records whose each stream is, and
// answers what the pool sent on it.
type recordingSink struct {
	pushed chan string
}

// Push answers the stream's one request "pong", as the control plane's API
// answers on a stream the pool opens, and records the pool and the path.
func (s recordingSink) Push(poolID string, conn net.Conn, _ <-chan struct{}) error {
	go func() {
		defer func() { _ = conn.Close() }()
		req, err := http.ReadRequest(bufio.NewReader(conn))
		if err != nil {
			return
		}
		_, _ = io.WriteString(conn, "HTTP/1.1 200 OK\r\nContent-Length: 4\r\nConnection: close\r\n\r\npong")
		s.pushed <- poolID + " " + req.URL.Path
	}()
	return nil
}

// pingSocket asks the control plane for /ping through the pool's
// control-plane socket, as the pool's processes do, and wants "pong".
func pingSocket(ctx context.Context, socket string) error {
	client := &http.Client{Transport: &http.Transport{
		DisableKeepAlives: true,
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			var dialer net.Dialer
			return dialer.DialContext(ctx, "unix", socket)
		},
	}}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://control-plane/ping", nil)
	if err != nil {
		return err
	}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return err
	}
	if resp.StatusCode != http.StatusOK || string(body) != "pong" {
		return fmt.Errorf("control plane replied %s %q", resp.Status, body)
	}
	return nil
}

// A provider whose pools do not dial their control plane holds a channel open
// to each one it reconciles, and every connection the pool's processes make
// to the control plane reaches the carrier hub as that pool's (ADR
// 26-10-30-875 §§1–3). It is dialed on the channel's own lease, which reaches
// an agent the API's lease is refused for until it is ready: the agent is
// ready only once the channel is open (#2265).
func TestAProviderHoldsAChannelToItsPoolAndPushesItsStreams(t *testing.T) {
	_, serverKey, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	poolPublic, poolKey, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	serverPublic, _ := serverKey.Public().(ed25519.PublicKey)

	// The pool's agent: the channel's pool end at its route, and the socket
	// the pool's processes reach the control plane at.
	channel, err := cpchannel.New(slog.New(slog.DiscardHandler), poolKey, serverPublic, nil)
	if err != nil {
		t.Fatal(err)
	}
	tokens := make(chan string, 4)
	mux := http.NewServeMux()
	mux.HandleFunc(cpchannel.Path("project-1", "pool-1"), func(w http.ResponseWriter, r *http.Request) {
		tokens <- r.Header.Get("Authorization")
		channel.ServeHTTP(w, r)
	})
	agentAPI := httptest.NewServer(mux)
	t.Cleanup(agentAPI.Close)
	socket := filepath.Join(shortTempDir(t), "cp.sock")
	var listen net.ListenConfig
	listener, err := listen.Listen(context.Background(), "unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	go func() { _ = channel.Serve(context.Background(), listener) }()

	pool := activePool("pool-1")
	pool.ProjectID = "project-1"
	pool.PublicKey = base64.StdEncoding.EncodeToString(poolPublic)
	manager := &fakePoolManager{pool: pool, issuerKey: serverKey}
	sink := recordingSink{pushed: make(chan string, 1)}
	provider := New(startingAgentRuntime{channelRuntime{url: agentAPI.URL}}, sandbox.ProviderDefinition{Name: "test"}, manager, sink, testMember(t), nil)
	t.Cleanup(func() { _ = provider.Close() })

	provider.holdChannel(pool)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := channel.Wait(ctx); err != nil {
		t.Fatalf("no channel arrived: %v", err)
	}
	if got := <-tokens; got != "Bearer pool-token" {
		t.Fatalf("the channel was asked for with %q, want the server's token", got)
	}

	if err := pingSocket(ctx, socket); err != nil {
		t.Fatal(err)
	}
	var dialer net.Dialer
	select {
	case got := <-sink.pushed:
		if got != "pool-1 /ping" {
			t.Fatalf("the hub got %q, want pool-1's stream", got)
		}
	case <-ctx.Done():
		t.Fatal("the hub got no stream")
	}

	// Removing the pool closes its channel.
	provider.channels.release(pool.ID)
	closed, cancelClosed := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancelClosed()
	for {
		probe, err := dialer.DialContext(closed, "unix", socket)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = probe.Write([]byte("ping"))
		_ = probe.SetReadDeadline(time.Now().Add(200 * time.Millisecond))
		_, err = probe.Read(make([]byte, 1))
		_ = probe.Close()
		if err != nil {
			break
		}
		if closed.Err() != nil {
			t.Fatal("the channel stayed open after its pool was released")
		}
	}
}

// A pool reached over a channel is told so in its bootstrap, at the socket its
// agent serves it at; one that dials its control plane is told nothing.
func TestAPoolsBootstrapSaysWhetherItIsReachedOverAChannel(t *testing.T) {
	pool := activePool("pool-1")
	project := &model.Project{ID: "project-1"}
	for _, channel := range []bool{true, false} {
		maker, err := newPoolMaker(&fakePoolManager{pool: pool}, project, pool, channel)
		if err != nil {
			t.Fatal(err)
		}
		bootstrap, err := maker.Bootstrap(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		wantURL := ""
		if channel {
			wantURL = poolagent.ControlPlaneChannelURL
		}
		if bootstrap.ControlPlaneChannel != channel || bootstrap.ControlPlaneURL != wantURL {
			t.Fatalf("channel %v: bootstrap names channel %v at %q, want %q", channel, bootstrap.ControlPlaneChannel, bootstrap.ControlPlaneURL, wantURL)
		}
	}
}

// A pool's bootstrap names the OS the pool named for its sandboxes, which its
// agent declares (ADR 26-11-11-963 §1), unless it is linux: an agent declares
// linux for a bootstrap that names none, and one from before the field
// refuses a bootstrap that names it.
func TestAPoolsBootstrapNamesItsSandboxOS(t *testing.T) {
	project := &model.Project{ID: "project-1"}
	for os, want := range map[string]string{"": "", "linux": "", "darwin": "darwin"} {
		pool := activePool("pool-1")
		pool.SandboxOS = os
		maker, err := newPoolMaker(&fakePoolManager{pool: pool}, project, pool, false)
		if err != nil {
			t.Fatal(err)
		}
		bootstrap, err := maker.Bootstrap(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		if bootstrap.SandboxOS != want {
			t.Fatalf("a pool naming %q: bootstrap names %q, want %q", os, bootstrap.SandboxOS, want)
		}
	}
}

// shortTempDir is a temporary directory short enough to hold a Unix socket:
// t.TempDir's path, under a CI runner's temporary root, can pass the ~100
// bytes a socket path is limited to, and bind fails with "invalid argument".
func shortTempDir(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "cp")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return dir
}

// A channel that lasted and dropped is redialed every channelRedial while the
// hop that cut it comes back, and backs off only once the grace has passed. A
// pool whose channel never settled backs off from its first failed dial.
func TestASettledChannelsDropIsRedialedWithoutBackingOffAtFirst(t *testing.T) {
	now := time.Now()
	dropped := now.Add(-5 * time.Second)
	wait := channelRedial
	for range 3 {
		if wait = nextChannelRedial(wait, dropped, now); wait != channelRedial {
			t.Fatalf("within the grace: wait %s, want %s", wait, channelRedial)
		}
	}
	late := dropped.Add(channelRedialGrace)
	if got := nextChannelRedial(channelRedial, dropped, late); got != 2*channelRedial {
		t.Fatalf("after the grace: wait %s, want %s", got, 2*channelRedial)
	}
	if got := nextChannelRedial(channelRedialMax, dropped, late); got != channelRedialMax {
		t.Fatalf("after the grace: wait %s, want the cap %s", got, channelRedialMax)
	}
	if got := nextChannelRedial(channelRedial, time.Time{}, now); got != 2*channelRedial {
		t.Fatalf("never settled: wait %s, want %s", got, 2*channelRedial)
	}
}
