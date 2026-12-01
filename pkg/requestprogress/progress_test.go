package requestprogress

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"net/textproto"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestProgressArrivesBeforeTheFinalJSON(t *testing.T) {
	release := make(chan struct{})
	server := httptest.NewServer(Middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		Report(r.Context(), "waiting for the pool to come online")
		<-release
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"running":true}`)
	})))
	defer server.Close()
	seen := make(chan string, 1)
	done := make(chan error, 1)
	go func() {
		req, _ := http.NewRequestWithContext(Observe(context.Background(), func(s string) { seen <- s }), "POST", server.URL, nil)
		res, err := server.Client().Do(req)
		if err == nil {
			defer res.Body.Close()
			body, _ := io.ReadAll(res.Body)
			if res.StatusCode != 200 || string(body) != `{"running":true}` {
				err = fmt.Errorf("final response: %d %s", res.StatusCode, body)
			}
		}
		done <- err
	}()
	select {
	case text := <-seen:
		if text != "waiting for the pool to come online" {
			t.Error(text)
		}
	case <-time.After(time.Second):
		t.Error("no live progress")
	}
	close(release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

// A phase still under way is reported again on the heartbeat, so a relay that
// bounds a call by its silence keeps it open; once the phase ends, nothing
// more is sent, and the handler's own headers reach only the final response.
func TestAPhaseInProgressIsRepeatedUntilItEnds(t *testing.T) {
	previous := heartbeat
	heartbeat = 5 * time.Millisecond
	t.Cleanup(func() { heartbeat = previous })

	server := httptest.NewServer(Middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Handler", "final")
		Report(r.Context(), "rebuilding")
		time.Sleep(60 * time.Millisecond)
		Report(r.Context(), "")
		time.Sleep(30 * time.Millisecond)
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"ok":true}`)
	})))
	defer server.Close()

	var mu sync.Mutex
	var seen []string
	var leaked bool
	ctx := httptrace.WithClientTrace(context.Background(), &httptrace.ClientTrace{
		Got1xxResponse: func(_ int, header textproto.MIMEHeader) error {
			mu.Lock()
			defer mu.Unlock()
			seen = append(seen, header.Get(Header))
			if header.Get("X-Handler") != "" {
				leaked = true
			}
			return nil
		},
	})
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, server.URL, nil)
	res, err := server.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	body, _ := io.ReadAll(res.Body)
	if res.StatusCode != http.StatusOK || string(body) != `{"ok":true}` || res.Header.Get("X-Handler") != "final" {
		t.Fatalf("final response: %d %s %v", res.StatusCode, body, res.Header)
	}
	if res.Header.Get(Header) != "" {
		t.Fatalf("final response carries progress %q", res.Header.Get(Header))
	}
	mu.Lock()
	defer mu.Unlock()
	if leaked {
		t.Fatal("a progress response carried a header the handler set for its final response")
	}
	repeats := 0
	for _, text := range seen {
		if text == "rebuilding" {
			repeats++
		}
	}
	if repeats < 3 {
		t.Fatalf("progress = %q, want the phase repeated while it lasts", seen)
	}
	if last := seen[len(seen)-1]; last != "" {
		t.Fatalf("progress = %q, want nothing repeated after the phase ended", seen)
	}
}

// No progress is written once the final response has begun, however the
// heartbeat is timed: a 102 after it would corrupt the response.
func TestNoProgressAfterTheFinalResponseBegins(t *testing.T) {
	previous := heartbeat
	heartbeat = time.Millisecond
	t.Cleanup(func() { heartbeat = previous })

	server := httptest.NewServer(Middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		Report(r.Context(), "working")
		time.Sleep(5 * time.Millisecond)
		w.WriteHeader(http.StatusOK)
		for range 20 {
			fmt.Fprint(w, "x")
			w.(http.Flusher).Flush()
			time.Sleep(time.Millisecond)
		}
	})))
	defer server.Close()
	req, _ := http.NewRequestWithContext(t.Context(), http.MethodPost, server.URL, nil)
	res, err := server.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	body, err := io.ReadAll(res.Body)
	if err != nil || string(body) != strings.Repeat("x", 20) {
		t.Fatalf("body = %q, %v", body, err)
	}
}
