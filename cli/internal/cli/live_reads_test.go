package cli

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

const hostileRefusal = `{"title":"Service Unavailable","status":503,"detail":"pool away\u001b[2J"}`

// livePool is pool id whose agent answers live reads. Its stored report still
// holds the snapshots an older agent left, which no reader may take for the
// pool's.
func livePool(id string) string {
	pool := strings.Replace(poolWithResources, `"id":"pool-1"`, `"id":"`+id+`","liveReads":true`, 1)
	return strings.Replace(pool, `"resources":{`, `"resources":{"snapshots":{"held":[{"key":"stale","builtAt":"2026-08-27T11:00:00Z","boxes":1}],"building":[],"failed":[]},`, 1)
}

// liveBox is a running discobox whose embedded pool answers live reads.
func liveBox(id, name, resources string) string {
	return strings.Replace(sandboxRuntime(id, name, resources), `"poolId":"pool-1"`, `"poolId":"pool-1","pool":`+livePool("pool-1"), 1)
}

// runCLIApart is runCLI with what went to stderr kept apart.
func runCLIApart(t *testing.T, serverURL string, args ...string) (stdout, stderr string) {
	t.Helper()
	root := NewRootCommand()
	setFlag(t, root, "server", serverURL)
	setFlag(t, root, "project", "project-1")
	var out, errOut bytes.Buffer
	root.SetOut(&out)
	root.SetErr(&errOut)
	root.SetArgs(args)
	if err := root.Execute(); err != nil {
		t.Fatalf("execute %v: %v\n%s%s", args, err, out.String(), errOut.String())
	}
	return out.String(), errOut.String()
}

