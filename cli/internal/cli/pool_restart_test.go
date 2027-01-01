package cli

import (
	"bytes"
	"strings"
	"testing"
	"time"

	"github.com/spf13/cobra"

	apiclientgen "github.com/discobox-ai/discobox/api/gen"
	apimodel "github.com/discobox-ai/discobox/api/model"
	"github.com/discobox-ai/discobox/cli/internal/tui"
)

// restartedAt is when the pool restart in these tests began.
var restartedAt = time.Date(2026, 12, 2, 5, 0, 0, 0, time.UTC)

// restartReason carries an escape sequence, as a provider's error could.
const restartReason = "pool agent has not reported since 2026-12-02T04:55:00Z; the pool's VM did not answer: its Docker daemon did not answer within 15s\x1b]52;c;cHduZWQ=\x07"

func stoppedByPoolRestart() apimodel.Sandbox {
	var sb apimodel.Sandbox
	sb.Runtime.State = apiclientgen.SandboxRuntimeStateReady
	sb.Runtime.RuntimeState = apiclientgen.NewOptSandboxRuntimeRuntimeState(apiclientgen.SandboxRuntimeRuntimeStateStopped)
	sb.Runtime.DisplayState = apiclientgen.NewOptSandboxRuntimeDisplayState(apiclientgen.SandboxRuntimeDisplayStateStopped)
	sb.Runtime.PoolRestart = apiclientgen.NewOptSandboxPoolRestart(apiclientgen.SandboxPoolRestart{At: restartedAt, Reason: restartReason})
	return sb
}

// A box a pool restart stopped says so where a listing puts its message —
// when, and why, escaped — unless a reconcile failure has the place
// (ADR 26-12-02-200 §5).
func TestAListingSaysAPoolRestartStoppedTheBox(t *testing.T) {
	sb := stoppedByPoolRestart()
	message := sandboxMessage(sb)
	want := "stopped: its pool's VM was restarted at " + restartedAt.Local().Format("Jan 2 15:04") + ": pool agent has not reported since"
	if !strings.HasPrefix(message, want) || !strings.Contains(message, "within 15s") {
		t.Fatalf("message = %q, want it to begin %q", message, want)
	}
	if strings.ContainsAny(message, "\x1b\x07") {
		t.Fatalf("message = %q, want the reason's escape sequence escaped", message)
	}
	sb.Runtime.ErrorMessage = apiclientgen.NewOptString("ensure failed")
	if message := sandboxMessage(sb); message != "ensure failed" {
		t.Fatalf("message with a reconcile failure = %q, want the failure", message)
	}
	if message := sandboxMessage(apimodel.Sandbox{}); message != "" {
		t.Fatalf("a box no restart stopped says %q", message)
	}
}

// The console's row says it under the cursor, as it says why a box powered
// itself down, and changes nothing else: the box is plainly stopped, with no
// warning on it. Of a power-down and a restart, the later is said.
func TestTheConsoleRowSaysAPoolRestartStoppedTheBox(t *testing.T) {
	row := toTUISandbox(stoppedByPoolRestart(), "")
	if row.State != tui.StateStopped || row.Message != "" || !strings.HasPrefix(row.Down, "stopped: its pool's VM was restarted at ") {
		t.Fatalf("row = %s, message %q, down %q; want stopped, no message, and the restart under the cursor", row.State, row.Message, row.Down)
	}

	sb := stoppedByPoolRestart()
	sb.Runtime.PowerDown = apiclientgen.NewOptSandboxPowerDown(apiclientgen.SandboxPowerDown{Reason: apiclientgen.SandboxPowerDownReasonIdle, At: restartedAt.Add(-time.Hour)})
	if got := downSentence(sb); !strings.HasPrefix(got, "stopped: its pool's VM") {
		t.Fatalf("a restart after an idle stop reads %q, want the restart", got)
	}
	sb.Runtime.PowerDown = apiclientgen.NewOptSandboxPowerDown(apiclientgen.SandboxPowerDown{Reason: apiclientgen.SandboxPowerDownReasonIdle, At: restartedAt.Add(time.Hour)})
	if got := downSentence(sb); got != "stopped while idle" {
		t.Fatalf("an idle stop after a restart reads %q, want the idle stop", got)
	}
}

// An event of a box a pool restart stopped says why in a word, as it says a
// power-down's; -o json carries the record whole.
func TestAnEventSaysAPoolRestartStoppedTheBox(t *testing.T) {
	cmd := &cobra.Command{}
	var out bytes.Buffer
	cmd.SetOut(&out)
	data := sandboxEventData{SandboxID: "sbx_a", State: "ready", RuntimeState: "stopped", PoolRestart: &sandboxEventPoolRestart{At: restartedAt, Reason: "the pool's VM was gone"}}
	if err := (&App{}).writeSandboxEvent(cmd, sandboxEvent{Event: "sandbox.updated", Data: data}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "power=stopped  why=pool-restart") {
		t.Fatalf("printed %q, want why=pool-restart", out.String())
	}
	out.Reset()
	if err := (&App{output: "json"}).writeSandboxEvent(cmd, sandboxEvent{Event: "sandbox.updated", Data: data}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), `"poolRestart":{"at":"2026-12-02T05:00:00Z","reason":"the pool's VM was gone"}`) {
		t.Fatalf("printed %q, want the restart as the API serves it", out.String())
	}
}

// A pool's view says when its host was last restarted with its boxes
// stopped, why, and how many it stopped, in the command and on the
// console's pool card.
func TestAPoolSaysItsLastRestart(t *testing.T) {
	pool := &apimodel.Pool{ID: "pool-1", Name: "local", ProviderInstanceId: "provider-1", State: "active"}
	pool.LastRestart = apiclientgen.NewOptPoolRestart(apiclientgen.PoolRestart{At: restartedAt, Reason: restartReason, SandboxIds: []string{"sbx_a", "sbx_b"}})
	cmd := &cobra.Command{}
	var out bytes.Buffer
	cmd.SetOut(&out)
	if err := (&App{output: "table"}).writePool(cmd, pool, readPoolSnapshots(t.Context(), nil, "", *pool)); err != nil {
		t.Fatal(err)
	}
	when := restartedAt.Local().Format("Jan 2 15:04")
	if !strings.Contains(out.String(), "LAST RESTART") || !strings.Contains(out.String(), when) || !strings.Contains(out.String(), "pool agent has not reported") ||
		strings.ContainsAny(out.String(), "\x1b\x07") {
		t.Fatalf("pool get printed:\n%s\nwant its last restart, escaped", out.String())
	}

	var card bytes.Buffer
	if err := writePoolSnapshotsCard(&card, *pool, readPoolSnapshots(t.Context(), nil, "", *pool), false, restartedAt.Add(3*time.Minute)); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(card.String(), "Last restart: "+when+" (3 minutes ago): pool agent has not reported") ||
		!strings.Contains(card.String(), "; it stopped 2 discoboxes") {
		t.Fatalf("pool card:\n%s\nwant its last restart", card.String())
	}
	pool.LastRestart = apiclientgen.OptPoolRestart{}
	card.Reset()
	if err := writePoolSnapshotsCard(&card, *pool, readPoolSnapshots(t.Context(), nil, "", *pool), false, restartedAt); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(card.String(), "Last restart") {
		t.Fatalf("a pool never restarted:\n%s", card.String())
	}
}
