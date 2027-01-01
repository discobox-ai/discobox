package pooltelemetry

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/discobox-ai/discobox/pkg/pooloutbound"
	"github.com/discobox-ai/discobox/pkg/telemetry"
	"github.com/discobox-ai/discobox/pkg/telemetry/telemetrytest"
	"github.com/discobox-ai/discobox/pkg/version"
)

// server is what the control plane answers a pool.
type server struct {
	mu       sync.Mutex
	settings *telemetry.Settings
	err      error
	requests int
	// change runs in the next request (betweenReads).
	change func()
}

func (s *server) set(settings *telemetry.Settings, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.settings, s.err = settings, err
}

func (s *server) fetch(context.Context) (telemetry.PoolSettings, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.requests++
	if s.change != nil {
		s.change()
		s.change = nil
	}
	return telemetry.PoolSettings{Telemetry: s.settings}, s.err
}

// betweenReads runs change while the process does not have its route file open,
// and waits for it: a process asks for its settings and then reads the file, one
// after the other. Windows refuses to replace or remove a file that is open.
func (s *server) betweenReads(t *testing.T, change func() error) {
	t.Helper()
	changed := make(chan error, 1)
	s.mu.Lock()
	s.change = func() { changed <- change() }
	s.mu.Unlock()
	select {
	case err := <-changed:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the settings are not asked for again")
	}
}

// polled waits until two more requests were made, so that what the one before
// them answered has been applied.
func (s *server) polled(t *testing.T) {
	t.Helper()
	count := func() int {
		s.mu.Lock()
		defer s.mu.Unlock()
		return s.requests
	}
	for from, deadline := count(), time.Now().Add(10*time.Second); count() < from+2; time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the settings are not asked for again")
		}
	}
}

type process struct {
	*server
	pool *telemetry.Pool
	log  *lockedBuffer
}

