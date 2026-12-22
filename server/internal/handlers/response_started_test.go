package handlers

import (
	"bytes"
	"errors"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	svcapi "github.com/discobox-ai/discobox/server/internal/services"
)

// goneClient is a response whose client went away once its status was sent:
// every write of the body fails, as one to a closed connection does.
type goneClient struct {
	*httptest.ResponseRecorder
	statuses []int
}

func (g *goneClient) WriteHeader(code int) {
	g.statuses = append(g.statuses, code)
	g.ResponseRecorder.WriteHeader(code)
}

func (g *goneClient) Write([]byte) (int, error) {
	if len(g.statuses) == 0 {
		g.WriteHeader(http.StatusOK)
	}
	return 0, io.ErrClosedPipe
}

// A response whose client went away after its status was sent has no second
// status to give, and nothing to cut off: the handler returns.
func TestAClientGoneAfterTheStatusGetsNoSecondStatus(t *testing.T) {
	handler, err := NewServer(svcapi.Services{Assets: &fakeAssetService{manifest: bytes.Repeat([]byte("m"), 64<<10)}})
	if err != nil {
		t.Fatal(err)
	}
	w := &goneClient{ResponseRecorder: httptest.NewRecorder()}
	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/pool-agent/pool-1/assets/discobox-platform/manifests/sha256:"+sixtyFourHex, nil)
	handler.ServeHTTP(w, req)
	if len(w.statuses) != 1 || w.statuses[0] != http.StatusOK {
		t.Fatalf("statuses written = %v, want [200]", w.statuses)
	}
}

// A body that fails to read after its status was sent has no second status
// to give either: the response is aborted, so the client never reads a short
// body as a whole one.
func TestABodyThatFailsAfterTheStatusIsAborted(t *testing.T) {
	handler, err := NewServer(svcapi.Services{Assets: &fakeAssetService{blob: bytes.Repeat([]byte("b"), 64<<10)}})
	if err != nil {
		t.Fatal(err)
	}
	w := &countingWriter{ResponseRecorder: httptest.NewRecorder()}
	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/pool-agent/pool-1/assets/blobs/sha256:"+sixtyFourHex, nil)
	defer func() {
		if recovered, _ := recover().(error); !errors.Is(recovered, http.ErrAbortHandler) {
			t.Errorf("handler ended with %v, want http.ErrAbortHandler", recovered)
		}
		if len(w.statuses) != 1 || w.statuses[0] != http.StatusOK {
			t.Errorf("statuses written = %v, want [200]", w.statuses)
		}
	}()
	handler.ServeHTTP(w, req)
}

// countingWriter records the statuses a handler writes, and takes its body.
type countingWriter struct {
	*httptest.ResponseRecorder
	statuses []int
}

func (c *countingWriter) WriteHeader(code int) {
	c.statuses = append(c.statuses, code)
	c.ResponseRecorder.WriteHeader(code)
}

// syncBuffer is a log net/http writes to from its connections' goroutines.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.buf.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.buf.String()
}

// Over a real connection, a body that fails part way is cut off, and net/http
// is never asked for a second status (it would log a superfluous
// WriteHeader call).
func TestABodyThatFailsOnTheWayOutAsksForNoSecondStatus(t *testing.T) {
	handler, err := NewServer(svcapi.Services{Assets: &fakeAssetService{blob: bytes.Repeat([]byte("b"), 64<<10)}})
	if err != nil {
		t.Fatal(err)
	}
	var serverLog syncBuffer
	server := httptest.NewUnstartedServer(handler)
	server.Config.ErrorLog = log.New(&serverLog, "", 0)
	server.Start()
	resp, err := get(t, server.URL+"/api/pool-agent/pool-1/assets/blobs/sha256:"+sixtyFourHex)
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status %d", resp.StatusCode)
	}
	if _, err := io.ReadAll(resp.Body); err == nil {
		t.Fatal("read a blob that failed with no error")
	}
	_ = resp.Body.Close()
	// Close waits for the handler, and so for anything it logged.
	server.Close()
	if strings.Contains(serverLog.String(), "superfluous") {
		t.Fatalf("server log:\n%s", serverLog.String())
	}
}
