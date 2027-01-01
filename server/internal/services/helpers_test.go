package services

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	serverapi "github.com/discobox-ai/discobox/api/gen"
	"github.com/discobox-ai/discobox/proxy/egress"
	"github.com/discobox-ai/discobox/server/internal/model"
)

func TestSandboxToAPIIncludesRegisteredHarnessConfig(t *testing.T) {
	sandbox := &model.Sandbox{
		ID:        "sb_1",
		ProjectID: "p1",
		ResourceLifecycle: model.ResourceLifecycle{
			DesiredState: model.DesiredStatePresent,
			State:        model.SandboxStateReady,
		},
		HarnessConfig: &model.HarnessConfig{
			ID:         "ac_1",
			ProjectID:  "p1",
			Slug:       "codex",
			BuiltIn:    true,
			Name:       "Codex",
			RunCommand: []string{"codex"},
		},
	}
	out, err := SandboxToAPI(context.Background(), sandbox, model.SandboxReports{}, nil, SandboxUpgradeBasis{})
	if err != nil {
		t.Fatalf("SandboxToAPI: %v", err)
	}
	harnessConfig, ok := out.HarnessConfig.Get()
	if !ok {
		t.Fatalf("expected embedded harness config")
	}
	if got := harnessConfig.RunCommand; len(got) != 1 || got[0] != "codex" {
		t.Fatalf("runCommand = %#v, want registered [codex]", got)
	}
}

func TestSandboxToAPIIncludesCalculatedDisplayState(t *testing.T) {
	sandbox := &model.Sandbox{
		ID:              "sb_1",
		ProjectID:       "p1",
		CreatedByUserID: "u1",
		ResourceLifecycle: model.ResourceLifecycle{
			DesiredState:       model.DesiredStatePresent,
			State:              model.SandboxStateReady,
			Generation:         2,
			ObservedGeneration: 1,
		},
		RuntimeState: model.SandboxRuntimeStateRunning,
	}
	out, err := SandboxToAPI(context.Background(), sandbox, model.SandboxReports{}, nil, SandboxUpgradeBasis{})
	if err != nil {
		t.Fatalf("SandboxToAPI: %v", err)
	}
	displayState, ok := out.Runtime.DisplayState.Get()
	if !ok {
		t.Fatal("displayState is missing")
	}
	// The observed runtime state is the answer, even mid-generation: the
	// sandbox is running, and a pending spec change does not make that untrue.
	if got := string(displayState); got != "running" {
		t.Fatalf("displayState = %q, want running", got)
	}
	runtimeState, ok := out.Runtime.RuntimeState.Get()
	if !ok {
		t.Fatal("runtimeState is missing")
	}
	if got := string(runtimeState); got != "running" {
		t.Fatalf("runtimeState = %q, want running", got)
	}
}

// A sandbox no agent has reported on serves no runtimeState at all. Empty is a
// member of the model's vocabulary and not of the API enum, so it is omitted
// rather than sent as "" (ADR 0034 §2).
func TestSandboxToAPIOmitsUnobservedRuntimeState(t *testing.T) {
	sandbox := &model.Sandbox{
		ID:              "sb_1",
		ProjectID:       "p1",
		CreatedByUserID: "u1",
		ResourceLifecycle: model.ResourceLifecycle{
			DesiredState:       model.DesiredStatePresent,
			State:              model.SandboxStateReady,
			Generation:         1,
			ObservedGeneration: 1,
		},
	}
	out, err := SandboxToAPI(context.Background(), sandbox, model.SandboxReports{}, nil, SandboxUpgradeBasis{})
	if err != nil {
		t.Fatalf("SandboxToAPI: %v", err)
	}
	if _, ok := out.Runtime.RuntimeState.Get(); ok {
		t.Fatal("runtimeState is present for a sandbox nobody has reported on")
	}
	displayState, _ := out.Runtime.DisplayState.Get()
	if got := string(displayState); got != "starting" {
		t.Fatalf("displayState = %q, want starting", got)
	}
}

