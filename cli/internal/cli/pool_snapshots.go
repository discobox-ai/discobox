package cli

import (
	"context"
	"fmt"
	"io"
	"strings"
	"text/tabwriter"
	"time"

	apiclientgen "github.com/discobox-ai/discobox/api/gen"
	apimodel "github.com/discobox-ai/discobox/api/model"
)

// A pool's snapshots, as its own resource report lists them (ADR
// 26-11-17-316 §7): what it holds, builds and failed to build. The pool alone
// decides what to do with any of them; this only shows them. A build's error
// can end with the build guest's own output, so every line is escaped as it
// is written (REVIEW.md).

// snapshotKeyWidth is how much of a snapshot's key a table shows: enough to
// tell a pool's snapshots apart and to find a box's in its pool's list.
const snapshotKeyWidth = 12

// poolSnapshotsSummary is the pool view's one-line account of its snapshots:
// how many it holds, builds and failed to build, or that its agent did not
// report them.
func poolSnapshotsSummary(pool apimodel.Pool) (string, *apimodel.PoolSnapshots) {
	report, ok := poolResourceReport(&pool)
	if !ok {
		return "not reported", nil
	}
	snapshots, ok := report.Snapshots.Get()
	if !ok {
		return "not reported", nil
	}
	warm, reportsWarm := snapshots.Warm.Get()
	if len(snapshots.Held)+len(snapshots.Building)+len(snapshots.Failed)+len(warm.Held)+len(warm.Building)+len(warm.Failed) == 0 {
		return "none", &snapshots
	}
	summary := fmt.Sprintf("%d held, %d building, %d failed", len(snapshots.Held), len(snapshots.Building), len(snapshots.Failed))
	if reportsWarm {
		summary += fmt.Sprintf(" · warm images %d held, %d building, %d failed", len(warm.Held), len(warm.Building), len(warm.Failed))
	}
	return summary, &snapshots
}

// snapshotRow is one snapshot, build or failed plan as a person reads it:
// its short key, what it is doing, when, the plan it is for, what else the
// pool said of it, and a failed build's error. None of it is escaped yet:
// each writer escapes as it lays it out.
type snapshotRow struct {
	key, state, when, plan, detail string
	// reason is a failed build's error, whole; empty for the rest. hasReason
	// tells a failure with no recorded reason from one with an empty one.
	reason    string
	hasReason bool
}

