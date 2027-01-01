package cli

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"strings"
	"sync"
	"testing"

	apiclientgen "github.com/discobox-ai/discobox/api/gen"
	apimodel "github.com/discobox-ai/discobox/api/model"
	"github.com/discobox-ai/discobox/internal/hostid"
)

// The pool and harness config the listing tests' discoboxes use, as a server
// sends them: whole, with fields a reference does not have.
const (
	listedPoolJSON = `{"id":"pool_1","projectId":"project-1","name":"metal","providerId":"p","providerInstanceId":"","config":{},` +
		`"cpuVcpus":8,"memoryBytes":64,"storageBytes":512,"availableCpuVcpus":4,"availableMemoryBytes":32,"availableStorageBytes":256,"state":"active","desiredState":"present","generation":1,"observedGeneration":1,` +
		`"draining":false,"sharedSandboxes":true,"ready":true,"schedulable":true,"degraded":false,` +
		`"createdAt":"2026-01-01T00:00:00Z","updatedAt":"2026-01-01T00:00:00Z"}`
	listedConfigJSON = `{"id":"hc_1","projectId":"project-1","revision":3,"slug":"codex","name":"Codex","builtIn":true,` +
		`"hookEvents":[],"egress":{},"createdAt":"2026-01-01T00:00:00Z","updatedAt":"2026-01-01T00:00:00Z"}`
)

// listingServer answers a listing of two discoboxes on one pool and harness
// config, and of a third whose pool and harness config the server no longer
// has. It answers in the compact form when compact is set and the request asks
// for it, and otherwise as a server older than compact does, with every object
// embedded, the agent's report whole, and no name. Each listing's query is
// recorded.
type listingServer struct {
	*httptest.Server
	mu      sync.Mutex
	queries []url.Values
}