// A reported delivery is on the runtime, because a parked sandbox stays
// awaiting_source until the reconciler acts on the report, and a client
// deciding whether a delivery is still owed cannot tell the two apart from the
// state alone (ADR 26-09-24-005).
func TestSandboxToAPIReportsASourceDelivery(t *testing.T) {
	sandbox := &model.Sandbox{
		ID:              "sb_1",
		ProjectID:       "p1",
		CreatedByUserID: "u1",
		ResourceLifecycle: model.ResourceLifecycle{
			DesiredState: model.DesiredStatePresent,
			State:        model.SandboxStateAwaitingSource,
			Generation:   2,
		},
	}
	out, err := SandboxToAPI(context.Background(), sandbox, model.SandboxReports{}, nil, SandboxUpgradeBasis{})
	if err != nil {
		t.Fatalf("SandboxToAPI: %v", err)
	}
	if out.Runtime.SourceDeliveredAt.IsSet() {
		t.Fatal("sourceDeliveredAt is present before any delivery was reported")
	}

	delivered := time.Date(2026, 9, 24, 12, 0, 0, 0, time.UTC)
	sandbox.SourceDeliveredAt = &delivered
	out, err = SandboxToAPI(context.Background(), sandbox, model.SandboxReports{}, nil, SandboxUpgradeBasis{})
	if err != nil {
		t.Fatalf("SandboxToAPI: %v", err)
	}
	if got, ok := out.Runtime.SourceDeliveredAt.Get(); !ok || !got.Equal(delivered) {
		t.Fatalf("sourceDeliveredAt = %v (set %v), want %v", got, ok, delivered)
	}
}

// The primary's source data is mounted under "primary" whatever the primary's
// own slug, and in a sandbox with no primary at all, so no reference is given
// that name -- not even one whose key asks for it.
func TestDefaultGitSourceSlugsReservePrimaryForThePrimary(t *testing.T) {
	for _, tc := range []struct {
		name    string
		primary *model.GitSource
	}{
		{name: "no primary"},
		{name: "a primary with its own slug", primary: &model.GitSource{Slug: new("app")}},
		{name: "an unnamed primary", primary: &model.GitSource{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			refs := model.SourceCodeReferences{"primary": {}, "lib": {Slug: new("primary")}}
			DefaultGitSourceSlugs(tc.primary, refs)
			for key, ref := range refs {
				if ref.Slug == nil || *ref.Slug == "primary" {
					t.Errorf("reference %q slug = %v, want anything but primary", key, ref.Slug)
				}
			}
			if tc.primary != nil && tc.primary.Slug == nil {
				t.Fatal("primary was given no slug")
			}
		})
	}
}

// Who made a discobox reaches the API: the user always, and the sandbox when
// one did (ADR 26-09-24-630 §1). A person's discobox says no sandbox at all.
func TestSandboxToAPIIncludesTheCreatingSandbox(t *testing.T) {
	lead := "sbx-lead"
	for _, tc := range []struct {
		createdBy *string
		want      string
	}{{&lead, lead}, {nil, ""}} {
		out, err := SandboxToAPI(context.Background(), &model.Sandbox{ID: "sb_1", ProjectID: "p1", CreatedByUserID: "user-1", CreatedBySandboxID: tc.createdBy}, model.SandboxReports{}, nil, SandboxUpgradeBasis{})
		if err != nil {
			t.Fatalf("SandboxToAPI: %v", err)
		}
		got, set := out.CreatedBySandboxId.Get()
		if got != tc.want || set != (tc.want != "") {
			t.Fatalf("createdBySandboxId = %q (set %t), want %q", got, set, tc.want)
		}
	}
}

