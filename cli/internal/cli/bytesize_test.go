package cli

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	apiclientgen "github.com/discobox-ai/discobox/api/gen"
	apimodel "github.com/discobox-ai/discobox/api/model"
)

// A size takes the units docker's --memory takes, all binary, and a bare
// number stays bytes.
func TestByteSizeFlag(t *testing.T) {
	for text, want := range map[string]int64{
		"0":       0,
		"1048576": 1 << 20,
		"512m":    512 << 20,
		"8g":      8 << 30,
		"8G":      8 << 30,
		"8gb":     8 << 30,
		"8GiB":    8 << 30,
		"8 GiB":   8 << 30,
		"1.5g":    3 << 29,
		"2t":      2 << 40,
		"64k":     64 << 10,
		"100b":    100,
	} {
		var f byteSizeFlag
		if err := f.Set(text); err != nil || f.bytes != want {
			t.Errorf("Set(%q) = %d, %v; want %d", text, f.bytes, err, want)
		}
	}
	for _, text := range []string{"", "eight", "8x", "-1g", "1.5b", "8gig", "99999999t"} {
		var f byteSizeFlag
		if err := f.Set(text); err == nil {
			t.Errorf("Set(%q) = %d, want an error", text, f.bytes)
		}
	}
}

// A pool's memory is given with a unit and sent as the bytes the API takes.
func TestPoolUpdateTakesMemoryWithAUnit(t *testing.T) {
	var sent map[string]any
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/projects/project-1/pools":
			_, _ = io.WriteString(w, `{"pools":[`+poolWithResources+`]}`)
		case r.Method == http.MethodPatch && r.URL.Path == "/projects/project-1/pools/pool-1":
			if err := json.NewDecoder(r.Body).Decode(&sent); err != nil {
				t.Errorf("decode body: %v", err)
			}
			_, _ = io.WriteString(w, poolWithResources)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)
	runCLI(t, server.URL, "admin", "pool", "update", "pool-1", "--memory", "8g", "--storage", "100GiB")
	if sent["memoryBytes"] != float64(8<<30) || sent["storageBytes"] != float64(100<<30) {
		t.Fatalf("update body = %#v, want 8 GiB of memory and 100 GiB of storage", sent)
	}
}

// A pool update says whether the pool reaches its agents over TLS only when
// the flag is given, so an update about something else leaves it alone.
func TestPoolUpdateSendsTheAgentTLSSettingOnlyWhenGiven(t *testing.T) {
	for _, tc := range []struct {
		args []string
		want any
	}{
		{args: []string{"--memory", "8g"}},
		{args: []string{"--disable-agent-endpoint-tls"}, want: true},
		{args: []string{"--disable-agent-endpoint-tls=false"}, want: false},
	} {
		var sent map[string]any
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch {
			case r.Method == http.MethodGet && r.URL.Path == "/projects/project-1/pools":
				_, _ = io.WriteString(w, `{"pools":[`+poolWithResources+`]}`)
			case r.Method == http.MethodPatch && r.URL.Path == "/projects/project-1/pools/pool-1":
				if err := json.NewDecoder(r.Body).Decode(&sent); err != nil {
					t.Errorf("decode body: %v", err)
				}
				_, _ = io.WriteString(w, poolWithResources)
			default:
				http.NotFound(w, r)
			}
		}))
		runCLI(t, server.URL, append([]string{"admin", "pool", "update", "pool-1"}, tc.args...)...)
		server.Close()
		if got, ok := sent["disableAgentEndpointTls"]; got != tc.want || ok != (tc.want != nil) {
			t.Errorf("%v: disableAgentEndpointTls = %v (sent %v), want %v", tc.args, got, ok, tc.want)
		}
	}
}

