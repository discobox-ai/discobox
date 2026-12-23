package cli

import (
	"fmt"
	"io"
	"strings"
	"time"

	apimodel "github.com/discobox-ai/discobox/api/model"
)

// The console's pool cards (ADR 26-11-17-316 §7), as text: a pool's
// snapshots, builds and failed plans from the rows `discobox admin pool get`
// prints its table from, and what one box started from, worded as `discobox
// admin box get`'s STARTED FROM column is. Everything a pool or a build guest
// wrote is escaped on the way, as there. The data source's reads are in
// tui_pools.go.

// writeStartedFrom is a box's start on the card, in the STARTED FROM
// column's words, with "not reported" for the column's "-": an agent that did
// not say is never guessed as the base. A snapshot is followed by the plan its
// pool lists it under, or why that cannot be said — the pool (nil when the box
// names none) could not be read, or no longer lists it.
func writeStartedFrom(w io.Writer, sandbox apimodel.Sandbox, pool *apimodel.Pool, poolErr error) {
	started := formatSandboxStartedFrom(sandbox)
	if started == "-" {
		started = "not reported"
	}
	fmt.Fprintf(w, "Started from: %s", terminalSafe(started))
	from, _ := sandbox.Runtime.StartedFrom.Get()
	if reason := from.Reason.Or(""); reason != "" {
		fmt.Fprintf(w, "\nWhy:          %s", terminalSafe(reason))
	}
	if from.From != "snapshot" && from.From != "warm" {
		return
	}
	label, detail := "Plan:        ", "its pool cannot be read: "
	if from.From == "warm" {
		label = "Warm image:  "
	}
	switch {
	case poolErr != nil:
		detail += poolErr.Error()
	case pool == nil:
		detail = "the box names no pool"
	case from.From == "warm":
		held, listed := heldWarmImage(*pool, from.Warm.Or(""))
		if !listed {
			detail = "not listed by its pool (replaced or removed since, or not reported)"
			break
		}
		detail = fmt.Sprintf("%s at %s, %s as %s, over snapshot %s", held.Remote, shortSnapshotKey(held.Commit),
			held.Target, held.Account, shortSnapshotKey(held.Snapshot))
	default:
		held, listed := heldSnapshot(*pool, from.Snapshot.Or(""))
		if !listed {
			detail = "not listed by its pool (removed since, or not reported)"
			break
		}
		planned, known := held.Plan.Get()
		detail = formatSnapshotPlan(planned, known)
	}
	fmt.Fprintf(w, "\n%s %s", label, terminalSafe(detail))
}

// writePoolSnapshotsCard is one pool on a card: its name and the summary
// `admin pool get` prints, then each of its rows as a block — a heading line,
// then its plan, then a failed build's error whole — since a card wraps at the
// window's width and the command's table is wider than most windows.
func writePoolSnapshotsCard(w io.Writer, pool apimodel.Pool, isDefault bool, now time.Time) error {
	name := terminalSafe(strings.TrimSpace(pool.Name))
	if name == "" {
		name = terminalSafe(pool.ID)
	}
	if isDefault {
		name += " (default)"
	}
	summary, snapshots := poolSnapshotsSummary(pool)
	if _, err := fmt.Fprintf(w, "Pool %s\n", name); err != nil {
		return err
	}
	// The last restart of its host that stopped its discoboxes, which is the
	// one place the console names it whole (ADR 26-12-02-200 §5).
	if restart, ok := pool.LastRestart.Get(); ok {
		if _, err := fmt.Fprintf(w, "Last restart: %s\n", formatPoolRestart(restart, now)); err != nil {
			return err
		}
	}
	// Its box not taking what moved in it, run whole (ADR 26-12-08-241 §2).
	if failure, ok := pool.ApplyFailure.Get(); ok {
		if _, err := fmt.Fprintf(w, "Apply failing: %s\n", formatPoolApplyFailure(failure, now)); err != nil {
			return err
		}
	}
	if _, err := fmt.Fprintf(w, "Snapshots: %s\n", summary); err != nil {
		return err
	}
	if snapshots == nil {
		return nil
	}
	for _, r := range poolSnapshotRows(*snapshots, now) {
		// A failure's when already says it failed.
		heading := r.key + "  " + r.state + ", " + r.when
		if strings.HasPrefix(r.when, r.state+" ") {
			heading = r.key + "  " + r.when
		}
		if r.detail != "" {
			heading += " · " + r.detail
		}
		fmt.Fprintf(w, "\n%s\n  %s\n", terminalSafe(heading), terminalSafe(r.plan))
		if r.state != "failed" {
			continue
		}
		reason := "(no reason recorded)"
		if r.hasReason {
			reason = r.reason
		}
		for _, line := range strings.Split(strings.TrimRight(terminalSafeMultiline(reason), "\n"), "\n") {
			fmt.Fprintln(w, "  "+line)
		}
	}
	return nil
}