type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func startProcess(t *testing.T, id, outboundFile string) process {
	t.Helper()
	p := process{server: &server{}, log: &lockedBuffer{}}
	var err error
	p.pool, err = Start(t.Context(), Config{
		Service: telemetry.ServicePoolProxy, PoolID: id, OutboundFile: outboundFile, Fetch: p.fetch,
		Logger: slog.New(slog.NewTextHandler(p.log, nil)), Interval: 5 * time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { Stop(t.Context(), slog.New(slog.DiscardHandler), p.pool) })
	return p
}

// span records one span, which is exported when the process stops or the batch
// is due.
func (p process) span(t *testing.T, name string) {
	t.Helper()
	_, span := p.pool.TracerProvider().Tracer("github.com/discobox-ai/discobox/proxy").Start(t.Context(), name)
	span.End()
}

func writeOutbound(path string, outbound pooloutbound.Resolved) error {
	data, err := json.Marshal(outbound)
	if err != nil {
		return err
	}
	return os.WriteFile(path, data, 0o600)
}

func settingsFor(endpoint, token string) *telemetry.Settings {
	return &telemetry.Settings{Endpoint: endpoint, Headers: map[string]string{"Authorization": token}, Traces: true, SamplingRatio: 1}
}

// Two pools export to their own collectors with their own credentials. A change
// of one, a rotation, a new collector or turning it off, reaches its running
// process and leaves the other alone.
func TestAPoolsChangeReachesOnlyItsOwnProcess(t *testing.T) {
	first, second, third := telemetrytest.NewCollector(t), telemetrytest.NewCollector(t), telemetrytest.NewCollector(t)
	outbound := telemetrytest.NewOutbound(t, map[string]string{
		"first.example:80":  first.Listener.Addr().String(),
		"second.example:80": second.Listener.Addr().String(),
		"third.example:80":  third.Listener.Addr().String(),
	})
	file := filepath.Join(t.TempDir(), "runtime.json")
	if err := writeOutbound(file, pooloutbound.Resolved{HTTP: outbound.URL}); err != nil {
		t.Fatal(err)
	}
	a, b := startProcess(t, "pool-a", file), startProcess(t, "pool-b", file)
	a.set(settingsFor("http://first.example", "a-1"), nil)
	b.set(settingsFor("http://second.example", "b-1"), nil)
	a.polled(t)
	b.polled(t)
	a.span(t, "a-before")
	b.span(t, "b-before")

	// The span still queued goes with the credential that replaced the first.
	a.set(settingsFor("http://first.example", "a-2"), nil)
	a.polled(t)
	eventually(t, "the first pool's span", func() bool { return slices.Contains(first.SpanNames(), "a-before") })
	if got := first.Header("Authorization"); !slices.Equal(got, []string{"a-2"}) {
		t.Errorf("the first collector was sent %v", got)
	}

	a.set(settingsFor("http://third.example", "a-3"), nil)
	a.polled(t)
	a.span(t, "a-moved")
	eventually(t, "the moved pool's span", func() bool { return slices.Contains(third.SpanNames(), "a-moved") })

	a.set(nil, nil)
	a.polled(t)
	a.span(t, "a-off")
	b.span(t, "b-after")
	Stop(t.Context(), slog.Default(), a.pool)
	Stop(t.Context(), slog.Default(), b.pool)
	if got := first.SpanNames(); !slices.Equal(got, []string{"a-before"}) {
		t.Errorf("the first collector got %v", got)
	}
	if got := third.SpanNames(); !slices.Equal(got, []string{"a-moved"}) {
		t.Errorf("the third collector got %v", got)
	}
	if got := second.SpanNames(); !slices.Equal(got, []string{"b-before", "b-after"}) {
		t.Errorf("the second collector got %v", got)
	}
	for _, token := range second.Header("Authorization") {
		if token != "b-1" {
			t.Errorf("the second collector was sent %q", token)
		}
	}
	for _, resource := range second.Resources() {
		if resource["discobox.pool.id"] != "pool-b" {
			t.Errorf("the second collector got data of %v", resource)
		}
	}
}

// A process reports the version its maker placed. The file is empty when the
// maker knows none, and absent on a pool from before it: the process then
// reports its own version, or leaves the attribute out, never "unknown".
func TestAProcessReportsTheVersionPlacedWithItsBundle(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "version")
	placed := func(content string) string {
		path := filepath.Join(t.TempDir(), "version")
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	for _, tc := range []struct {
		name, file, own, want string
	}{
		{"placed", placed("v0.19.7\n"), "", "v0.19.7"},
		{"placed over its own", placed("v0.19.7"), "v0.1.0", "v0.19.7"},
		{"empty", placed(""), "", ""},
		{"absent", missing, "", ""},
		{"absent, its own known", missing, "v0.1.0", "v0.1.0"},
		{"unreadable", t.TempDir(), "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			previous := version.Version
			version.Version = tc.own
			t.Cleanup(func() { version.Version = previous })
			if tc.own == "" && version.String() != version.Unknown {
				t.Skip("this test binary carries a commit")
			}
			collector := telemetrytest.NewCollector(t)
			outbound := telemetrytest.NewOutbound(t, map[string]string{"collector.example:80": collector.Listener.Addr().String()})
			route := filepath.Join(t.TempDir(), "runtime.json")
			if err := writeOutbound(route, pooloutbound.Resolved{HTTP: outbound.URL}); err != nil {
				t.Fatal(err)
			}
			p := process{server: &server{}, log: &lockedBuffer{}}
			p.set(settingsFor("http://collector.example", "token"), nil)
			var err error
			p.pool, err = Start(t.Context(), Config{
				Service: telemetry.ServicePoolAgent, PoolID: "pool-a", OutboundFile: route, VersionFile: tc.file, Fetch: p.fetch,
				Logger: slog.New(slog.NewTextHandler(p.log, nil)), Interval: 5 * time.Millisecond,
			})
			if err != nil {
				t.Fatal(err)
			}
			p.polled(t)
			p.span(t, "op")
			Stop(t.Context(), slog.Default(), p.pool)
			resources := collector.Resources()
			if len(resources) == 0 {
				t.Fatal("nothing was exported")
			}
			for _, resource := range resources {
				if got, sent := resource["service.version"]; got != tc.want || sent != (tc.want != "") {
					t.Errorf("service.version = %q, sent %v; want %q", got, sent, tc.want)
				}
			}
		})
	}
}