// A pool create names its discoboxes' OS only when the flag is given, and the
// server's default, linux, applies otherwise; pool get shows it, linux for a
// pool that named none.
func TestPoolCreateSendsTheSandboxOSOnlyWhenGiven(t *testing.T) {
	for _, tc := range []struct {
		args []string
		want any
	}{
		{},
		{args: []string{"--sandbox-os", "darwin"}, want: "darwin"},
	} {
		var sent map[string]any
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			if r.Method != http.MethodPost || r.URL.Path != "/projects/project-1/pools" {
				http.NotFound(w, r)
				return
			}
			if err := json.NewDecoder(r.Body).Decode(&sent); err != nil {
				t.Errorf("decode body: %v", err)
			}
			_, _ = io.WriteString(w, poolWithResources)
		}))
		out := runCLI(t, server.URL, append([]string{"admin", "pool", "create", "mac", "--provider", "prov_dfzx0123456789ab"}, tc.args...)...)
		server.Close()
		if got, ok := sent["sandboxOs"]; got != tc.want || ok != (tc.want != nil) {
			t.Errorf("%v: sandboxOs = %v (sent %v), want %v", tc.args, got, ok, tc.want)
		}
		if !strings.Contains(out, "SANDBOX OS") || !strings.Contains(out, "linux") {
			t.Errorf("%v: pool shown without its sandbox OS:\n%s", tc.args, out)
		}
	}
}

func TestFormatPoolAgentTLS(t *testing.T) {
	for _, tc := range []struct {
		pool apimodel.Pool
		want string
	}{
		{pool: apimodel.Pool{}, want: "off"},
		{pool: apimodel.Pool{DisableAgentEndpointTls: apiclientgen.NewOptBool(false)}, want: "on"},
		{pool: apimodel.Pool{DisableAgentEndpointTls: apiclientgen.NewOptBool(true)}, want: "off"},
	} {
		if got := formatPoolAgentTLS(tc.pool); got != tc.want {
			t.Errorf("formatPoolAgentTLS(%+v) = %q, want %q", tc.pool.DisableAgentEndpointTls, got, tc.want)
		}
	}
}

// A pool's own machine's size is sent only when its flags are given, its
// memory with a unit, and the pool shows a size asked that its running
// machine was not made at as waiting for its next machine (ADR 26-11-23-445
// §8).
func TestPoolCreateAndUpdateSendThePoolMachineSize(t *testing.T) {
	// The machine runs at what an archil pool's machine defaults to.
	const waiting = `{"id":"pool-1","projectId":"project-1","name":"Default","providerInstanceId":"provider-1",` +
		`"cpuVcpus":0,"memoryBytes":0,"storageBytes":0,"poolMachineCpuVcpus":4,"poolMachineMemoryBytes":8589934592,` +
		`"poolMachineSize":{"cpus":1,"memoryBytes":2147483648},"health":"ready","ready":true,"schedulable":true,"degraded":false,` +
		`"availableCpuVcpus":0,"availableMemoryBytes":0,"availableStorageBytes":0,"desiredState":"present","state":"active",` +
		`"generation":1,"observedGeneration":1,"createdAt":"2026-08-27T12:00:00Z","updatedAt":"2026-08-27T12:00:00Z"}`
	for _, tc := range []struct {
		args        []string
		cpu, memory any
	}{
		{args: []string{"admin", "pool", "create", "archil", "--provider", "prov_dfzx0123456789ab", "--pool-machine-cpu-vcpus", "4", "--pool-machine-memory", "8g"}, cpu: float64(4), memory: float64(8 << 30)},
		{args: []string{"admin", "pool", "update", "pool-1", "--pool-machine-memory", "8g"}, memory: float64(8 << 30)},
		{args: []string{"admin", "pool", "update", "pool-1", "--memory", "8g"}},
	} {
		var sent map[string]any
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch {
			case r.Method == http.MethodGet && r.URL.Path == "/projects/project-1/pools":
				_, _ = io.WriteString(w, `{"pools":[`+waiting+`]}`)
			case (r.Method == http.MethodPost && r.URL.Path == "/projects/project-1/pools") ||
				(r.Method == http.MethodPatch && r.URL.Path == "/projects/project-1/pools/pool-1"):
				if err := json.NewDecoder(r.Body).Decode(&sent); err != nil {
					t.Errorf("decode body: %v", err)
				}
				_, _ = io.WriteString(w, waiting)
			default:
				http.NotFound(w, r)
			}
		}))
		out := runCLI(t, server.URL, tc.args...)
		server.Close()
		if got, ok := sent["poolMachineCpuVcpus"]; got != tc.cpu || ok != (tc.cpu != nil) {
			t.Errorf("%v: poolMachineCpuVcpus = %v (sent %v), want %v", tc.args, got, ok, tc.cpu)
		}
		if got, ok := sent["poolMachineMemoryBytes"]; got != tc.memory || ok != (tc.memory != nil) {
			t.Errorf("%v: poolMachineMemoryBytes = %v (sent %v), want %v", tc.args, got, ok, tc.memory)
		}
		if !strings.Contains(out, "POOL MACHINE  4 vCPU, 8.0GiB memory; runs at 1 vCPU, 2.0GiB memory until the pool's machine is next made") {
			t.Errorf("%v: pool shown without its machine's size waiting:\n%s", tc.args, out)
		}
	}
}