func newListingServer(t *testing.T, compact bool) *listingServer {
	t.Helper()
	inner := fakeServerHandler("alpha")
	s := &listingServer{}
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || !strings.HasSuffix(r.URL.Path, "/sandboxes") {
			inner.ServeHTTP(w, r)
			return
		}
		s.mu.Lock()
		s.queries = append(s.queries, r.URL.Query())
		s.mu.Unlock()
		asCompact := compact && r.URL.Query().Get("compact") == "true"
		// What an older server reports in full, and a newer one summarizes: a
		// primary terminal that an out-of-memory kill ended, and a feature that
		// failed. The older one also sends what a newer one no longer keeps.
		unkept := `"ports":[{"port":8080}],"resources":{"processCount":1,"processes":[{"command":"secret-argv"}]},`
		if compact {
			unkept = ""
		}
		report := `"agentStatus":{` + unkept +
			`"sessions":[{"primary":true,"terminalId":"t1","title":"BOXNAME","execStatus":"exited","startedAt":"2026-01-01T00:00:00Z"}],` +
			`"provision":{"state":"failed","ready":true,"updatedAt":"2026-01-01T00:00:00Z","features":{"core":{"state":"ready"},"go":{"state":"failed","error":"no disk","log":"x"}}}},` +
			`"upgrade":{"available":true,"reason":"bundleDigestChanged"},`
		usage := `"usage":{"models":[{"model":"m","requests":1,"inputTokens":1,"cacheReadTokens":0,"cacheWriteTokens":0,"outputTokens":0,"reasoningTokens":0}],"total":{"requests":1,"inputTokens":1,"cacheReadTokens":0,"cacheWriteTokens":0,"outputTokens":0,"reasoningTokens":0},"reportedAt":"2026-01-01T00:00:00Z"},`
		if asCompact {
			report = `"agentSummary":{"provisionFailed":true,"primary":{"terminalId":"t1","execStatus":"exited","startedAt":"2026-01-01T00:00:00Z"},` +
				`"provision":{"state":"failed","ready":true,"updatedAt":"2026-01-01T00:00:00Z","features":{"go":{"state":"failed","error":"no disk"}}}},` +
				`"upgrade":{"available":true},`
			usage = `"usage":{"total":{"requests":1,"inputTokens":1,"cacheReadTokens":0,"cacheWriteTokens":0,"outputTokens":0,"reasoningTokens":0},"reportedAt":"2026-01-01T00:00:00Z"},`
		}
		report += `"oomKill":{"at":"2026-01-01T01:00:00Z","count":1,"terminalId":"t1","command":"node"},`
		var rows []string
		for i, id := range []string{sandboxA, sandboxB, sandboxC} {
			poolID, configID, embedded := "pool_1", "hc_1", `"pool":`+listedPoolJSON+`,"harnessConfig":`+listedConfigJSON+`,`
			if id == sandboxC {
				poolID, configID, embedded = "pool_gone", "hc_gone", ""
			}
			if asCompact {
				embedded = ""
			}
			row := listedSandboxJSON(id, fmt.Sprintf("2026-01-0%dT00:00:00Z", i+1))
			row = strings.Replace(row, `"config":{`, fmt.Sprintf(`"config":{"harnessConfigId":%q,`, configID), 1)
			row = strings.Replace(row, `"runtime":{`, `"runtime":{`+report, 1)
			// A server from before `name` leaves the CLI to read it from the
			// window title in the report, before the report is reduced.
			title, name := "titled-"+id[len(id)-1:], ""
			if compact {
				name = fmt.Sprintf(`"name":%q,`, title)
			}
			row = strings.Replace(row, "BOXNAME", title, 1)
			row = strings.Replace(row, `{"id"`, fmt.Sprintf(`{"poolId":%q,%s"id"`, poolID, name+usage+embedded), 1)
			rows = append(rows, row)
		}
		arrays := ""
		if asCompact {
			arrays = `,"pools":[` + listedPoolJSON + `],"harnessConfigs":[` + listedConfigJSON + `]`
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"sandboxes":[` + strings.Join(rows, ",") + `]` + arrays + `}`))
	}))
	t.Cleanup(s.Close)
	return s
}

// runListing runs a listing command against the server and returns what it
// printed and the query it sent.
func (s *listingServer) runListing(t *testing.T, args ...string) (string, url.Values) {
	t.Helper()
	s.mu.Lock()
	s.queries = nil
	s.mu.Unlock()
	cmd := NewRootCommand()
	var out strings.Builder
	cmd.SetOut(&out)
	cmd.SetErr(new(strings.Builder))
	cmd.SetArgs(append([]string{"--server", s.URL, "--project", "project-1"}, args...))
	if err := cmd.Execute(); err != nil {
		t.Fatalf("%v: %v", args, err)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.queries) != 1 {
		t.Fatalf("%v listed %d times, want once", args, len(s.queries))
	}
	return out.String(), s.queries[0]
}

func listedRows(t *testing.T, out string) []map[string]any {
	t.Helper()
	var body map[string][]map[string]any
	if err := json.Unmarshal([]byte(out), &body); err != nil {
		t.Fatalf("output = %s: %v", out, err)
	}
	if len(body) != 1 || len(body["sandboxes"]) != 3 {
		t.Fatalf("output = %s, want three sandboxes and no other key", out)
	}
	return body["sandboxes"]
}

// A listing prints the same rows whether the server answered in the compact
// form or, being older, embedded every object: the same table, and the same
// JSON with references in place of the pool and the harness config (ADR
// 27-01-01-612 §3, §5).
func TestListingReadsTheSameFromEitherFormOfServer(t *testing.T) {
	useTempServersFile(t)
	t.Setenv(hostid.EnvVar, "host_0123456789abcdef")
	t.Chdir(t.TempDir())
	older, newer := newListingServer(t, false), newListingServer(t, true)
	for _, command := range [][]string{{"ls"}, {"admin", "box", "ls"}} {
		for _, output := range []string{"table", "json", "full"} {
			args := append([]string{}, command...)
			switch output {
			case "json":
				args = append(args, "-o", "json")
			case "full":
				args = append(args, "-o", "json", "--full")
			}
			t.Run(strings.Join(args, " "), func(t *testing.T) {
				fromOlder, _ := older.runListing(t, args...)
				fromNewer, query := newer.runListing(t, args...)
				same := fromOlder == fromNewer
				if output != "table" {
					// Decoded, because the report's keys come in no fixed order.
					same = reflect.DeepEqual(listedRows(t, fromOlder), listedRows(t, fromNewer))
				}
				if !same {
					t.Fatalf("an older server's listing printed\n%s\nand a newer one's\n%s", fromOlder, fromNewer)
				}
				wantCompact := "true"
				if output == "full" {
					wantCompact = "false"
				}
				if got := query.Get("compact"); got != wantCompact {
					t.Fatalf("compact = %q, want %q", got, wantCompact)
				}
				if got := query.Get("view"); got != "" && got != "full" {
					t.Fatalf("view = %q, want the full one", got)
				}
				if output == "table" {
					if !strings.Contains(fromNewer, "codex") && !strings.Contains(fromNewer, "Codex") {
						t.Fatalf("table = %s, want the harness named", fromNewer)
					}
					// Each is from a part of the summary that only a compact row has.
					for _, want := range []string{"titled-", "oom-killed", "go failed to provision: no disk", "available"} {
						if strings.Count(fromNewer, want) != 3 {
							t.Fatalf("table = %s, want %q on every row", fromNewer, want)
						}
					}
					return
				}
				if strings.Contains(fromOlder, "secret-argv") {
					t.Fatalf("output = %s, want nothing that a newer server does not keep", fromOlder)
				}
				rows := listedRows(t, fromNewer)
				// Newest first, so the discobox with nothing embedded leads.
				if rows[0]["pool"] != nil || rows[0]["harnessConfig"] != nil || rows[0]["poolId"] != "pool_gone" {
					t.Fatalf("row = %v, want no pool and no harness config", rows[0])
				}
				for _, row := range rows[1:] {
					pool, config := row["pool"].(map[string]any), row["harnessConfig"].(map[string]any)
					runtime := row["runtime"].(map[string]any)
					if (runtime["agentStatus"] != nil) != (output == "full") || (runtime["agentSummary"] != nil) == (output == "full") {
						t.Fatalf("runtime = %v, want the whole report with --full and its summary without", runtime)
					}
					if output == "full" {
						if pool["memoryBytes"] != float64(64) || config["revision"] != float64(3) {
							t.Fatalf("row = %v, want the whole pool and harness config", row)
						}
						continue
					}
					if want := map[string]any{"id": "pool_1", "name": "metal"}; !reflect.DeepEqual(pool, want) {
						t.Fatalf("pool = %v, want %v", pool, want)
					}
					if want := map[string]any{"id": "hc_1", "slug": "codex", "name": "Codex"}; !reflect.DeepEqual(config, want) {
						t.Fatalf("harnessConfig = %v, want %v", config, want)
					}
				}
			})
		}
	}
}

// --full changes only the JSON, so it is refused where it would do nothing,
// before any server is asked.
func TestFullIsRefusedWithoutJSONOutput(t *testing.T) {
	useTempServersFile(t)
	server := newListingServer(t, true)
	for _, args := range [][]string{
		{"ls", "--full"},
		{"ls", "--full", "-q"},
		{"ls", "--full", "-o", "json", "-q"},
		{"admin", "box", "ls", "--full"},
	} {
		cmd := NewRootCommand()
		cmd.SetOut(new(strings.Builder))
		cmd.SetErr(new(strings.Builder))
		cmd.SetArgs(append([]string{"--server", server.URL, "--project", "project-1"}, args...))
		if err := cmd.Execute(); err == nil || !strings.Contains(err.Error(), "-o json") {
			t.Errorf("%v: err = %v, want it to ask for -o json", args, err)
		}
	}
	if len(server.queries) != 0 {
		t.Errorf("the server was asked %d times, want none", len(server.queries))
	}
}

// A field a newer server adds to the listing's own types is skipped, so the
// listing still prints (ADR 27-01-01-612 §4).
func TestListingSkipsFieldsAddedToItsOwnTypes(t *testing.T) {
	useTempServersFile(t)
	t.Setenv(hostid.EnvVar, "host_0123456789abcdef")
	t.Chdir(t.TempDir())
	const added = `"addedLater":{"x":1},`
	inner := fakeServerHandler("alpha")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, "/sandboxes") {
			inner.ServeHTTP(w, r)
			return
		}
		row := listedSandboxJSON(sandboxA, "2026-01-01T00:00:00Z")
		row = strings.Replace(row, `{"id"`, `{`+added+`"id"`, 1)
		row = strings.Replace(row, `"runtime":{`, `"runtime":{`+added, 1)
		config := strings.Replace(listedConfigJSON, `{`, `{`+added, 1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{` + added + `"sandboxes":[` + row + `],"pools":[],"harnessConfigs":[` + config + `]}`))
	}))
	t.Cleanup(srv.Close)
	cmd := NewRootCommand()
	var out strings.Builder
	cmd.SetOut(&out)
	cmd.SetErr(new(strings.Builder))
	cmd.SetArgs([]string{"--server", srv.URL, "--project", "project-1", "ls", "-q"})
	if err := cmd.Execute(); err != nil || out.String() != sandboxA+"\n" {
		t.Fatalf("ls -q = %q, %v, want the discobox listed", out.String(), err)
	}
}

// Only a report sent whole is reduced. One that a server already reduced is
// printed as it came, with what a later server adds to it.
func TestFullListingKeepsWhatALaterServerReports(t *testing.T) {
	for _, tc := range []struct{ name, report, want string }{
		{"reduced by the server", `{"sessions":[],"later":{"x":1}}`, `{"sessions":[],"later":{"x":1}}`},
		{"whole", `{"sessions":[],"ports":[{"port":1}],"resources":{"processes":[{"command":"secret-argv"}]}}`, `{"sessions":[]}`},
		{"whole, with no ports and no resources read", `{"sessions":[],"ports":[],"hooks":[]}`, `{"sessions":[]}`},
	} {
		var row apimodel.Sandbox
		var report apiclientgen.SandboxRuntimeAgentStatus
		if err := report.UnmarshalJSON([]byte(tc.report)); err != nil {
			t.Fatal(err)
		}
		row.Runtime.AgentStatus.SetTo(report)
		if err := reduceListedReport(&row); err != nil {
			t.Fatal(err)
		}
		encoded, err := row.Runtime.AgentStatus.Value.MarshalJSON()
		if err != nil {
			t.Fatal(err)
		}
		var got, want map[string]any
		if json.Unmarshal(encoded, &got) != nil || json.Unmarshal([]byte(tc.want), &want) != nil || !reflect.DeepEqual(got, want) {
			t.Errorf("%s: report = %s, want %s", tc.name, encoded, tc.want)
		}
	}
	var none apimodel.Sandbox
	if err := reduceListedReport(&none); err != nil || none.Runtime.AgentStatus.Set {
		t.Errorf("a row with no report = %+v, %v, want it unchanged", none.Runtime.AgentStatus, err)
	}
}