// poolSnapshotRows is the pool's snapshots as rows: held first, then builds
// (running or queued), then failed plans.
func poolSnapshotRows(snapshots apimodel.PoolSnapshots, now time.Time) []snapshotRow {
	rows := make([]snapshotRow, 0, len(snapshots.Held)+len(snapshots.Building)+len(snapshots.Failed))
	for _, held := range snapshots.Held {
		var detail []string
		if size, ok := held.SizeBytes.Get(); ok {
			detail = append(detail, formatBytes(size))
		}
		detail = append(detail, pluralCount(held.Boxes, "box", "boxes"))
		if used, ok := held.LastUsedAt.Get(); ok {
			detail = append(detail, "last used "+formatRelativeTime(now, used))
		}
		plan, _ := held.Plan.Get()
		rows = append(rows, snapshotRow{key: shortSnapshotKey(held.Key), state: "held", when: "built " + formatRelativeTime(now, held.BuiltAt),
			plan: formatSnapshotPlan(plan, held.Plan.Set), detail: strings.Join(detail, ", ")})
	}
	for _, build := range snapshots.Building {
		state, when := snapshotBuildState(build, now)
		// What it runs in and what it is provisioning (ADR 26-11-23-004 §7).
		var detail []string
		if box, ok := build.Box.Get(); ok {
			detail = append(detail, "in "+box)
		}
		if build.Progress.Set {
			detail = append(detail, snapshotBuildProgress(build.Progress))
		}
		rows = append(rows, snapshotRow{key: shortSnapshotKey(build.Key), state: state, when: when, plan: formatSnapshotPlan(build.Plan, true), detail: strings.Join(detail, ", ")})
	}
	for _, failed := range snapshots.Failed {
		plan, _ := failed.Plan.Get()
		reason, hasReason := failed.Error.Get()
		rows = append(rows, snapshotRow{key: shortSnapshotKey(failed.Key), state: "failed", when: "failed " + formatRelativeTime(now, failed.FailedAt),
			plan: formatSnapshotPlan(plan, failed.Plan.Set), detail: "retry after " + formatRelativeTime(now, failed.RetryAfter),
			reason: reason, hasReason: hasReason})
	}
	if warm, ok := snapshots.Warm.Get(); ok {
		for _, held := range warm.Held {
			rows = append(rows, snapshotRow{
				key: "warm " + shortSnapshotKey(held.Key), state: "held", when: "built " + formatRelativeTime(now, held.BuiltAt),
				plan: "snapshot " + shortSnapshotKey(held.Snapshot),
				detail: fmt.Sprintf("%s at %s, %s as %s, %s, last used %s", held.Remote, shortSnapshotKey(held.Commit),
					held.Target, held.Account, pluralCount(held.Boxes, "box", "boxes"), formatRelativeTime(now, held.LastUsedAt)),
			})
		}
		for _, build := range warm.Building {
			state, when := "queued", "asked "+formatRelativeTime(now, build.RequestedAt)
			if started, ok := build.StartedAt.Get(); ok {
				state, when = "building", "started "+formatRelativeTime(now, started)
			}
			rows = append(rows, snapshotRow{key: "warm " + shortSnapshotKey(build.Key), state: state, when: when, detail: "commit " + shortSnapshotKey(build.Commit)})
		}
		for _, failed := range warm.Failed {
			rows = append(rows, snapshotRow{
				key: "warm " + shortSnapshotKey(failed.Key), state: "failed", when: "failed " + formatRelativeTime(now, failed.FailedAt),
				detail: "commit " + shortSnapshotKey(failed.Commit) + ", retry after " + formatRelativeTime(now, failed.RetryAfter),
				reason: failed.Error, hasReason: true,
			})
		}
	}
	return rows
}

// writePoolSnapshots writes one table row per snapshot, build and failed
// plan, a failure's error cut to fit the row.
func writePoolSnapshots(w io.Writer, snapshots apimodel.PoolSnapshots, now time.Time) error {
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "SNAPSHOT\tSTATE\tWHEN\tPLAN\tDETAIL")
	for _, r := range poolSnapshotRows(snapshots, now) {
		detail := r.detail
		if r.hasReason {
			detail += ": " + truncateTableValue(r.reason, 160)
		}
		cells := []string{r.key, r.state, r.when, r.plan, detail}
		for i, cell := range cells {
			cells[i] = terminalSafe(cell)
		}
		fmt.Fprintln(tw, strings.Join(cells, "\t"))
	}
	return tw.Flush()
}

// formatSnapshotPlan names a plan by its bundles, the features it leaves
// off and the size a machine snapshot was built at, each bundle by its name and the start of its digest. The base and the
// agent are the same for every plan of a pool but across an upgrade, so they
// are left to the JSON output.
func formatSnapshotPlan(plan apimodel.PoolSnapshotPlan, known bool) string {
	if !known {
		return "(not recorded)"
	}
	parts := make([]string, 0, len(plan.Bundles)+1)
	for _, bundle := range plan.Bundles {
		parts = append(parts, bundle.Name+"@"+shortDigest(bundle.Digest))
	}
	if len(parts) == 0 {
		parts = append(parts, "base "+shortDigest(plan.Base))
	}
	if len(plan.Off) > 0 {
		parts = append(parts, "off: "+strings.Join(plan.Off, ","))
	}
	if size, ok := plan.Size.Get(); ok {
		var sized []string
		if cpus := size.Cpus.Or(0); cpus > 0 {
			sized = append(sized, fmt.Sprintf("%d vCPU", cpus))
		}
		if memory := size.MemoryBytes.Or(0); memory > 0 {
			sized = append(sized, formatBytes(memory))
		}
		if len(sized) > 0 {
			parts = append(parts, "size: "+strings.Join(sized, ","))
		}
	}
	return strings.Join(parts, " ")
}