// A Windows sandbox has one account and no ids, so its create may name that
// account and nothing more. A uid or a group set is refused as a bad request
// saying why, never dropped on the way to a sandbox that cannot honor it (ADR
// 0145 §5).
func TestSandboxUserValidateAccountRefusesIDsOnWindows(t *testing.T) {
	name, uid := "ada", 501
	if err := (SandboxUserFields{Name: &name}).ValidateAccount("windows"); err != nil {
		t.Fatalf("the account by name = %v, want nil", err)
	}
	for _, tc := range []struct {
		fields SandboxUserFields
		want   string
	}{
		{SandboxUserFields{Name: &name, UID: &uid}, "a uid (501)"},
		{SandboxUserFields{AdditionalGroups: []string{"staff"}}, "a group set (staff)"},
	} {
		err := tc.fields.ValidateAccount("windows")
		var statusErr interface{ StatusCode() int }
		if !errors.As(err, &statusErr) || statusErr.StatusCode() != http.StatusBadRequest ||
			!strings.Contains(err.Error(), "runs every process as it") || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("ValidateAccount(%+v) = %v, want a 400 naming %q and why", tc.fields, err, tc.want)
		}
	}
}

// A macOS client's own account, 501 in staff, is one a darwin sandbox is
// created with and a Linux one refuses as a bad request (ADR 26-11-12-060).
func TestSandboxUserValidateAccountTakesTheGuestsIDs(t *testing.T) {
	name, uid, gid := "ada", 501, 20
	macAccount := SandboxUserFields{Name: &name, UID: &uid, GID: &gid}
	if err := macAccount.ValidateAccount("darwin"); err != nil {
		t.Fatalf("501/20 on darwin = %v, want nil", err)
	}
	err := macAccount.ValidateAccount("linux")
	var statusErr interface{ StatusCode() int }
	if !errors.As(err, &statusErr) || statusErr.StatusCode() != http.StatusBadRequest || !strings.Contains(err.Error(), "uid 501") {
		t.Fatalf("501/20 on linux = %v, want a 400 naming uid 501", err)
	}
	linuxUID := 1000
	if err := (SandboxUserFields{Name: &name, UID: &linuxUID}).ValidateAccount("linux"); err != nil {
		t.Fatalf("a Linux account = %v, want nil", err)
	}
}

// A user naming its primary group by both gid and name is refused at create as
// a bad request saying so, rather than stored for a sandbox whose boot refuses
// it. macOS is not asked: its account check sets the ids aside before the
// one-account rule, which then refuses the group name alone.
func TestSandboxUserValidateAccountRefusesBothGIDAndGroupName(t *testing.T) {
	name, uid, gid, group := "ada", 1000, 1000, "docker"
	fields := SandboxUserFields{Name: &name, UID: &uid, GID: &gid, GroupName: &group}
	for _, goos := range []string{"linux", "windows"} {
		err := fields.ValidateAccount(goos)
		var statusErr interface{ StatusCode() int }
		if !errors.As(err, &statusErr) || statusErr.StatusCode() != http.StatusBadRequest || !strings.Contains(err.Error(), "mutually exclusive") {
			t.Errorf("%s: ValidateAccount = %v, want a 400 naming gid and groupName as mutually exclusive", goos, err)
		}
	}
}

// The sandbox's own egress level is on its record: `box update` keeps the part
// of a level its flags leave out by reading it back from here.
func TestSandboxToAPIIncludesItsEgressLevel(t *testing.T) {
	sandbox := &model.Sandbox{ID: "sb_1", ProjectID: "p1", Egress: egress.Policy{DenyByDefault: true, Allow: []string{"github.com"}}}
	out, err := SandboxToAPI(context.Background(), sandbox, model.SandboxReports{}, nil, SandboxUpgradeBasis{})
	if err != nil {
		t.Fatalf("SandboxToAPI: %v", err)
	}
	level, ok := out.Egress.Get()
	if !ok || !level.DenyByDefault.Or(false) {
		t.Fatalf("egress = %+v, set %v", level, ok)
	}
	if allow, _ := level.Allow.Get(); len(allow) != 1 || allow[0] != "github.com" {
		t.Fatalf("allow = %v", allow)
	}
}