// awayServer answers responses by path, and every path in refused as a
// pool that is away.
func awayServer(t *testing.T, responses map[string]string, refused ...string) *httptest.Server {
	t.Helper()
	server := httptest.NewServer(ignoringPortProbe(func(w http.ResponseWriter, r *http.Request) {
		for _, path := range refused {
			if r.URL.Path == path {
				w.Header().Set("Content-Type", "application/problem+json")
				w.WriteHeader(http.StatusServiceUnavailable)
				_, _ = w.Write([]byte(hostileRefusal))
				return
			}
		}
		body, ok := responses[r.URL.Path]
		if !ok {
			t.Errorf("unexpected request %s", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(server.Close)
	return server
}

// `admin pool get` asks a pool that answers for its snapshots, and with -o json
// puts them where the report held them. One that fails costs its own line, and
// an older report's snapshots are never shown in its place.
func TestPoolGetReadsSnapshotsFromThePool(t *testing.T) {
	pool, snapshots := "/projects/project-1/pools/pool-1", "/api/projects/project-1/pools/pool-1/snapshots"
	responses := map[string]string{"/projects/project-1/pools": `{"pools":[` + livePool("pool-1") + `]}`, pool: livePool("pool-1"), snapshots: reportedSnapshots}
	answers := awayServer(t, responses)
	if out := runCLI(t, answers.URL, "admin", "pool", "get", "pool-1"); !strings.Contains(out, "2 held, 2 building, 1 failed") || !strings.Contains(out, "3f2a91c0e4d1") || strings.Contains(out, "stale") {
		t.Errorf("pool get = %s", out)
	}
	type shown struct {
		Name      string `json:"name"`
		Resources struct {
			CPU       map[string]any `json:"cpu"`
			Snapshots *struct {
				Held []struct {
					Key string `json:"key"`
				} `json:"held"`
			} `json:"snapshots"`
		} `json:"resources"`
	}
	read := func(out string) (got shown) {
		t.Helper()
		if err := json.Unmarshal([]byte(out), &got); err != nil {
			t.Fatalf("%v: %s", err, out)
		}
		return got
	}
	out, _ := runCLIApart(t, answers.URL, "-o", "json", "admin", "pool", "get", "pool-1")
	if got := read(out); got.Resources.Snapshots == nil || len(got.Resources.Snapshots.Held) != 2 || got.Resources.CPU == nil {
		t.Errorf("json = %s", out)
	}

	away := awayServer(t, responses, snapshots)
	out, _ = runCLIApart(t, away.URL, "admin", "pool", "get", "pool-1")
	if !strings.Contains(out, "SNAPSHOTS") || !strings.Contains(out, `pool away\x1b[2J`) || !strings.Contains(out, "Default") || strings.Contains(out, "stale") || strings.Contains(out, "\x1b") {
		t.Errorf("pool get of a pool that is away = %q", out)
	}
	out, errOut := runCLIApart(t, away.URL, "-o", "json", "admin", "pool", "get", "pool-1")
	if got := read(out); got.Name != "Default" || got.Resources.Snapshots != nil || got.Resources.CPU == nil {
		t.Errorf("json of a pool that is away = %s", out)
	}
	if !strings.Contains(errOut, `pool away\x1b[2J`) || strings.Contains(out, `"processes"`) || strings.Contains(out, "COMMAND") {
		t.Errorf("stderr = %q, want why", errOut)
	}
}

// `admin box ls --snapshot-builds` and the console's card ask every pool at the
// same time, show each answer, and name each pool that gave none.
func TestEveryPoolsSnapshotsAreAskedTogether(t *testing.T) {
	// The two answering pools are each held until the other has been asked too.
	var asked sync.WaitGroup
	asked.Add(2)
	together := make(chan struct{})
	go func() { asked.Wait(); close(together) }()
	var once [2]sync.Once
	server := httptest.NewServer(ignoringPortProbe(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/projects/project-1":
			_, _ = w.Write([]byte(`{"id":"project-1","name":"one","default":true,"ownerUserId":"user-1","defaultPoolId":"pool-1","createdAt":"2026-08-27T11:00:00Z","updatedAt":"2026-08-27T11:00:00Z"}`))
		case "/projects/project-1/sandboxes":
			_, _ = w.Write([]byte(`{"sandboxes":[]}`))
		case "/projects/project-1/pools":
			_, _ = w.Write([]byte(`{"pools":[` + livePool("pool-1") + `,` + livePool("pool-away") + `,` + livePool("pool-2") + `]}`))
		case "/api/projects/project-1/pools/pool-1/snapshots", "/api/projects/project-1/pools/pool-2/snapshots":
			i := 0
			if strings.Contains(r.URL.Path, "pool-2") {
				i = 1
			}
			once[i].Do(asked.Done)
			select {
			case <-together:
			case <-time.After(10 * time.Second):
				t.Error("one pool was asked only after another had answered")
			}
			_, _ = w.Write([]byte(reportedSnapshots))
		default:
			w.Header().Set("Content-Type", "application/problem+json")
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(hostileRefusal))
		}
	}))
	t.Cleanup(server.Close)

	for _, format := range []string{"table", "json"} {
		out, errOut := runCLIApart(t, server.URL, "-o", format, "admin", "box", "ls", "--snapshot-builds")
		if strings.Count(out, "9b9b9b9b9b9b") != 2 || !strings.Contains(out, "pool-2") {
			t.Errorf("%s: %s, want both pools' builds", format, out)
		}
		if !strings.Contains(errOut, `pool-away could not be read: `) || !strings.Contains(errOut, `pool away\x1b[2J`) || strings.Contains(out, `"processes"`) || strings.Contains(out, "COMMAND") {
			t.Errorf("%s: stderr = %q, want the pool that did not answer named", format, errOut)
		}
	}

	client, err := newServerAPIClient(server.URL, http.DefaultClient)
	if err != nil {
		t.Fatal(err)
	}
	card, err := (&apiDataSource{app: &App{serverURL: server.URL}, client: client, projectID: "project-1"}).PoolSnapshots(t.Context(), "")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Count(card, "Snapshots: 2 held") != 2 || strings.Count(card, `Snapshots: could not be read: `) != 1 || strings.Contains(card, "\x1b") || strings.Contains(card, "stale") {
		t.Errorf("card = %q", card)
	}
}

// What a box started from is found in its pool's own list, and a list that
// could not be read is said to be, never taken for a snapshot that is gone.
func TestWhatABoxStartedFromIsFoundInThePoolsAnswer(t *testing.T) {
	box := strings.Replace(liveBox("sandbox-1", "one", ""), `"runtimeState":"running"`, `"runtimeState":"running","startedFrom":{"from":"snapshot","snapshot":"3f2a91c0e4d1aaaaaaaaaaaa"}`, 1)
	snapshots := "/api/projects/project-1/pools/pool-1/snapshots"
	responses := map[string]string{
		"/projects/project-1/sandboxes":           `{"sandboxes":[` + box + `]}`,
		"/projects/project-1/sandboxes/sandbox-1": box,
		"/projects/project-1/pools/pool-1":        livePool("pool-1"),
		snapshots:                                 reportedSnapshots,
	}
	for _, tc := range []struct {
		refused []string
		want    string
	}{
		{nil, "discobox-platform@aaaaaaaaaaaa"},
		{[]string{snapshots}, "its pool's snapshots could not be read: "},
	} {
		server := awayServer(t, responses, tc.refused...)
		if out := runCLI(t, server.URL, "admin", "box", "get", "one"); !strings.Contains(out, "started from snapshot 3f2a91c0e4d1aaaaaaaaaaaa: ") || !strings.Contains(out, tc.want) {
			t.Errorf("box get = %s, want %q", out, tc.want)
		}
		client, err := newServerAPIClient(server.URL, http.DefaultClient)
		if err != nil {
			t.Fatal(err)
		}
		card, err := (&apiDataSource{app: &App{serverURL: server.URL}, client: client, projectID: "project-1"}).StartedFrom(t.Context(), "", "sandbox-1")
		if err != nil || !strings.Contains(card, tc.want) || strings.Contains(card, "not listed") {
			t.Errorf("card = %q, %v, want %q", card, err, tc.want)
		}
	}
}

const liveProcesses = `{"sandboxId":"sandbox-1","observedAt":"2027-01-01T00:00:00Z","windowSeconds":30,"processes":[{"pid":7,"command":"vitest","cmdline":"vitest\u001b[2J run","cpuUsec":1,"vcpus":2.5,"virtualBytes":2,"residentBytes":1}]}`

// withoutStoredProcesses is a box's report from an agent that answers live
// reads, which carries no processes.
func withoutStoredProcesses(resources string) string {
	head, rest, _ := strings.Cut(resources, `"processes":[`)
	_, tail, _ := strings.Cut(rest, `],`)
	return head + tail
}

// `admin box resources` asks the pool for the processes, shows the age of
// their sample, and still shows the totals when the pool does not answer. A
// box that was not measured yet is not shown as one with no processes.
func TestBoxResourcesReadsProcessesFromThePool(t *testing.T) {
	// Its stored report still has processes, as just after its pool's agent
	// was upgraded. None of what follows may show them.
	box := liveBox("sandbox-1", "one", busySandboxResources)
	processes := "/api/projects/project-1/sandboxes/sandbox-1/processes"
	serve := func(answer string, refused ...string) *httptest.Server {
		return awayServer(t, map[string]string{
			"/projects/project-1/sandboxes":           `{"sandboxes":[` + box + `]}`,
			"/projects/project-1/sandboxes/sandbox-1": box,
			processes: answer,
		}, refused...)
	}
	get := func(server *httptest.Server, args ...string) (string, string) {
		return runCLIApart(t, server.URL, append(args, "admin", "box", "resources", "one")...)
	}
	out, errOut := get(serve(liveProcesses))
	for _, want := range []string{"3.71", "Processes observed ", ", over 30s", "2.50", `vitest\x1b[2J run`} {
		if !strings.Contains(out, want) {
			t.Errorf("resources lack %q:\n%s", want, out)
		}
	}
	if errOut != "" || strings.Contains(out, "\x1b") {
		t.Errorf("stderr = %q, stdout = %q", errOut, out)
	}
	if out, _ := get(serve(liveProcesses), "-o", "json"); !strings.Contains(out, `"vcpus": 2.5`) || !strings.Contains(out, `"processCount": 42`) {
		t.Errorf("json = %s", out)
	}
	if out, _ := get(serve(`{"sandboxId":"sandbox-1","processes":[]}`)); !strings.Contains(out, "Processes not measured yet.") || strings.Contains(out, "COMMAND") {
		t.Errorf("unmeasured = %s", out)
	}
	if out, _ := get(serve(`{"sandboxId":"sandbox-1","processes":[]}`), "-o", "json"); strings.Contains(out, `"processes"`) {
		t.Errorf("unmeasured json = %s, want no list of processes", out)
	}
	for _, format := range []string{"table", "json"} {
		out, errOut := get(serve("", processes), "-o", format)
		if !strings.Contains(out, "42") || !strings.Contains(errOut, `Processes could not be read: `) || !strings.Contains(errOut, `pool away\x1b[2J`) || strings.Contains(out, `"processes"`) || strings.Contains(out, "COMMAND") {
			t.Errorf("%s: stdout = %q, stderr = %q, want the totals and why", format, out, errOut)
		}
	}
}

// A stopped box has no processes, which is said as a fact about the box and
// not as a failed request.
func TestBoxResourcesSaysThatAStoppedBoxIsNotRunning(t *testing.T) {
	box := liveBox("sandbox-1", "one", withoutStoredProcesses(busySandboxResources))
	server := httptest.NewServer(ignoringPortProbe(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/projects/project-1/sandboxes":
			_, _ = w.Write([]byte(`{"sandboxes":[` + box + `]}`))
		case "/projects/project-1/sandboxes/sandbox-1":
			_, _ = w.Write([]byte(box))
		default:
			w.Header().Set("Content-Type", "application/problem+json")
			w.WriteHeader(http.StatusConflict)
			_, _ = w.Write([]byte(`{"title":"Conflict","status":409,"detail":"discobox sandbox-1 is not running, and this request does not start it"}`))
		}
	}))
	t.Cleanup(server.Close)
	if out, errOut := runCLIApart(t, server.URL, "admin", "box", "resources", "one"); errOut != "Processes could not be read: the discobox is not running\n" || !strings.Contains(out, "MEMORY") {
		t.Errorf("stdout = %s, stderr = %q", out, errOut)
	}
}