func TestFormatPoolMachine(t *testing.T) {
	size := func(cpus, memory int64) apiclientgen.OptPoolMachineSize {
		s := apimodel.PoolMachineSize{}
		if cpus > 0 {
			s.Cpus = apiclientgen.NewOptInt64(cpus)
		}
		if memory > 0 {
			s.MemoryBytes = apiclientgen.NewOptInt64(memory)
		}
		return apiclientgen.NewOptPoolMachineSize(s)
	}
	for _, tc := range []struct {
		name string
		pool apimodel.Pool
		want string
	}{
		{name: "no machine of its own", pool: apimodel.Pool{}, want: ""},
		{name: "made at its default, size recorded",
			pool: apimodel.Pool{PoolMachineSize: size(1, 2<<30)},
			want: "default vCPUs, default memory; runs at 1 vCPU, 2.0GiB memory"},
		{name: "in force, vCPUs rounded up",
			pool: apimodel.Pool{PoolMachineCpuVcpus: apiclientgen.NewOptFloat64(1.5), PoolMachineMemoryBytes: apiclientgen.NewOptInt64(4 << 30), PoolMachineSize: size(2, 4<<30)},
			want: "2 vCPU, 4.0GiB memory"},
		{name: "asked, machine not made yet",
			pool: apimodel.Pool{PoolMachineCpuVcpus: apiclientgen.NewOptFloat64(4)},
			want: "4 vCPU, default memory; runs at default vCPUs, default memory until the pool's machine is next made (recreate the pool to have it now)"},
		{name: "memory asked, vCPUs left to the default",
			pool: apimodel.Pool{PoolMachineMemoryBytes: apiclientgen.NewOptInt64(8 << 30), PoolMachineSize: size(1, 8<<30)},
			want: "default vCPUs, 8.0GiB memory; runs at 1 vCPU, 8.0GiB memory"},
		// The server's resolved size asked, the pool's own where it sets no
		// pool-machine size (ADR 26-11-29-024 §3), stands over the raw fields.
		{name: "the pool's size, in force",
			pool: apimodel.Pool{CpuVcpus: 4, MemoryBytes: 8 << 30, PoolMachineAskedSize: size(4, 8<<30), PoolMachineSize: size(4, 8<<30)},
			want: "4 vCPU, 8.0GiB memory"},
		{name: "the pool's size, waiting on a machine made before it",
			pool: apimodel.Pool{CpuVcpus: 4, MemoryBytes: 8 << 30, PoolMachineAskedSize: size(4, 8<<30)},
			want: "4 vCPU, 8.0GiB memory; runs at default vCPUs, default memory until the pool's machine is next made (recreate the pool to have it now)"},
		{name: "resolved size asked stands over the raw fields",
			pool: apimodel.Pool{PoolMachineCpuVcpus: apiclientgen.NewOptFloat64(1), PoolMachineAskedSize: size(2, 0), PoolMachineSize: size(2, 0)},
			want: "2 vCPU, default memory"},
		{name: "the default asked, nothing recorded",
			pool: apimodel.Pool{PoolMachineAskedSize: size(0, 0)},
			want: ""},
	} {
		got, ok := formatPoolMachine(tc.pool)
		if got != tc.want || ok != (tc.want != "") {
			t.Errorf("%s: formatPoolMachine = %q, %v; want %q", tc.name, got, ok, tc.want)
		}
	}
}