// A server that does not answer changes nothing, and is logged once.
func TestAFailedRequestKeepsTheSettings(t *testing.T) {
	collector := telemetrytest.NewCollector(t)
	outbound := telemetrytest.NewOutbound(t, map[string]string{"collector.example:80": collector.Listener.Addr().String()})
	file := filepath.Join(t.TempDir(), "runtime.json")
	if err := writeOutbound(file, pooloutbound.Resolved{HTTP: outbound.URL}); err != nil {
		t.Fatal(err)
	}
	p := startProcess(t, "pool-a", file)
	p.set(settingsFor("http://collector.example", "token"), nil)
	p.polled(t)
	p.set(nil, errors.New("status 503"))
	p.polled(t)
	p.polled(t)
	p.span(t, "op")
	Stop(t.Context(), slog.Default(), p.pool)
	if got := collector.SpanNames(); !slices.Equal(got, []string{"op"}) {
		t.Errorf("the collector got %v", got)
	}
	if log := p.log.String(); strings.Count(log, "cannot read the pool's telemetry settings") != 1 || strings.Contains(log, "token") {
		t.Errorf("logged %q", log)
	}
}

// The outbound route can change while the process runs. One that cannot be used
// stops exports rather than let them take another way out.
func TestExportsFollowThePoolsOutboundRoute(t *testing.T) {
	collector := telemetrytest.NewCollector(t)
	routes := map[string]string{"collector.example:80": collector.Listener.Addr().String()}
	before, after := telemetrytest.NewOutbound(t, routes), telemetrytest.NewOutbound(t, routes)
	file := filepath.Join(t.TempDir(), "runtime.json")
	if err := writeOutbound(file, pooloutbound.Resolved{HTTP: before.URL}); err != nil {
		t.Fatal(err)
	}
	p := startProcess(t, "pool-a", file)
	p.set(settingsFor("http://collector.example", "token"), nil)
	p.polled(t)
	p.betweenReads(t, func() error {
		return writeOutbound(file, pooloutbound.Resolved{HTTP: after.URL, CAPEM: "not a certificate"})
	})
	p.polled(t)
	p.span(t, "refused")
	if log := p.log.String(); strings.Count(log, "its settings cannot be used") != 1 {
		t.Errorf("logged %q", log)
	}
	p.betweenReads(t, func() error {
		return writeOutbound(file, pooloutbound.Resolved{HTTP: after.URL})
	})
	p.polled(t)
	p.span(t, "op")
	Stop(t.Context(), slog.Default(), p.pool)
	if got := collector.SpanNames(); !slices.Equal(got, []string{"op"}) {
		t.Errorf("the collector got %v", got)
	}
	if len(before.Asked()) != 0 || len(after.Asked()) != 1 {
		t.Errorf("the old route was asked for %v and the new for %v", before.Asked(), after.Asked())
	}
}

// A route that could not be read once is read again, also on a pool that has no
// route file: what it exports with then is what it exported with before.
func TestExportsResumeOnceTheRouteCanBeReadAgain(t *testing.T) {
	file := filepath.Join(t.TempDir(), "runtime.json")
	p := startProcess(t, "pool-a", file)
	p.set(settingsFor("https://collector.example", "token"), nil)
	p.polled(t)
	p.betweenReads(t, func() error { return os.Mkdir(file, 0o755) })
	eventually(t, "log of the unreadable route", func() bool { return strings.Contains(p.log.String(), "its settings cannot be used") })
	p.betweenReads(t, func() error { return os.Remove(file) })
	eventually(t, "second use of the settings", func() bool { return strings.Count(p.log.String(), "telemetry settings applied") == 2 })
}

func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for deadline := time.Now().Add(15 * time.Second); !ok(); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("no %s", what)
		}
	}
}
