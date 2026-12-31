package proxy

import (
	"context"
	"errors"
	"net"
	"path/filepath"
	"testing"
	"time"

	"github.com/discobox-ai/discobox/proxy/internal/audit"
	"github.com/discobox-ai/x/gormdb"
)

func TestDefaultRetentionIsTwoDays(t *testing.T) {
	if DefaultRetention != 48*time.Hour {
		t.Fatalf("DefaultRetention = %s, want 48h", DefaultRetention)
	}
	if got := DefaultConfig().Recording.Retention; got != DefaultRetention {
		t.Fatalf("DefaultConfig() retention = %s, want %s", got, DefaultRetention)
	}
}

func TestSweepIntervalTracksHalfTheWindowWithinBounds(t *testing.T) {
	for _, tc := range []struct {
		name      string
		retention time.Duration
		want      time.Duration
	}{
		{"half the window", 90 * time.Minute, 45 * time.Minute},
		{"clamped up so a short window is not a busy loop", 30 * time.Second, time.Minute},
		{"clamped down so the default sweeps hourly", DefaultRetention, time.Hour},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := SweepInterval(tc.retention); got != tc.want {
				t.Fatalf("SweepInterval(%s) = %s, want %s", tc.retention, got, tc.want)
			}
		})
	}
}

func TestNegativeRetentionIsRejected(t *testing.T) {
	cfg := DefaultConfig()
	cfg.Recording.Retention = -time.Hour
	if err := cfg.Validate(); err == nil {
		t.Fatal("Validate() accepted a negative retention window")
	}
}

// Zero is how an embedder that manages the audit database itself opts out, so
// it must leave the sweeper unstarted rather than sweep against a zero cutoff —
// which would delete everything ever recorded.
func TestZeroRetentionSweepsNothing(t *testing.T) {
	cfg := DefaultConfig()
	cfg.Recording.Retention = 0
	if err := cfg.Validate(); err != nil {
		t.Fatalf("Validate() rejected an opted-out retention: %v", err)
	}
	server := &Server{cfg: cfg, closed: make(chan struct{}), measure: testInstruments(t)}
	server.startRetentionSweeper()
	// Nothing was started, so nothing is waiting to be waited on.
	done := make(chan struct{})
	go func() {
		server.wg.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("a zero retention window started a sweeper")
	}
}

// ADR 26-10-08-698 §5: min(100 GiB, 5% of the disk), truncating to 64 KiB.
func TestDefaultSpoolBudget(t *testing.T) {
	recording := DefaultConfig().Recording
	if recording.MaxSpoolBytes != 100<<30 || recording.MaxSpoolPercent != 5 || recording.BodyHeadBytes != 64<<10 {
		t.Fatalf("default budget = %d bytes, %v%%, head %d", recording.MaxSpoolBytes, recording.MaxSpoolPercent, recording.BodyHeadBytes)
	}
}

func TestSpoolBudgetValidation(t *testing.T) {
	for _, tc := range []struct {
		name  string
		edit  func(*RecordingConfig)
		valid bool
	}{
		{"defaults", func(*RecordingConfig) {}, true},
		{"both terms dropped", func(r *RecordingConfig) { r.MaxSpoolBytes, r.MaxSpoolPercent, r.BodyHeadBytes = 0, 0, 0 }, true},
		{"negative ceiling", func(r *RecordingConfig) { r.MaxSpoolBytes = -1 }, false},
		{"percent over 100", func(r *RecordingConfig) { r.MaxSpoolPercent = 101 }, false},
		{"negative percent", func(r *RecordingConfig) { r.MaxSpoolPercent = -1 }, false},
		{"budget with no head", func(r *RecordingConfig) { r.BodyHeadBytes = 0 }, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := DefaultConfig()
			tc.edit(&cfg.Recording)
			if err := cfg.Validate(); (err == nil) != tc.valid {
				t.Fatalf("Validate() = %v, want valid %v", err, tc.valid)
			}
		})
	}
}

// A drain stops the retention pass under way, not only the passes after it: a
// draining proxy's sweep held the audit database's write lock against the
// proxy taking over, and kept the draining one from exiting, for as long as it
// ran (#2314). The proxy taking over sweeps the same rows.
func TestADrainStopsTheSweepUnderWay(t *testing.T) {
	dir := t.TempDir()
	dsn := filepath.Join(dir, "audit.db")
	seeded, err := audit.Open(context.Background(), dsn, 8, true, audit.Telemetry{})
	if err != nil {
		t.Fatal(err)
	}
	if err := seeded.Close(); err != nil {
		t.Fatal(err)
	}
	pools, err := gormdb.Open(gormdb.Config{DSN: dsn})
	if err != nil {
		t.Fatal(err)
	}
	// Enough batches that the pass runs for seconds.
	const expired = 10000
	old := time.Now().UTC().Add(-72 * time.Hour)
	rows := make([]audit.HTTPExchange, expired)
	for i := range rows {
		rows[i] = audit.HTTPExchange{CreatedAt: old, WrittenAt: old, ClientID: "sbx-old", Host: "example.com"}
	}
	if err := pools.Write.CreateInBatches(rows, 100).Error; err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = pools.Close() })

	prepared, err := PrepareCertificates(PrepareOptions{
		Dir:         filepath.Join(dir, "certs"),
		ServerHosts: []string{"127.0.0.1", "localhost"},
		ClientIDs:   []string{"sandbox-1"},
	})
	if err != nil {
		t.Fatal(err)
	}
	server, err := NewServer(context.Background(), Config{
		ListenAddress: "127.0.0.1:0",
		CertDir:       prepared.Bundle.Dir,
		DatabaseDSN:   dsn,
		Recording:     RecordingConfig{Enabled: true, Retention: DefaultRetention},
	}, prepared.Bundle, nil)
	if err != nil {
		t.Fatal(err)
	}
	var listenConfig net.ListenConfig
	listener, err := listenConfig.Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	served := make(chan error, 1)
	go func() { served <- server.Serve(listener) }()
	// The first pass starts as the proxy serves.
	deadline := time.Now().Add(5 * time.Second)
	for remaining(t, pools) == expired {
		if time.Now().After(deadline) {
			t.Fatal("the first retention pass never began")
		}
		time.Sleep(10 * time.Millisecond)
	}

	bound, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	started := time.Now()
	if err := server.Drain(bound); err != nil {
		t.Fatalf("Drain() = %v, want it to end once the sweep stopped", err)
	}
	if took := time.Since(started); took > 2*time.Second {
		t.Fatalf("Drain() took %s, waiting on the sweep", took)
	}
	if err := server.Close(); err != nil {
		t.Fatal(err)
	}
	if err := <-served; err != nil && !errors.Is(err, net.ErrClosed) {
		t.Fatalf("Serve() = %v", err)
	}
	if left := remaining(t, pools); left == 0 {
		t.Fatal("the sweep ran to its end through the drain")
	}
}

func remaining(t *testing.T, pools *gormdb.Pools) int64 {
	t.Helper()
	var count int64
	if err := pools.Read.Model(&audit.HTTPExchange{}).Count(&count).Error; err != nil {
		t.Fatal(err)
	}
	return count
}
