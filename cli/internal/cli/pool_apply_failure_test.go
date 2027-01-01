package cli

import (
	"bytes"
	"strings"
	"testing"
	"time"

	"github.com/spf13/cobra"

	apiclientgen "github.com/discobox-ai/discobox/api/gen"
	apimodel "github.com/discobox-ai/discobox/api/model"
)

// A pool whose box keeps failing to take what moved in it says since when,
// how many times, since when its host has been the cause, and why, escaped,
// in the command, the listing's message (after a reconcile failure) and the
// console's card (ADR 26-12-08-241 §2); one whose box took it says nothing
// of it.
func TestAPoolSaysItsApplyKeepsFailing(t *testing.T) {
	pool := &apimodel.Pool{ID: "pool-1", Name: "boxd", ProviderInstanceId: "provider-1", State: "active"}
	pool.ApplyFailure = apiclientgen.NewOptPoolApplyFailure(apiclientgen.PoolApplyFailure{
		Since: restartedAt, Failures: 3264, HostSince: apiclientgen.NewOptDateTime(restartedAt.Add(time.Hour)),
		Reason: "its moved bundles did not apply: a filesystem in the pool's box is read-only\x1b]52;c;cHduZWQ=\x07\ntar: Cannot open: File exists",
	})
	write := func() string {
		cmd := &cobra.Command{}
		var out bytes.Buffer
		cmd.SetOut(&out)
		if err := (&App{output: "table"}).writePool(cmd, pool, readPoolSnapshots(t.Context(), nil, "", *pool)); err != nil {
			t.Fatal(err)
		}
		return out.String()
	}
	out := write()
	when := restartedAt.Local().Format("Jan 2 15:04")
	hostWhen := restartedAt.Add(time.Hour).Local().Format("Jan 2 15:04")
	if !strings.Contains(out, "APPLY FAILING") || !strings.Contains(out, "since "+when) || !strings.Contains(out, "3264 attempts, on its host since "+hostWhen+": its moved bundles did not apply") ||
		strings.ContainsAny(out, "\x1b\x07") {
		t.Fatalf("pool get printed:\n%s\nwant its failing apply, escaped", out)
	}
	if message := poolMessage(*pool); !strings.HasPrefix(message, "not updated: its moved bundles did not apply") || strings.ContainsAny(message, "\x1b\x07") {
		t.Fatalf("pool ls message = %q, want the kept box's reason, escaped", message)
	}
	var card bytes.Buffer
	if err := writePoolSnapshotsCard(&card, *pool, readPoolSnapshots(t.Context(), nil, "", *pool), false, restartedAt.Add(2*time.Hour)); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(card.String(), "Apply failing: since "+when+" (2 hours ago), 3264 attempts") || strings.ContainsAny(card.String(), "\x1b\x07") {
		t.Fatalf("pool card:\n%s\nwant its failing apply, escaped", card.String())
	}
	pool.ErrorMessage = apiclientgen.NewOptString("reconcile failed")
	if message := poolMessage(*pool); message != "reconcile failed" {
		t.Fatalf("pool ls message with a reconcile failure = %q, want the failure first", message)
	}
	pool.ErrorMessage = apiclientgen.OptString{}
	pool.ApplyFailure = apiclientgen.OptPoolApplyFailure{}
	if out := write(); strings.Contains(out, "APPLY FAILING") {
		t.Fatalf("a pool whose apply took:\n%s", out)
	}
	card.Reset()
	if err := writePoolSnapshotsCard(&card, *pool, readPoolSnapshots(t.Context(), nil, "", *pool), false, restartedAt); err != nil || strings.Contains(card.String(), "Apply failing") {
		t.Fatalf("card of a pool whose apply took:\n%s (%v)", card.String(), err)
	}
}