// The branch a source's remote's HEAD names is kept as the client sent it,
// and read back with the sandbox.
func TestAGitSourceKeepsItsRemotesDefaultBranch(t *testing.T) {
	in := serverapi.GitSource{Kind: serverapi.GitSourceKindGit}
	in.SetUpstreamUrl(serverapi.NewOptString("https://github.com/acme/widget.git"))
	in.SetDefaultBranch(serverapi.NewOptString("trunk"))
	source := GitSourceToModel(in)
	if source.DefaultBranch == nil || *source.DefaultBranch != "trunk" {
		t.Fatalf("model default branch = %v, want trunk", source.DefaultBranch)
	}
	out, err := SandboxToAPI(context.Background(), &model.Sandbox{ID: "sb_1", ProjectID: "p1", SandboxManifest: model.SandboxManifest{Source: &source}}, model.SandboxReports{}, nil, SandboxUpgradeBasis{})
	if err != nil {
		t.Fatal(err)
	}
	if got := out.Config.Source.Value.DefaultBranch.Or(""); got != "trunk" {
		t.Fatalf("sandbox's source default branch = %q, want trunk", got)
	}
}

// What a sandbox's pool made it from is served as the pool reported it, and
// a sandbox the pool has not said of serves none (ADR 26-11-17-316 §5).
func TestSandboxToAPIServesWhatTheBoxStartedFrom(t *testing.T) {
	sandbox := &model.Sandbox{
		ID: "sb_1", ProjectID: "p1",
		ResourceLifecycle: model.ResourceLifecycle{DesiredState: model.DesiredStatePresent, State: model.SandboxStateReady},
		StartedFrom:       model.RawJSON(`{"from":"snapshot","snapshot":"k1"}`),
	}
	out, err := SandboxToAPI(context.Background(), sandbox, model.SandboxReports{}, nil, SandboxUpgradeBasis{})
	if err != nil {
		t.Fatalf("SandboxToAPI: %v", err)
	}
	from, ok := out.Runtime.StartedFrom.Get()
	if !ok || from.From != "snapshot" || from.Snapshot.Or("") != "k1" {
		t.Fatalf("startedFrom = %+v, want the snapshot k1", out.Runtime.StartedFrom)
	}
	sandbox.StartedFrom = nil
	if out, err = SandboxToAPI(context.Background(), sandbox, model.SandboxReports{}, nil, SandboxUpgradeBasis{}); err != nil || out.Runtime.StartedFrom.Set {
		t.Fatalf("a sandbox never reported on serves startedFrom %+v (%v)", out.Runtime.StartedFrom, err)
	}
}

// A sandbox being deleted whose removal keeps failing serves why beside its
// `deleting` state, with no errorMessage: the purge is retried, not settled
// (ADR 26-12-05-146 §2).
func TestSandboxToAPIServesTheLastDeleteError(t *testing.T) {
	message := "pool-agent request failed: read-only file system"
	at := time.Date(2026, 12, 5, 10, 0, 0, 0, time.UTC)
	sandbox := &model.Sandbox{
		ID:              "sb_1",
		ProjectID:       "p1",
		CreatedByUserID: "u1",
		ResourceLifecycle: model.ResourceLifecycle{
			DesiredState:       model.DesiredStateDeleted,
			State:              model.SandboxStateArchived,
			Generation:         3,
			ObservedGeneration: 2,
		},
		DeleteError:   &message,
		DeleteErrorAt: &at,
	}
	out, err := SandboxToAPI(context.Background(), sandbox, model.SandboxReports{}, nil, SandboxUpgradeBasis{})
	if err != nil {
		t.Fatalf("SandboxToAPI: %v", err)
	}
	if got := string(out.Runtime.DisplayState.Or("")); got != "deleting" {
		t.Fatalf("displayState = %q, want deleting", got)
	}
	if _, ok := out.Runtime.ErrorMessage.Get(); ok {
		t.Fatal("errorMessage set on a purge that is still retried")
	}
	if got := out.Runtime.DeleteError.Or(""); got != message {
		t.Fatalf("deleteError = %q, want %q", got, message)
	}
	if got, ok := out.Runtime.DeleteErrorAt.Get(); !ok || !got.Equal(at) {
		t.Fatalf("deleteErrorAt = %v, want %v", got, at)
	}
}

