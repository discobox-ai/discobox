package cli

import (
	"encoding/json"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	apiclientgen "github.com/discobox-ai/discobox/api/gen"
	apimodel "github.com/discobox-ai/discobox/api/model"
)

// poolTelemetryServer answers for pool-1, whose stored telemetry is stored, and
// notes the body of the create or update it is sent.
func poolTelemetryServer(t *testing.T, stored string) (url string, sent map[string]any) {
	t.Helper()
	pool := poolWithResources
	if stored != "" {
		pool = `{"telemetry":` + stored + `,` + strings.TrimPrefix(strings.TrimSpace(poolWithResources), "{")
	}
	sent = map[string]any{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.Method + " " + r.URL.Path {
		case "GET /projects/project-1/pools":
			_, _ = io.WriteString(w, `{"pools":[`+pool+`]}`)
		case "GET /projects/project-1/pools/pool-1":
			_, _ = io.WriteString(w, pool)
		case "POST /projects/project-1/pools", "PATCH /projects/project-1/pools/pool-1":
			clear(sent)
			if err := json.NewDecoder(r.Body).Decode(&sent); err != nil {
				t.Errorf("decode body: %v", err)
			}
			_, _ = io.WriteString(w, pool)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)
	return server.URL, sent
}

func headersFile(t *testing.T, contents string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "headers")
	if err := os.WriteFile(path, []byte(contents), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestPoolCreateSendsTelemetry(t *testing.T) {
	url, sent := poolTelemetryServer(t, "")
	create := []string{"admin", "pool", "create", "p", "--provider", "prov_dfzx0123456789ab"}
	runCLI(t, url, create...)
	if _, ok := sent["telemetry"]; ok {
		t.Fatalf("a create with no telemetry flag sent %v", sent["telemetry"])
	}
	runCLI(t, url, append(create, "--telemetry-endpoint", "https://c.example", "--telemetry-traces",
		"--telemetry-headers-file", headersFile(t, "Authorization: Bearer a:b\n\nX-Tenant: one\n"))...)
	want := map[string]any{
		"endpoint": "https://c.example", "traces": true,
		"headers": map[string]any{"Authorization": "Bearer a:b", "X-Tenant": "one"},
	}
	if !reflect.DeepEqual(sent["telemetry"], want) {
		t.Fatalf("telemetry = %v, want %v", sent["telemetry"], want)
	}
}

// The settings are replaced whole, so an update sends the stored ones it does
// not change. The headers are left out unless a flag names them, which keeps
// them.
func TestPoolUpdateKeepsTheTelemetryItDoesNotName(t *testing.T) {
	const stored = `{"endpoint":"https://c.example","headerNames":["Authorization"],"traces":true,"metrics":false,"samplingRatio":0.5}`
	base := map[string]any{"endpoint": "https://c.example", "traces": true, "metrics": false, "samplingRatio": 0.5}
	with := func(changes map[string]any) map[string]any {
		out := maps.Clone(base)
		maps.Copy(out, changes)
		return out
	}
	replaced := map[string]any{"X-Key": "v"}
	for name, test := range map[string]struct {
		args []string
		want any
	}{
		"nothing":        {[]string{"--memory", "8g"}, nil},
		"metrics":        {[]string{"--telemetry-metrics"}, with(map[string]any{"metrics": true})},
		"traces off":     {[]string{"--telemetry-traces=false"}, with(map[string]any{"traces": false})},
		"ratio":          {[]string{"--telemetry-sampling-ratio", "0"}, with(map[string]any{"samplingRatio": 0.0})},
		"clear headers":  {[]string{"--remove-telemetry-headers"}, with(map[string]any{"headers": map[string]any{}})},
		"rotate headers": {[]string{"--telemetry-headers-file", headersFile(t, "X-Key: v")}, with(map[string]any{"headers": replaced})},
		"same endpoint":  {[]string{"--telemetry-endpoint", "https://c.example"}, base},
		"new endpoint": {
			[]string{"--telemetry-endpoint", "https://d.example", "--telemetry-headers-file", headersFile(t, "X-Key: v")},
			with(map[string]any{"endpoint": "https://d.example", "headers": replaced}),
		},
	} {
		t.Run(name, func(t *testing.T) {
			url, sent := poolTelemetryServer(t, stored)
			runCLI(t, url, append([]string{"admin", "pool", "update", "pool-1"}, test.args...)...)
			if !reflect.DeepEqual(sent["telemetry"], test.want) {
				t.Fatalf("telemetry = %v, want %v", sent["telemetry"], test.want)
			}
		})
	}
	t.Run("remove", func(t *testing.T) {
		url, sent := poolTelemetryServer(t, stored)
		runCLI(t, url, "admin", "pool", "update", "pool-1", "--remove-telemetry")
		if got, ok := sent["telemetry"]; !ok || got != nil {
			t.Fatalf("telemetry = %v (sent %v), want null", got, ok)
		}
	})
	for _, beside := range [][]string{{"--remove-telemetry", "--telemetry-traces"}, {"--remove-telemetry", "--remove-telemetry-headers"}, {"--remove-telemetry-headers", "--telemetry-headers-file", "f"}} {
		t.Run("refused together "+strings.Join(beside, " "), func(t *testing.T) {
			url, sent := poolTelemetryServer(t, stored)
			err := runCLIRefused(t, url, append([]string{"admin", "pool", "update", "pool-1"}, beside...)...)
			if !strings.Contains(err, "cannot be used together") || len(sent) != 0 {
				t.Fatalf("error = %v, sent %v; want it refused", err, sent)
			}
		})
	}
	t.Run("remove given as false", func(t *testing.T) {
		url, sent := poolTelemetryServer(t, stored)
		runCLI(t, url, "admin", "pool", "update", "pool-1", "--remove-telemetry=false", "--telemetry-traces=false")
		if sent["telemetry"] == nil {
			t.Fatal("the settings were removed")
		}
	})
	t.Run("new endpoint alone", func(t *testing.T) {
		url, sent := poolTelemetryServer(t, stored)
		err := runCLIRefused(t, url, "admin", "pool", "update", "pool-1", "--telemetry-endpoint", "https://d.example")
		if !strings.Contains(err, "--remove-telemetry-headers") || len(sent) != 0 {
			t.Fatalf("error = %v, sent %v; want it refused with what to add", err, sent)
		}
	})
}

// A line of the headers file can hold a credential, so no error repeats one.
func TestTelemetryHeadersFileErrorsRepeatNoLine(t *testing.T) {
	const secret = "s3cr3t"
	url, _ := poolTelemetryServer(t, "")
	for name, contents := range map[string]string{
		"no colon": "Authorization " + secret,
		"twice":    "X-Key: " + secret + "\nX-Key: " + secret,
		"no value": secret + ":",
		"empty":    "\n",
		"too long": strings.Repeat(secret, maxTelemetryHeadersFileBytes),
	} {
		err := runCLIRefused(t, url, "admin", "pool", "update", "pool-1", "--telemetry-headers-file", headersFile(t, contents))
		if !strings.Contains(err, "--telemetry-headers-file") || strings.Contains(err, secret) {
			t.Errorf("%s: error = %q", name, err)
		}
	}
}

func TestFormatPoolTelemetry(t *testing.T) {
	var pool apimodel.Pool
	if got := formatPoolTelemetry(pool); got != "off" {
		t.Errorf("no settings read %q", got)
	}
	pool.Telemetry = apiclientgen.NewOptNilPoolTelemetry(apimodel.PoolTelemetry{
		Endpoint: apiclientgen.NewOptString("https://c.example"), HeaderNames: []string{"Authorization"},
		Traces: apiclientgen.NewOptBool(true), Metrics: apiclientgen.NewOptBool(true), SamplingRatio: apiclientgen.NewOptFloat64(0.1),
	})
	if got, want := formatPoolTelemetry(pool), "traces (10% sampled) and metrics, to https://c.example, with headers Authorization"; got != want {
		t.Errorf("read %q, want %q", got, want)
	}
}
