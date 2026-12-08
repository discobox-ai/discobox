package cli

import (
	"strings"
	"testing"
	"time"

	apiclientgen "github.com/discobox-ai/discobox/api/gen"
	apimodel "github.com/discobox-ai/discobox/api/model"
)

func poolWith(id, name string, pressure *apimodel.PoolHostMemoryPressure) apimodel.Pool {
	pool := apimodel.Pool{ID: id, Name: name}
	if pressure != nil {
		pool.HostMemoryPressure = apiclientgen.NewOptPoolHostMemoryPressure(*pressure)
	}
	return pool
}

func boxOn(pool apimodel.Pool) apimodel.Sandbox {
	return apimodel.Sandbox{ID: "sbx-" + pool.ID, Pool: apiclientgen.NewOptPool(pool)}
}

// ls warns once per pool whose machine is short of memory, whatever number of
// its boxes are listed, and says nothing of a pool that is fine (ADR
// 26-12-02-595 §3).
func TestHostMemoryWarningsOncePerPool(t *testing.T) {
	since := time.Now().Add(-5 * time.Minute)
	short := poolWith("pool-local", "local", &apimodel.PoolHostMemoryPressure{Reason: "1.1 GiB of 32.0 GiB available", Since: since})
	fine := poolWith("pool-remote", "remote", nil)
	lines := hostMemoryWarnings([]apimodel.Sandbox{boxOn(short), boxOn(fine), boxOn(short), {ID: "no-pool"}}, nil)
	if len(lines) != 1 {
		t.Fatalf("warnings = %q, want one", lines)
	}
	want := `warning: the machine running pool "local" has been short of memory since ` + hostMemorySince(since, time.Now()) + `: 1.1 GiB of 32.0 GiB available. Free some memory`
	if !strings.HasPrefix(lines[0], want) {
		t.Fatalf("warning = %q, want it to begin %q", lines[0], want)
	}
	if lines := hostMemoryWarnings([]apimodel.Sandbox{boxOn(fine)}, nil); len(lines) != 0 {
		t.Fatalf("a pool with no pressure warned: %q", lines)
	}
}

// The reason is the server's text, and reaches the terminal escaped.
func TestHostMemoryWarningEscapesTheServersText(t *testing.T) {
	pool := poolWith("p", "evil\x1b[2J", &apimodel.PoolHostMemoryPressure{Reason: "low\x1b]0;title\x07", Since: time.Now()})
	for _, line := range append(hostMemoryWarnings([]apimodel.Sandbox{boxOn(pool)}, nil), hostMemoryReason([]apimodel.Pool{pool})) {
		if strings.ContainsRune(line, '\x1b') {
			t.Fatalf("an escape reached the terminal: %q", line)
		}
	}
}

func TestHostMemorySinceSaysTheDateOnceItIsNotToday(t *testing.T) {
	now := time.Date(2026, 12, 2, 15, 0, 0, 0, time.UTC)
	if got := hostMemorySince(now.Add(-time.Hour), now); got != "14:00" {
		t.Errorf("today = %q", got)
	}
	if got := hostMemorySince(now.Add(-24*time.Hour), now); got != "Dec 1 15:00" {
		t.Errorf("yesterday = %q", got)
	}
}

// Across servers, a warning names the server its pool is on, since two
// servers' pools can share a name.
func TestHostMemoryWarningsNameTheServerWhenThereAreSeveral(t *testing.T) {
	pressure := &apimodel.PoolHostMemoryPressure{Reason: "low", Since: time.Now()}
	here, there := boxOn(poolWith("p1", "default", pressure)), boxOn(poolWith("p1", "default", pressure))
	here.ID, there.ID = "sbx-a", "sbx-b"
	lines := hostMemoryWarnings([]apimodel.Sandbox{here, there}, map[string]string{"sbx-a": "local", "sbx-b": "beta"})
	if len(lines) != 2 || !strings.Contains(lines[0], `pool "default" on server "local"`) || !strings.Contains(lines[1], `pool "default" on server "beta"`) {
		t.Fatalf("warnings = %q, want one per server, each naming it", lines)
	}
}