// The wake a sandbox reports is the server's own: its recorded time, and the
// distance to it by the server's clock, whatever zone that clock is in.
func TestSandboxToAPIReportsTheWakeTheServerHolds(t *testing.T) {
	zone := time.FixedZone("UTC+7", 7*60*60)
	now := time.Date(2026, 12, 23, 9, 0, 0, 0, zone)
	wake := now.Add(2 * time.Minute)
	sandbox := &model.Sandbox{
		ID:        "sb_1",
		ProjectID: "p1",
		WakeAt:    &wake,
		ResourceLifecycle: model.ResourceLifecycle{
			DesiredState: model.DesiredStatePresent,
		},
	}
	got, ok := sandboxWakeToAPI(sandbox, now).Get()
	if !ok {
		t.Fatal("no wake reported for a sandbox that holds one")
	}
	if got.InSeconds != 120 || !got.At.Equal(wake) {
		t.Fatalf("wake = %+v, want in 120s at %s", got, wake)
	}

	// A wake the sandbox named wrongly, a zone off, reads as the distance it is.
	skewed := now.Add(7*time.Hour + 2*time.Minute)
	sandbox.WakeAt = &skewed
	if got, _ := sandboxWakeToAPI(sandbox, now).Get(); got.InSeconds != 7*3600+120 {
		t.Fatalf("a wake 7h2m away reads in %ds", got.InSeconds)
	}

	// A wake still ahead is never read as due, however near.
	near := now.Add(300 * time.Millisecond)
	sandbox.WakeAt = &near
	if got, _ := sandboxWakeToAPI(sandbox, now).Get(); got.InSeconds != 1 {
		t.Fatalf("a wake 300ms away reads in %ds, want 1", got.InSeconds)
	}

	// A wake centuries off, the date of a file a box can set, never reads
	// negative: the listing every client reads would refuse it.
	far := time.Date(2400, 1, 1, 0, 0, 0, 0, time.UTC)
	sandbox.WakeAt = &far
	if got, _ := sandboxWakeToAPI(sandbox, now).Get(); got.InSeconds <= 0 || !got.At.Equal(far) {
		t.Fatalf("a wake in the year 2400 reads %+v", got)
	}

	// A time the API's four-digit year cannot hold, which a box can send as an
	// offset time, reports no wake rather than one every client refuses.
	for _, text := range []string{"9999-12-31T23:59:59-05:00", "0000-01-01T00:00:00+05:00"} {
		beyond, err := time.Parse(time.RFC3339, text)
		if err != nil {
			t.Fatal(err)
		}
		sandbox.WakeAt = &beyond
		if got, ok := sandboxWakeToAPI(sandbox, now).Get(); ok {
			t.Fatalf("a wake at %s reports %+v", text, got)
		}
	}

	// Due is 0, never negative; no wake, or a sandbox no longer present, none.
	past := now.Add(-time.Hour)
	sandbox.WakeAt = &past
	if got, _ := sandboxWakeToAPI(sandbox, now).Get(); got.InSeconds != 0 {
		t.Fatalf("a due wake reads in %ds, want 0", got.InSeconds)
	}
	sandbox.DesiredState = model.DesiredStateArchived
	if _, ok := sandboxWakeToAPI(sandbox, now).Get(); ok {
		t.Fatal("an archived sandbox reports a wake")
	}
	sandbox.DesiredState, sandbox.WakeAt = model.DesiredStatePresent, nil
	if _, ok := sandboxWakeToAPI(sandbox, now).Get(); ok {
		t.Fatal("a sandbox with no wake reports one")
	}

	// And through the converter the API serves.
	soon := time.Now().Add(2 * time.Minute)
	sandbox.WakeAt = &soon
	out, err := SandboxToAPI(context.Background(), sandbox, model.SandboxReports{}, nil, SandboxUpgradeBasis{})
	if err != nil {
		t.Fatalf("SandboxToAPI: %v", err)
	}
	if served, ok := out.Runtime.Wake.Get(); !ok || served.InSeconds < 115 || served.InSeconds > 120 {
		t.Fatalf("served wake = %+v, %v; want about 2m", served, ok)
	}
}