// `admin pool resources` asks for processes only with --processes, in one
// request for the whole pool.
func TestPoolResourcesReadsProcessesInOneRequest(t *testing.T) {
	processes := "/api/projects/project-1/pools/pool-1/processes"
	server := awayServer(t, map[string]string{
		"/projects/project-1/pools":        `{"pools":[` + livePool("pool-1") + `]}`,
		"/projects/project-1/pools/pool-1": livePool("pool-1"),
		"/projects/project-1/sandboxes": `{"sandboxes":[` + liveBox("sandbox-1", "one", withoutStoredProcesses(busySandboxResources)) + `,` +
			liveBox("sandbox-2", "two", idleSandboxResources) + `]}`,
		processes: `{"sandboxes":[` + liveProcesses + `]}`,
	})
	out, _ := runCLIApart(t, server.URL, "admin", "pool", "resources", "pool-1", "--processes")
	if !strings.Contains(out, "vitest") || strings.Count(out, "Processes observed") != 1 {
		t.Errorf("resources = %s, want the running box's processes alone", out)
	}
	if out, _ := runCLIApart(t, server.URL, "-o", "json", "admin", "pool", "resources", "pool-1", "--processes"); !strings.Contains(out, "vitest") {
		t.Errorf("json = %s", out)
	}
	away := awayServer(t, map[string]string{
		"/projects/project-1/pools":        `{"pools":[` + livePool("pool-1") + `]}`,
		"/projects/project-1/pools/pool-1": livePool("pool-1"),
		"/projects/project-1/sandboxes":    `{"sandboxes":[` + liveBox("sandbox-1", "one", busySandboxResources) + `]}`,
	}, processes)
	out, errOut := runCLIApart(t, away.URL, "admin", "pool", "resources", "pool-1", "--processes")
	if !strings.Contains(out, "total") || !strings.Contains(errOut, "Processes could not be read: ") {
		t.Errorf("stdout = %s, stderr = %s, want the totals and why", out, errOut)
	}
	for _, flags := range [][]string{{}, {"--processes"}} {
		if out, _ := runCLIApart(t, away.URL, append([]string{"-o", "json", "admin", "pool", "resources", "pool-1"}, flags...)...); strings.Contains(out, `"processes"`) || !strings.Contains(out, `"processCount"`) {
			t.Errorf("json %v = %s, want the report without its stored processes", flags, out)
		}
	}
	if out, errOut := runCLIApart(t, away.URL, "admin", "pool", "resources", "pool-1"); errOut != "" || !strings.Contains(out, "total") {
		t.Errorf("without --processes: stdout = %s, stderr = %s, want no request for them", out, errOut)
	}
}