// formatSandboxStartedFrom says what a box's container or machine was made
// from, by the snapshot's short key as its pool's view lists it.
func formatSandboxStartedFrom(sandbox apimodel.Sandbox) string {
	from, ok := sandbox.Runtime.StartedFrom.Get()
	switch {
	case !ok:
		return "-"
	case from.From == "warm":
		return "warm " + shortSnapshotKey(from.Warm.Or("")) + " at " + shortSnapshotKey(from.Commit.Or(""))
	case from.From == "snapshot":
		return "snapshot " + shortSnapshotKey(from.Snapshot.Or(""))
	default:
		return string(from.From)
	}
}

func shortSnapshotKey(key string) string {
	if len(key) > snapshotKeyWidth {
		return key[:snapshotKeyWidth]
	}
	return key
}

// shortDigest is a digest's hex, cut to a key's width.
func shortDigest(digest string) string {
	_, hex, ok := strings.Cut(digest, ":")
	if !ok {
		hex = digest
	}
	return shortSnapshotKey(hex)
}

func pluralCount(n int64, one, many string) string {
	if n == 1 {
		return "1 " + one
	}
	return fmt.Sprintf("%d %s", n, many)
}

// startedFromPlan is the line naming the plan of the snapshot a box started
// from, when its pool lists that snapshot as held: "started from snapshot
// <key>: <plan>". Not ok when the box did not start from one, its pool cannot
// be read, or the pool does not list it (gone since, or not reported).
func (a *App) startedFromPlan(ctx context.Context, client *apiclientgen.Client, projectID string, sandbox apimodel.Sandbox) (string, bool) {
	from, ok := sandbox.Runtime.StartedFrom.Get()
	key := from.Snapshot.Or("")
	if !ok || from.From != "snapshot" || key == "" {
		return "", false
	}
	pool, err := readSandboxPool(ctx, client, projectID, sandbox)
	if err != nil || pool == nil {
		return "", false
	}
	held, ok := heldSnapshot(*pool, key)
	if !ok {
		return "", false
	}
	plan, known := held.Plan.Get()
	return "started from snapshot " + key + ": " + formatSnapshotPlan(plan, known), true
}

// readSandboxPool is the pool a box runs on: nil and no error when the box
// names none, and the error when it could not be read.
func readSandboxPool(ctx context.Context, client *apiclientgen.Client, projectID string, sandbox apimodel.Sandbox) (*apimodel.Pool, error) {
	poolID := sandbox.PoolId.Or("")
	if poolID == "" {
		return nil, nil
	}
	res, err := client.GetPool(ctx, apiclientgen.GetPoolParams{ProjectId: projectID, PoolId: poolID})
	if err != nil {
		return nil, err
	}
	return expectResponse[apimodel.Pool](res)
}

// heldSnapshot is the snapshot a pool lists as held under key: where a box's
// startedFrom leads to the plan it stands for.
func heldSnapshot(pool apimodel.Pool, key string) (apimodel.PoolSnapshot, bool) {
	_, snapshots := poolSnapshotsSummary(pool)
	if snapshots == nil {
		return apimodel.PoolSnapshot{}, false
	}
	for _, held := range snapshots.Held {
		if held.Key == key {
			return held, true
		}
	}
	return apimodel.PoolSnapshot{}, false
}

// heldWarmImage is the warm image pool lists under key, if it lists one.
func heldWarmImage(pool apimodel.Pool, key string) (apimodel.PoolWarmSnapshot, bool) {
	_, snapshots := poolSnapshotsSummary(pool)
	if snapshots == nil {
		return apimodel.PoolWarmSnapshot{}, false
	}
	warm, ok := snapshots.Warm.Get()
	if !ok {
		return apimodel.PoolWarmSnapshot{}, false
	}
	for _, held := range warm.Held {
		if held.Key == key {
			return held, true
		}
	}
	return apimodel.PoolWarmSnapshot{}, false
}
