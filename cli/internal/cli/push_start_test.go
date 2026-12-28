package cli

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	apiclientgen "github.com/discobox-ai/discobox/api/gen"
	apimodel "github.com/discobox-ai/discobox/api/model"
	"github.com/discobox-ai/discobox/cli/internal/sandboxcreate"
	"github.com/discobox-ai/discobox/internal/hostid"
)

// owedBox is a stub control plane holding one discobox owed its delivery. The
// delivery is made by the push reaching the stub's Git origin: the stub refuses
// it as an overlapping one is refused, and from then on reads as delivered.
type owedBox struct {
	mu sync.Mutex
	// state, power, revision and errorMessage are the discobox as it reads
	// now. An empty power or revision is absent.
	state, power, revision, errorMessage string
	generation, observed                 int
	delivered                            bool

	// onDelivered changes the discobox as its delivery is reported, and
	// onRead at each read once it is delivered, given how many came before.
	onDelivered func(*owedBox)
	onRead      func(*owedBox, int)
	// start answers a start with a status, and may change the discobox.
	start func(*owedBox) (int, string)
	// problemType is the type of the problem a refused start is answered with.
	problemType string

	reads    int
	requests []string
	starts   []string
}

func (b *owedBox) serve(t *testing.T) (*App, *apiclientgen.Client) {
	t.Helper()
	dir, commit := pushRepo(t)
	t.Setenv(hostid.EnvVar, thisHost)
	t.Setenv("GIT_TERMINAL_PROMPT", "0")
	record := func() map[string]any {
		runtime := map[string]any{
			"state": b.state, "desiredState": "present", "displayState": "starting",
			"generation": b.generation, "observedGeneration": b.observed,
		}
		for key, value := range map[string]string{"runtimeState": b.power, "powerRevision": b.revision, "errorMessage": b.errorMessage} {
			if value != "" {
				runtime[key] = value
			}
		}
		if b.delivered {
			runtime["sourceDeliveredAt"] = "2026-01-01T00:00:00Z"
		}
		return map[string]any{
			"id": "sbx_1", "projectId": "project-1", "createdByUserId": "user-1", "displayName": "box",
			"config": map[string]any{"name": "box", "image": "", "source": map[string]any{
				"kind": "git", "slug": "primary", "delivery": "push", "localDirectory": dir,
				"checkout": map[string]any{"commit": commit, "refName": "main", "refType": "branch"},
			}},
			"origin": map[string]any{"hostId": thisHost}, "runtime": runtime,
			"createdAt": "2026-01-01T00:00:00Z", "updatedAt": "2026-01-01T00:00:00Z",
		}
	}
	const box = "/projects/project-1/sandboxes/sbx_1"
	server := httptest.NewServer(ignoringPortProbe(func(w http.ResponseWriter, r *http.Request) {
		b.mu.Lock()
		defer b.mu.Unlock()
		answer := func(status int, body any) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(status)
			_ = json.NewEncoder(w).Encode(body)
		}
		switch {
		case r.URL.Path == box:
			b.requests = append(b.requests, "read")
			if b.delivered {
				if b.onRead != nil {
					b.onRead(b, b.reads)
				}
				b.reads++
			}
			answer(http.StatusOK, record())
		case r.URL.Path == box+"/repair":
			b.requests = append(b.requests, "repair")
			b.state, b.power, b.revision, b.errorMessage = "awaiting_source", "stopped", "8", ""
			answer(http.StatusOK, record())
		case r.URL.Path == box+"/start":
			b.requests = append(b.requests, "start")
			body, _ := io.ReadAll(r.Body)
			b.starts = append(b.starts, strings.TrimSpace(string(body)))
			status, detail := http.StatusAccepted, ""
			if b.start != nil {
				status, detail = b.start(b)
			}
			if status == http.StatusAccepted {
				answer(status, record())
				return
			}
			w.Header().Set("Content-Type", "application/problem+json")
			w.WriteHeader(status)
			problem := map[string]any{"status": status, "title": http.StatusText(status), "detail": detail}
			if b.problemType != "" {
				problem["type"] = b.problemType
			}
			_ = json.NewEncoder(w).Encode(problem)
		case strings.Contains(r.URL.Path, "git-origins"):
			if !b.delivered {
				b.requests = append(b.requests, "deliver")
				b.delivered = true
				b.generation++
				if b.onDelivered != nil {
					b.onDelivered(b)
				}
			}
			w.WriteHeader(http.StatusNotFound)
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(server.Close)
	client, err := newServerAPIClient(server.URL, http.DefaultClient)
	if err != nil {
		t.Fatal(err)
	}
	return &App{serverURL: server.URL}, client
}

// converge is the server finishing the create the delivery caused.
func converge(b *owedBox) { b.state, b.observed = "ready", b.generation }

func parkedBox(power string) *owedBox {
	return &owedBox{state: "awaiting_source", power: power, revision: "7", generation: 1, observed: 1, onDelivered: converge}
}

func startOwed(t *testing.T, box *owedBox) (steps []string, err error) {
	t.Helper()
	app, client := box.serve(t)
	handled, err := app.deliverAndStart(t.Context(), client, "project-1", "sbx_1", func(step string) { steps = append(steps, step) }, sandboxcreate.DeliveryOptions{})
	if !handled {
		t.Fatalf("handled = false, want the owed discobox delivered; err = %v", err)
	}
	if !slices.Contains(box.requests, "deliver") {
		t.Fatalf("requests = %v, want the source delivered", box.requests)
	}
	return steps, err
}

// A discobox that is down once its source is delivered is started, on the
// revision read before the delivery, and one that is up or that no pool has
// reported is sent no start (ADR 26-12-22-301 §1).
func TestAStartRunsADiscoboxThatIsDownAfterItsDelivery(t *testing.T) {
	for _, tc := range []struct {
		power string
		want  []string
	}{
		{"stopped", []string{`{"ifPowerRevision":"7"}`}},
		{"stopping", []string{`{"ifPowerRevision":"7"}`}},
		{"suspended", []string{`{"ifPowerRevision":"7"}`}},
		{"running", nil},
		{"starting", nil},
		{"", nil},
	} {
		t.Run("reads "+tc.power, func(t *testing.T) {
			box := parkedBox(tc.power)
			if _, err := startOwed(t, box); err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(box.starts, tc.want) {
				t.Fatalf("starts = %q, want %q", box.starts, tc.want)
			}
		})
	}
}

// What is read is the discobox after the delivery: one that went down while
// its source was being pushed is started too.
func TestAStartRunsADiscoboxThatWentDownDuringItsDelivery(t *testing.T) {
	box := parkedBox("running")
	box.onDelivered = func(b *owedBox) { converge(b); b.power = "stopped" }
	if _, err := startOwed(t, box); err != nil {
		t.Fatal(err)
	}
	if len(box.starts) != 1 {
		t.Fatalf("starts = %q, want one", box.starts)
	}
}

// The start waits for the create the delivery caused, and says so. A discobox
// that reads ready on an older generation has not finished it.
func TestAStartWaitsForTheCreateItsDeliveryCaused(t *testing.T) {
	box := parkedBox("stopped")
	box.onDelivered = nil
	box.onRead = func(b *owedBox, read int) {
		switch read {
		case 2:
			b.state = "ready"
		case 3:
			converge(b)
		}
	}
	box.start = func(b *owedBox) (int, string) {
		if b.observed != b.generation {
			t.Error("the start was sent before the create finished")
		}
		return http.StatusAccepted, ""
	}
	steps, err := startOwed(t, box)
	if err != nil {
		t.Fatal(err)
	}
	if len(box.starts) != 1 {
		t.Fatalf("starts = %q, want one", box.starts)
	}
	waiting := slices.Index(steps, string(sandboxcreate.StepAwaitingCreate))
	starting := slices.Index(steps, string(sandboxcreate.StepStarting))
	if waiting < 0 || starting < waiting {
		t.Fatalf("steps = %q, want the wait narrated and then the start", steps)
	}
	if slices.Contains(steps, "waiting for source delivery") {
		t.Fatalf("steps = %q, want nothing said to be waiting for a source already delivered", steps)
	}
}

// A create that fails ends the command with its error, and no start is sent.
func TestAStartReportsTheCreateThatFailedAfterItsDelivery(t *testing.T) {
	box := parkedBox("stopped")
	box.onDelivered = func(b *owedBox) { converge(b); b.state, b.errorMessage = "failed", "no space left" }
	_, err := startOwed(t, box)
	if err == nil || !strings.Contains(err.Error(), "no space left") {
		t.Fatalf("err = %v, want the create's error", err)
	}
	if len(box.starts) != 0 {
		t.Fatalf("starts = %q, want none", box.starts)
	}
}

// The repair a delivery makes supersedes nothing: the start carries the
// revision that repair answered with, not the one read before it.
func TestAStartCarriesTheRevisionOfItsOwnRepair(t *testing.T) {
	box := parkedBox("stopped")
	box.state, box.errorMessage = "failed", "gave up waiting for the source"
	if _, err := startOwed(t, box); err != nil {
		t.Fatal(err)
	}
	if want := []string{`{"ifPowerRevision":"8"}`}; !slices.Equal(box.starts, want) {
		t.Fatalf("starts = %q, want %q", box.starts, want)
	}
}

// A server from before the revision gives none, and the start names none: that
// server refuses a field it does not know.
func TestAStartNamesNoRevisionToAServerThatGaveNone(t *testing.T) {
	box := parkedBox("stopped")
	box.revision = ""
	if _, err := startOwed(t, box); err != nil {
		t.Fatal(err)
	}
	if want := []string{`{}`}; !slices.Equal(box.starts, want) {
		t.Fatalf("starts = %q, want %q", box.starts, want)
	}
}

// A start the server refuses fails the command, unless the discobox runs
// because somebody else's start is what replaced it (ADR 26-12-22-301 §3). A
// conflict that does not say so is this start's own: the server accepted the
// start and stopped waiting, and what comes up is this start's doing.
func TestAStartRefusedAfterItsDelivery(t *testing.T) {
	const refusal = "the server's refusal"
	const superseded = apimodel.ErrorTypeStartSuperseded
	old := otherStartWait
	otherStartWait = 3 * time.Second
	t.Cleanup(func() { otherStartWait = old })
	for _, tc := range []struct {
		name   string
		status int
		typ    string
		power  string
		// late has the pool report power only two reads after the refusal.
		late bool
		ok   bool
	}{
		{"somebody else stopped it", http.StatusConflict, superseded, "stopped", false, false},
		{"somebody else started it", http.StatusConflict, superseded, "running", false, true},
		{"somebody else started it, reported late", http.StatusConflict, superseded, "running", true, true},
		{"somebody else's start has not finished", http.StatusConflict, superseded, "starting", false, false},
		{"the server stopped waiting for it", http.StatusConflict, "", "starting", false, false},
		{"the server stopped waiting for it, and it came up", http.StatusConflict, "", "running", false, false},
		{"the start itself failed", http.StatusInternalServerError, "", "running", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			box := parkedBox("stopped")
			box.problemType = tc.typ
			box.start = func(b *owedBox) (int, string) {
				if !tc.late {
					b.power = tc.power
					return tc.status, refusal
				}
				refused := b.reads
				b.onRead = func(b *owedBox, read int) {
					if read >= refused+2 {
						b.power = tc.power
					}
				}
				return tc.status, refusal
			}
			_, err := startOwed(t, box)
			if tc.ok {
				if err != nil {
					t.Fatalf("err = %v, want none: the discobox runs", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), refusal) || !strings.Contains(err.Error(), "has its source") {
				t.Fatalf("err = %v, want the server's refusal, and that the source is delivered", err)
			}
		})
	}
}

// A start can join a delivery another attach in this process is making. The
// repair in that delivery counts against the start's revision only when the
// start read it before the repair.
func TestTheRevisionOfAStartThatJoinedADelivery(t *testing.T) {
	revision := apiclientgen.NewOptString
	repaired := deliveryOutcome{didRepair: true, read: revision("7"), repaired: revision("8")}
	for _, tc := range []struct {
		name    string
		outcome deliveryOutcome
		before  string
		want    string
	}{
		{"no repair", deliveryOutcome{read: revision("7")}, "7", "7"},
		{"read before the repair", repaired, "7", "8"},
		{"read after the repair", repaired, "8", "8"},
		{"read after the repair and a later stop", repaired, "9", "9"},
	} {
		if got := tc.outcome.startRevision(revision(tc.before)); got != revision(tc.want) {
			t.Errorf("%s: revision = %q, want %q", tc.name, got.Value, tc.want)
		}
	}
}
