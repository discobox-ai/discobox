package poolruntime

import (
	"encoding/json"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/discobox-ai/discobox/harness"
	"github.com/discobox-ai/discobox/pkg/modelusage"
	"github.com/discobox-ai/discobox/pkg/sandboxconfig"
	"github.com/discobox-ai/discobox/pkg/secretroute"
	poolclient "github.com/discobox-ai/discobox/pool-agent/api/gen"
	"github.com/discobox-ai/discobox/proxy/egress"
	"github.com/discobox-ai/discobox/server/internal/model"
	"github.com/discobox-ai/discobox/server/internal/sandbox"
)

// A volume's scope decides whether a cache path is one directory for the pool or
// one per uid (ADR 0094, pool cache), and it is declared at one end of a five-hop journey
// and read at the other. This is the hop where the value leaves the control
// plane; a converter that rebuilds the struct field by field drops it in silence
// and every sandbox quietly partitions /nix.
func TestPoolHarnessVolumesForwardTheScope(t *testing.T) {
	volumes := poolHarnessVolumes([]harness.Volume{
		{Path: "/nix", Volume: harness.VolumeCache, Scope: harness.VolumeScopeShared, UID: "0", GID: "0", Mode: "0755"},
		{Path: "%HOME%/.cache", Volume: harness.VolumeCache, UID: "%UID%"},
	})
	if len(volumes) != 2 {
		t.Fatalf("volumes = %d, want 2", len(volumes))
	}
	if got := string(volumes[0].Scope.Or("")); got != string(harness.VolumeScopeShared) {
		t.Fatalf("/nix scope = %q, want %q", got, harness.VolumeScopeShared)
	}
	// Absent stays absent: an image built before the field must not arrive
	// looking like one that chose the default.
	if volumes[1].Scope.Set {
		t.Fatalf("undeclared scope = %q, want it unset", volumes[1].Scope.Value)
	}
}

// excludeFromExport is declared in the image label and read by the sandbox
// agent's export mode, and this is the hop that leaves the control plane. A
// converter that drops it exports every nested Docker store again, silently
// (ADR 0129 §2).
func TestPoolHarnessVolumesForwardExcludeFromExport(t *testing.T) {
	volumes := poolHarnessVolumes([]harness.Volume{
		{Path: "/var/lib/docker", Volume: harness.VolumeData, ExcludeFromExport: true},
		{Path: "%HOME%", Volume: harness.VolumeData},
	})
	if !volumes[0].ExcludeFromExport.Or(false) {
		t.Fatal("/var/lib/docker lost excludeFromExport on the way to the pool")
	}
	if volumes[1].ExcludeFromExport.Set {
		t.Fatalf("home carries excludeFromExport = %v, want it unset", volumes[1].ExcludeFromExport.Value)
	}
}

func TestPoolCreateRequestForwardsSourceDataKeys(t *testing.T) {
	primaryKey := strings.Repeat("a", 64)
	refKey := strings.Repeat("b", 64)
	primary := model.GitSource{Kind: "git"}
	request := poolCreateRequestFromOptions("sandbox-1", sandbox.CreateOptions{
		Source:                      &primary,
		SourceDataKey:               primaryKey,
		SourceCodeReferences:        model.SourceCodeReferences{"library": {Kind: "git"}},
		SourceCodeReferenceDataKeys: map[string]string{"library": refKey},
	}, false, false, sentinelShape{}, false, false, false, false, false)

	gotPrimary, ok := request.Config.Source.Get()
	if !ok || gotPrimary.DataKey.Or("") != primaryKey {
		t.Fatalf("primary data key = %q, want %q", gotPrimary.DataKey.Or(""), primaryKey)
	}
	refs, ok := request.Config.SourceCodeReferences.Get()
	if !ok || refs["library"].DataKey.Or("") != refKey {
		t.Fatalf("reference data key = %q, want %q", refs["library"].DataKey.Or(""), refKey)
	}
}

// The slug is the name every other component addresses a source by, so the
// pool has to be sent the one the control plane assigned rather than deriving
// its own from the reference key.
func TestPoolCreateRequestForwardsSourceSlugs(t *testing.T) {
	primarySlug, refSlug := "primary", "hooks"
	primary := model.GitSource{Kind: "git", Slug: &primarySlug}
	request := poolCreateRequestFromOptions("sandbox-1", sandbox.CreateOptions{
		Source:               &primary,
		SourceCodeReferences: model.SourceCodeReferences{"/home/user/src/hooks": {Kind: "git", Slug: &refSlug}},
	}, false, false, sentinelShape{}, false, false, false, false, false)

	gotPrimary, ok := request.Config.Source.Get()
	if !ok || gotPrimary.Slug.Or("") != primarySlug {
		t.Fatalf("primary slug = %q, want %q", gotPrimary.Slug.Or(""), primarySlug)
	}
	refs, ok := request.Config.SourceCodeReferences.Get()
	if !ok || refs["/home/user/src/hooks"].Slug.Or("") != refSlug {
		t.Fatalf("reference slug = %q, want %q", refs["/home/user/src/hooks"].Slug.Or(""), refSlug)
	}
}

// The upstream URL is a network remote the sandbox fetches from itself, so it
// reaches the pool in both delivery modes — including push, which withholds the
// client's own location from the pool.
func TestPoolGitSourceForwardsTheUpstreamURLInEitherDelivery(t *testing.T) {
	local := "/home/dev/project"
	upstream := "git@github.com:example/project.git"
	for _, delivery := range []string{model.GitSourceDeliveryClone, model.GitSourceDeliveryPush} {
		out, err := poolGitSource(model.GitSource{
			Kind:           "git",
			Delivery:       delivery,
			LocalDirectory: &local,
			UpstreamURL:    &upstream,
		}, "", true, false)
		if err != nil {
			t.Fatalf("%s: poolGitSource: %v", delivery, err)
		}
		if got := out.UpstreamUrl.Or(""); got != upstream {
			t.Fatalf("%s: upstream URL = %q, want %q", delivery, got, upstream)
		}
	}
}

// The branch the remote's HEAD names travels with the remote it is of, so the
// sandbox's origin/HEAD can name it; a source with none forwards none.
func TestPoolGitSourceForwardsTheDefaultBranch(t *testing.T) {
	upstream, branch, empty := "https://github.com/example/project.git", "main", ""
	for _, tc := range []struct {
		in   *string
		want string
	}{{&branch, "main"}, {&empty, ""}, {nil, ""}} {
		out, err := poolGitSource(model.GitSource{Kind: "git", Delivery: model.GitSourceDeliveryCache, UpstreamURL: &upstream, DefaultBranch: tc.in}, "", true, false)
		if err != nil {
			t.Fatalf("poolGitSource: %v", err)
		}
		if got, set := out.DefaultBranch.Get(); got != tc.want || set != (tc.want != "") {
			t.Fatalf("default branch = %q (set %v), want %q", got, set, tc.want)
		}
	}
}

// An agent that has not declared it takes a source's default branch is sent
// none, primary or reference: its decoder refuses a field it does not know,
// and would fail the create whole.
func TestPoolCreateRequestSendsTheDefaultBranchOnlyToAnAgentThatTakesIt(t *testing.T) {
	upstream, branch := "https://github.com/example/project.git", "main"
	source := model.GitSource{Kind: "git", Delivery: model.GitSourceDeliveryCache, UpstreamURL: &upstream, DefaultBranch: &branch}
	opts := sandbox.CreateOptions{Source: &source, SourceCodeReferences: model.SourceCodeReferences{"lib": source}}
	for _, takes := range []bool{false, true} {
		request := poolCreateRequestFromOptions("sandbox-1", opts, true, true, sentinelShape{bodyPlaces: true}, takes, false, false, false, false)
		want := ""
		if takes {
			want = "main"
		}
		if got := request.Config.Source.Value.DefaultBranch.Or(""); got != want {
			t.Fatalf("takes %v: primary's default branch = %q, want %q", takes, got, want)
		}
		if got := request.Config.SourceCodeReferences.Value["lib"].DefaultBranch.Or(""); got != want {
			t.Fatalf("takes %v: reference's default branch = %q, want %q", takes, got, want)
		}
	}
}

// The sandbox's skills reach the pool whole, the executable bit only where it
// is set (ADR 26-10-09-395 §2).
func TestPoolCreateRequestCarriesSkills(t *testing.T) {
	request := poolCreateRequestFromOptions("sandbox-1", sandbox.CreateOptions{
		Skills: sandboxconfig.Skills{"foo": {Skill: "# foo", Files: []sandboxconfig.SkillFile{
			{Path: "run.sh", Content: []byte("x"), Executable: true},
			{Path: "a.md", Content: []byte("y")},
		}}},
	}, false, false, sentinelShape{}, false, false, false, false, false)
	foo, ok := request.Config.Skills.Or(nil)["foo"]
	if !ok || foo.Skill != "# foo" || len(foo.Files) != 2 {
		t.Fatalf("skills = %#v, want foo with its two files", request.Config.Skills)
	}
	if !foo.Files[0].Executable.Or(false) || foo.Files[1].Executable.Set || string(foo.Files[1].Content) != "y" {
		t.Fatalf("files = %#v", foo.Files)
	}
	if request := poolCreateRequestFromOptions("sandbox-1", sandbox.CreateOptions{}, false, false, sentinelShape{}, false, false, false, false, false); request.Config.Skills.Set {
		t.Fatal("skills set for a sandbox created without any")
	}
}

// The effective egress policy is sent on every create, unrestricted included,
// so a container built again never keeps a policy recorded for an earlier one.
func TestPoolCreateRequestForwardsTheEgressPolicy(t *testing.T) {
	restricted := poolCreateRequestFromOptions("sandbox-1", sandbox.CreateOptions{
		Egress: egress.Policy{DenyByDefault: true, Allow: []string{"github.com"}},
	}, false, false, sentinelShape{}, false, false, false, false, false)
	got, ok := restricted.Egress.Get()
	if !ok || !got.DenyByDefault.Or(false) {
		t.Fatalf("restricted policy = %+v, set %v", got, ok)
	}
	if allow, _ := got.Allow.Get(); len(allow) != 1 || allow[0] != "github.com" {
		t.Fatalf("allow = %v", allow)
	}

	open := poolCreateRequestFromOptions("sandbox-1", sandbox.CreateOptions{}, false, false, sentinelShape{}, false, false, false, false, false)
	got, ok = open.Egress.Get()
	if !ok || got.DenyByDefault.Or(true) {
		t.Fatalf("unrestricted policy = %+v, set %v; want it sent, unrestricted", got, ok)
	}
}

// The repository's features reach the pool, and none are sent for a sandbox
// created without them (ADR 26-10-16-423 §4).
func TestPoolCreateRequestCarriesFeatures(t *testing.T) {
	request := poolCreateRequestFromOptions("sandbox-1", sandbox.CreateOptions{
		Features: map[string]sandboxconfig.Feature{"brew": {Enabled: false}},
	}, false, false, sentinelShape{}, false, false, false, false, false)
	if got := request.Config.Features.Or(nil); len(got) != 1 || got["brew"].Enabled {
		t.Fatalf("features = %#v", request.Config.Features)
	}
	if request := poolCreateRequestFromOptions("sandbox-1", sandbox.CreateOptions{}, false, false, sentinelShape{}, false, false, false, false, false); request.Config.Features.Set {
		t.Fatal("features set for a sandbox created without any")
	}
}

// The pool is sent what a sandbox is delivered, the agent and the bundles in
// order, with nothing saying which bundle is which (ADR 26-10-24-953 §§1–2);
// none is no field at all.
func TestPoolCreateRequestForwardsBundlePins(t *testing.T) {
	agent := "sha256:" + strings.Repeat("3", 64)
	platform := "sha256:" + strings.Repeat("1", 64)
	harness := "sha256:" + strings.Repeat("2", 64)
	request := poolCreateRequestFromOptions("sandbox-1", sandbox.CreateOptions{Delivery: sandbox.Delivery{
		Agent:   sandbox.BundlePin{Name: "discobox-agent", Digest: agent},
		Bundles: []sandbox.BundlePin{{Name: "discobox-platform", Digest: platform}, {Name: "discobox-harness-codex", Digest: harness}},
	}}, false, false, sentinelShape{}, false, false, false, false, false)
	pins, ok := request.Bundles.Get()
	if !ok || len(pins) != 2 || pins[0].Name != "discobox-platform" || pins[0].Digest != platform || pins[1].Name != "discobox-harness-codex" || pins[1].Digest != harness {
		t.Fatalf("bundles = %+v", pins)
	}
	if got, ok := request.Agent.Get(); !ok || got.Name != "discobox-agent" || got.Digest != agent {
		t.Fatalf("agent = %+v", request.Agent)
	}
	if request := poolCreateRequestFromOptions("sandbox-1", sandbox.CreateOptions{}, false, false, sentinelShape{}, false, false, false, false, false); request.Bundles.IsSet() || request.Agent.IsSet() {
		t.Fatalf("bundles = %+v, agent %+v for a sandbox pinned to none", request.Bundles, request.Agent)
	}
}

// A raw binding rides beside the sentinels by its handle, and only when there
// is one: a create with none sends a pool that predates raw bindings nothing
// it would refuse (ADR 26-10-27-840).
func TestPoolCreateRequestCarriesRawSecretsOnlyWhenThereAreAny(t *testing.T) {
	none := poolCreateRequestFromOptions("sandbox-1", sandbox.CreateOptions{Sentinels: []string{"s-1"}}, false, false, sentinelShape{}, false, false, false, false, false)
	if none.RawSecrets.IsSet() {
		t.Fatalf("raw secrets sent with none: %#v", none.RawSecrets)
	}
	request := poolCreateRequestFromOptions("sandbox-1", sandbox.CreateOptions{
		RawSecrets: map[string]sandbox.RawSecret{"raw-1": {EnvName: "AWS_SECRET_ACCESS_KEY", Delivery: sandboxconfig.RawDeliveryFile}},
	}, false, false, sentinelShape{}, false, false, false, false, false)
	raw, ok := request.RawSecrets.Get()
	if !ok || raw["raw-1"].EnvName != "AWS_SECRET_ACCESS_KEY" || string(raw["raw-1"].Delivery) != sandboxconfig.RawDeliveryFile {
		t.Fatalf("raw secrets = %#v, want the handle's delivery", raw)
	}
	if request.Sentinels.IsSet() {
		t.Fatalf("sentinels = %#v, want none: a raw handle is not a sentinel", request.Sentinels)
	}
}

// An agent from before grants is sent each sentinel's first grant as route
// lists, and never an addition (ADR 26-11-03-329, "Open for implementation"):
// one beside the plain binding is left out, and a variable held by additions
// alone is sent nowhere, since that agent would hold the addition with no
// expiry. An agent that declared grants is sent them all.
func TestAPoolFromBeforeGrantsIsNeverSentAnAddition(t *testing.T) {
	hour := time.Now().Add(time.Hour)
	plain := secretroute.Grant{Lists: [][]secretroute.Route{{{Hosts: []string{"api.github.com"}}}}}
	added := secretroute.Grant{Lists: [][]secretroute.Route{{{Hosts: []string{"uploads.github.com"}}}}, ExpiresAt: &hour, Adds: true}
	opts := sandbox.CreateOptions{
		Sentinels:      []string{"BASE", "ALONE"},
		SentinelGrants: map[string][]secretroute.Grant{"BASE": {plain, added}, "ALONE": {added}},
	}
	old := poolCreateRequestFromOptions("sandbox-1", opts, false, false, sentinelShape{}, false, false, false, false, false)
	if old.SentinelGrants.IsSet() {
		t.Fatal("an agent from before grants was sent sentinelGrants")
	}
	routes, _ := old.SentinelRoutes.Get()
	if got := routes["BASE"]; len(got) != 1 || len(got[0]) != 1 || !reflect.DeepEqual(got[0][0].Hosts, []string{"api.github.com"}) {
		t.Fatalf("BASE = %+v, want the plain binding's lists alone", got)
	}
	if got := routes["ALONE"]; len(got) != 1 || len(got[0]) != 0 {
		t.Fatalf("ALONE = %+v, want one empty list, sent nowhere", got)
	}
	current := poolCreateRequestFromOptions("sandbox-1", opts, true, false, sentinelShape{}, false, false, false, false, false)
	grants, _ := current.SentinelGrants.Get()
	if current.SentinelRoutes.IsSet() || len(grants["BASE"]) != 2 || !grants["BASE"][1].ExpiresAt.IsSet() {
		t.Fatalf("grants = %+v, want both, the addition with its expiry", grants)
	}
}

// Each sentinel's value generation is sent only to an agent that declared it
// takes them (#1022): any other refuses a field it does not know, whole.
func TestPoolCreateRequestCarriesGenerationsOnlyToAnAgentThatTakesThem(t *testing.T) {
	opts := sandbox.CreateOptions{
		Sentinels:           []string{"SENT"},
		SentinelGenerations: map[string]string{"SENT": "g1"},
	}
	if old := poolCreateRequestFromOptions("sandbox-1", opts, true, false, sentinelShape{}, false, false, false, false, false); old.SentinelGenerations.IsSet() {
		t.Fatal("an agent from before generations was sent sentinelGenerations")
	}
	current := poolCreateRequestFromOptions("sandbox-1", opts, true, true, sentinelShape{}, false, false, false, false, false)
	generations, ok := current.SentinelGenerations.Get()
	if !ok || generations["SENT"] != "g1" {
		t.Fatalf("generations = %v, want SENT's", generations)
	}
}

// A bound variable's recorded scopes and plan are sent only to an agent that
// declared it takes them (ADR 26-12-03-730): any other refuses a field it
// does not know, whole.
func TestPoolCreateRequestCarriesSecretMetadataOnlyToAnAgentThatTakesIt(t *testing.T) {
	opts := sandbox.CreateOptions{
		SecretEnv:      map[string]string{"CLAUDE_CODE_OAUTH_TOKEN": "SENT"},
		SecretMetadata: map[string]sandboxconfig.SecretMetadata{"CLAUDE_CODE_OAUTH_TOKEN": {Scopes: []string{"user:inference", "user:profile"}, SubscriptionType: "max"}},
	}
	if old := poolCreateRequestFromOptions("sandbox-1", opts, true, true, sentinelShape{}, false, false, false, false, false); old.SecretMetadata.IsSet() {
		t.Fatal("an agent from before secret metadata was sent secretMetadata")
	}
	current := poolCreateRequestFromOptions("sandbox-1", opts, true, true, sentinelShape{}, false, true, false, false, false)
	metadata, ok := current.SecretMetadata.Get()
	got := metadata["CLAUDE_CODE_OAUTH_TOKEN"]
	if !ok || len(got.Scopes) != 2 || got.Scopes[1] != "user:profile" || got.SubscriptionType.Or("") != "max" {
		t.Fatalf("secretMetadata = %v", metadata)
	}
	if none := poolCreateRequestFromOptions("sandbox-1", sandbox.CreateOptions{}, true, true, sentinelShape{}, false, true, false, false, false); none.SecretMetadata.IsSet() {
		t.Fatal("a create with no metadata sent secretMetadata")
	}
}

// A box's usage routes are sent only to an agent that declared it takes them
// (ADR 26-12-01-953 §3): any other refuses a field it does not know, whole.
func TestPoolCreateRequestCarriesUsageRoutesOnlyToAnAgentThatTakesThem(t *testing.T) {
	opts := sandbox.CreateOptions{UsageRoutes: []modelusage.Route{{Hosts: []string{"api.anthropic.com"}, Paths: []string{"/v1/messages"}, Format: modelusage.FormatAnthropicMessages}}}
	if old := poolCreateRequestFromOptions("sandbox-1", opts, true, true, sentinelShape{}, false, false, false, false, false); old.UsageRoutes.IsSet() {
		t.Fatal("an agent from before usage routes was sent usageRoutes")
	}
	current := poolCreateRequestFromOptions("sandbox-1", opts, true, true, sentinelShape{}, false, false, false, true, false)
	routes, ok := current.UsageRoutes.Get()
	if !ok || len(routes) != 1 || routes[0].Hosts[0] != "api.anthropic.com" || routes[0].Paths.Or(nil)[0] != "/v1/messages" || routes[0].Format != modelusage.FormatAnthropicMessages {
		t.Fatalf("usageRoutes = %v", routes)
	}
	if none := poolCreateRequestFromOptions("sandbox-1", sandbox.CreateOptions{}, true, true, sentinelShape{}, false, false, false, true, false); none.UsageRoutes.IsSet() {
		t.Fatal("a create with no usage routes sent usageRoutes")
	}
}

// An update sends the secret metadata with the secret environment, empty
// rather than left out, and only to an agent that declared it takes it (ADR
// 26-12-03-730): any other refuses the whole update, and with it every
// sentinel push to its sandboxes.
func TestPoolUpdateRequestCarriesSecretMetadataOnlyToAnAgentThatTakesIt(t *testing.T) {
	opts := sandbox.UpdateOptions{
		Sentinels:      []string{"SENT"},
		SecretEnv:      map[string]string{"CLAUDE_CODE_OAUTH_TOKEN": "SENT"},
		SecretMetadata: map[string]sandboxconfig.SecretMetadata{"CLAUDE_CODE_OAUTH_TOKEN": {Scopes: []string{"user:inference"}}},
	}
	if old := (&poolAgentClient{}).updateRequest(opts); old.SecretMetadata.IsSet() {
		t.Fatal("an agent from before secret metadata was sent secretMetadata")
	}
	takes := &poolAgentClient{takesSecretMetadata: true}
	metadata, ok := takes.updateRequest(opts).SecretMetadata.Get()
	if !ok || len(metadata["CLAUDE_CODE_OAUTH_TOKEN"].Scopes) != 1 {
		t.Fatalf("secretMetadata = %v, %v", metadata, ok)
	}
	opts.SecretMetadata = nil
	if metadata, ok := takes.updateRequest(opts).SecretMetadata.Get(); !ok || len(metadata) != 0 {
		t.Fatalf("none was left out rather than sent empty: %v, %v", metadata, ok)
	}
	if takes.updateRequest(sandbox.UpdateOptions{Sentinels: []string{"SENT"}}).SecretMetadata.IsSet() {
		t.Fatal("metadata was sent without a secret environment")
	}
}

// A route with a body block is sent only to an agent that declared it takes
// one (#1012): any other refuses a field it does not know, whole, and swaps
// nothing in a body, so it is sent the rest of the list without it.
func TestPoolCreateRequestCarriesBodyPlacesOnlyToAnAgentThatTakesThem(t *testing.T) {
	headers := secretroute.Route{Hosts: []string{"app.boxd.sh"}}
	body := secretroute.Route{Hosts: []string{"app.boxd.sh"}, Methods: []string{"POST"}, Paths: []string{"/api/v1/auth/token"}, Body: &secretroute.Body{Places: []string{"/api_key"}}}
	opts := sandbox.CreateOptions{
		Sentinels:      []string{"SENT", "ONLY"},
		SentinelGrants: map[string][]secretroute.Grant{"SENT": {{Lists: [][]secretroute.Route{{headers, body}}}}, "ONLY": {{Lists: [][]secretroute.Route{{body}}}}},
	}
	for _, holdsGrants := range []bool{false, true} {
		old := poolCreateRequestFromOptions("sandbox-1", opts, holdsGrants, true, sentinelShape{}, false, false, false, false, false)
		lists := map[string][][]poolclient.SentinelRoute{}
		if holdsGrants {
			grants, _ := old.SentinelGrants.Get()
			for sentinel, held := range grants {
				lists[sentinel] = held[0].Lists
			}
		} else {
			lists, _ = old.SentinelRoutes.Get()
		}
		if got := lists["SENT"]; len(got) != 1 || len(got[0]) != 1 || got[0][0].Body.IsSet() {
			t.Fatalf("grants %v: SENT = %+v, want its header route alone", holdsGrants, got)
		}
		if got := lists["ONLY"]; len(got) != 1 || len(got[0]) != 0 {
			t.Fatalf("grants %v: ONLY = %+v, want one empty list, sent nowhere", holdsGrants, got)
		}
	}
	current := poolCreateRequestFromOptions("sandbox-1", opts, true, true, sentinelShape{bodyPlaces: true, strictMethods: true}, false, false, false, false, false)
	grants, _ := current.SentinelGrants.Get()
	sent := grants["SENT"][0].Lists[0]
	if len(sent) != 2 || !sent[1].Body.IsSet() || sent[1].Body.Value.Places[0] != "/api_key" {
		t.Fatalf("SENT = %+v, want both routes, the body place carried", sent)
	}
}

// A route's WebSocket block goes only to an agent that declared it takes
// one: any other refuses a field it does not know, whole, and swaps nothing
// in a message, so it is sent the rest of the list without it, open or
// blocked.
func TestPoolCreateRequestCarriesWebSocketPlacesOnlyToAnAgentThatTakesThem(t *testing.T) {
	headers := secretroute.Route{Hosts: []string{"gateway.discord.gg"}}
	ws := secretroute.Route{Hosts: []string{"gateway.discord.gg"}, WebSocket: &secretroute.WebSocket{Places: []secretroute.MessagePlace{
		{At: "/d/token", When: map[string]json.RawMessage{"op": json.RawMessage("2")}},
	}}}
	opts := sandbox.CreateOptions{
		Sentinels:      []string{"SENT"},
		SentinelGrants: map[string][]secretroute.Grant{"SENT": {{Lists: [][]secretroute.Route{{headers, ws}}}}},
	}
	old := poolCreateRequestFromOptions("sandbox-1", opts, true, true, sentinelShape{bodyPlaces: true}, false, false, false, false, false)
	grants, _ := old.SentinelGrants.Get()
	if got := grants["SENT"][0].Lists[0]; len(got) != 1 || got[0].Websocket.IsSet() {
		t.Fatalf("SENT = %+v, want its header route alone", got)
	}
	current := poolCreateRequestFromOptions("sandbox-1", opts, true, true, sentinelShape{bodyPlaces: true, webSocket: true}, false, false, false, false, false)
	grants, _ = current.SentinelGrants.Get()
	sent := grants["SENT"][0].Lists[0]
	if len(sent) != 2 || !sent[1].Websocket.IsSet() {
		t.Fatalf("SENT = %+v, want every route, the message place carried", sent)
	}
	place := sent[1].Websocket.Value.Places[0]
	if when, _ := place.When.Get(); place.At != "/d/token" || string(when["op"]) != "2" {
		t.Fatalf("place = %+v", place)
	}
}

// A body block's form places go only to an agent that declared it takes
// them: any other would hold a route naming one as a route it cannot read,
// dropping it, or refusing its whole list when it is blocked. It is sent each
// body route without its form places, and none that names nothing else.
func TestPoolCreateRequestCarriesFormPlacesOnlyToAnAgentThatTakesThem(t *testing.T) {
	headers := secretroute.Route{Hosts: []string{"api.x.test"}}
	mixed := secretroute.Route{Hosts: []string{"api.x.test"}, Body: &secretroute.Body{Places: []string{"/api_key", "form:client_secret"}}}
	form := secretroute.Route{Hosts: []string{"api.x.test"}, Body: &secretroute.Body{Places: []string{"form:client_secret"}}}
	opts := sandbox.CreateOptions{
		Sentinels:      []string{"SENT"},
		SentinelGrants: map[string][]secretroute.Grant{"SENT": {{Lists: [][]secretroute.Route{{headers, mixed, form}}}}},
	}
	old := poolCreateRequestFromOptions("sandbox-1", opts, true, true, sentinelShape{bodyPlaces: true, webSocket: true}, false, false, false, false, false)
	grants, _ := old.SentinelGrants.Get()
	if got := grants["SENT"][0].Lists[0]; len(got) != 2 || got[0].Body.IsSet() || !slices.Equal(got[1].Body.Value.Places, []string{"/api_key"}) {
		t.Fatalf("SENT = %+v, want its header route and its body route's JSON place alone", got)
	}
	if !slices.Equal(mixed.Body.Places, []string{"/api_key", "form:client_secret"}) {
		t.Fatalf("the route sent was changed in place: %v", mixed.Body.Places)
	}
	current := poolCreateRequestFromOptions("sandbox-1", opts, true, true, sentinelShape{bodyPlaces: true, formPlaces: true, webSocket: true}, false, false, false, false, false)
	grants, _ = current.SentinelGrants.Get()
	sent := grants["SENT"][0].Lists[0]
	if len(sent) != 3 || !slices.Equal(sent[1].Body.Value.Places, mixed.Body.Places) || !sent[2].Body.IsSet() {
		t.Fatalf("SENT = %+v, want every route, the form places carried", sent)
	}
}

// The tags a sandbox was created with go to its pool beside its
// description, as the seed for its meta file.
func TestPoolCreateRequestForwardsTheMetaSeed(t *testing.T) {
	description, metaName := "deliver 700", "Fix login flake"
	request := poolCreateRequestFromOptions("sandbox-1", sandbox.CreateOptions{
		MetaName:    &metaName,
		Description: &description,
		Tags:        map[string]string{"repo": "a/b", "wip": ""},
	}, false, false, sentinelShape{}, false, false, false, false, false)
	if request.Config.MetaName.Or("") != metaName {
		t.Fatalf("meta name = %q, want %q", request.Config.MetaName.Or(""), metaName)
	}
	tags, ok := request.Config.Tags.Get()
	if !ok || len(tags) != 2 || tags["repo"] != "a/b" {
		t.Fatalf("tags = %v, want both", tags)
	}
	if request.Config.Description.Or("") != description {
		t.Fatalf("description = %q, want %q", request.Config.Description.Or(""), description)
	}
	if untagged := poolCreateRequestFromOptions("sandbox-1", sandbox.CreateOptions{}, false, false, sentinelShape{}, false, false, false, false, false); untagged.Config.Tags.Set || untagged.Config.MetaName.Set {
		t.Fatalf("an untagged, unnamed sandbox sent tags %v and name %q", untagged.Config.Tags.Value, untagged.Config.MetaName.Value)
	}
}

// A sandbox's size goes to its pool as its create resolved it, each field
// only when set, and none at all for a sandbox without one, so a pool agent
// from before sizes is never sent the field it would refuse (ADR
// 26-11-23-445 §2).
func TestPoolCreateRequestCarriesTheSandboxSize(t *testing.T) {
	request := poolCreateRequestFromOptions("sandbox-1", sandbox.CreateOptions{
		Size: sandbox.Size{CPUVCPUs: 2.5, MemoryBytes: 8 << 30},
	}, false, false, sentinelShape{}, false, false, false, false, false)
	size, ok := request.Size.Get()
	if !ok || size.CpuVcpus.Or(0) != 2.5 || size.MemoryBytes.Or(0) != 8<<30 {
		t.Fatalf("size = %+v (set %v), want 2.5 vCPUs and 8 GiB", size, ok)
	}

	request = poolCreateRequestFromOptions("sandbox-1", sandbox.CreateOptions{
		Size: sandbox.Size{MemoryBytes: 1 << 30},
	}, false, false, sentinelShape{}, false, false, false, false, false)
	if size, ok := request.Size.Get(); !ok || size.CpuVcpus.Set || size.MemoryBytes.Or(0) != 1<<30 {
		t.Fatalf("memory-only size = %+v (set %v), want memory alone", size, ok)
	}

	request = poolCreateRequestFromOptions("sandbox-1", sandbox.CreateOptions{}, false, false, sentinelShape{}, false, false, false, false, false)
	if request.Size.Set {
		t.Fatalf("unsized sandbox sent size %+v, want none", request.Size.Value)
	}
	encoded, err := request.MarshalJSON()
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(encoded), `"size"`) {
		t.Fatalf("unsized create request = %s, want no size field", encoded)
	}
}

// A grant's binding and revision go only to an agent that declared it takes
// them (ADR 26-12-04-514 §2): any other's decoder refuses a field it does not
// know. A grant no binding stands for is sent unmarked to either.
func TestPoolCreateRequestCarriesGrantMarksOnlyToAnAgentThatTakesThem(t *testing.T) {
	route := secretroute.Route{Hosts: []string{"api.github.com"}}
	opts := sandbox.CreateOptions{
		Sentinels: []string{"SENT", "GONE"},
		SentinelGrants: map[string][]secretroute.Grant{
			"SENT": {{Lists: [][]secretroute.Route{{route}}, Binding: "sbd_1", Revision: "r1"}},
			"GONE": {{Lists: [][]secretroute.Route{{}}}},
		},
	}
	old := poolCreateRequestFromOptions("sandbox-1", opts, true, true, sentinelShape{}, false, false, false, false, false)
	grants, _ := old.SentinelGrants.Get()
	if grant := grants["SENT"][0]; grant.Binding.IsSet() || grant.Revision.IsSet() {
		t.Fatalf("an agent that takes no marks was sent %+v", grant)
	}
	current := poolCreateRequestFromOptions("sandbox-1", opts, true, true, sentinelShape{grantMarks: true}, false, false, false, false, false)
	grants, _ = current.SentinelGrants.Get()
	if grant := grants["SENT"][0]; grant.Binding.Or("") != "sbd_1" || grant.Revision.Or("") != "r1" {
		t.Fatalf("SENT = %+v, want its binding and revision", grant)
	}
	if grant := grants["GONE"][0]; grant.Binding.IsSet() || grant.Revision.IsSet() {
		t.Fatalf("GONE = %+v, want no mark on a grant no binding stands for", grant)
	}
}

func TestPoolRouteListsPreserveRefusalAndFenceStrictPOST(t *testing.T) {
	lists := [][]secretroute.Route{
		secretroute.RefusingList(),
		{{Hosts: []string{"example.test"}, Methods: []string{"GET", "POST"}}},
		{{Hosts: []string{"example.test"}, Methods: []string{"POST"}}},
	}
	old := poolRouteLists(lists, sentinelShape{})
	if len(old) != 3 || len(old[0]) != 0 || len(old[2]) != 0 || len(old[1]) != 1 || !slices.Equal(old[1][0].Methods, []string{"GET"}) {
		t.Fatalf("legacy delivery widened a list: %+v", old)
	}
	current := poolRouteLists(lists, sentinelShape{strictMethods: true})
	if len(current) != 3 || len(current[0]) != 0 || len(current[1]) != 1 || len(current[2]) != 1 || !slices.Equal(current[1][0].Methods, []string{"GET", "POST"}) {
		t.Fatalf("current delivery changed the required lists: %+v", current)
	}
}

// What secret metadata says of a sign-in goes only to an agent that declared
// it takes sign-ins; any other is sent the rest, and nothing for a variable
// with nothing else recorded (ADR 26-12-15-359 §5).
func TestASignInGoesOnlyToAnAgentThatTakesIt(t *testing.T) {
	metadata := map[string]sandboxconfig.SecretMetadata{
		"CLAUDE_CODE_OAUTH_TOKEN": {Scopes: []string{"user:inference"}, SignIn: &sandboxconfig.SecretSignIn{Provider: "anthropic", Type: "oauth", Displaces: []string{"ANTHROPIC_API_KEY"}}},
		"CODEX_OAUTH_TOKEN":       {SignIn: &sandboxconfig.SecretSignIn{Provider: "openai", Type: "oauth", Claims: map[string]string{"accountId": "acct-1"}}},
	}
	create := sandbox.CreateOptions{SecretMetadata: metadata}
	update := sandbox.UpdateOptions{SecretEnv: map[string]string{"CODEX_OAUTH_TOKEN": "s"}, SecretMetadata: metadata}
	for name, sent := range map[string]map[string]poolclient.SecretMetadata{
		"create": poolCreateRequestFromOptions("sandbox-1", create, true, true, sentinelShape{}, false, true, false, false, false).SecretMetadata.Value,
		"update": (&poolAgentClient{takesSecretMetadata: true}).updateRequest(update).SecretMetadata.Value,
	} {
		claude, ok := sent["CLAUDE_CODE_OAUTH_TOKEN"]
		if len(sent) != 1 || !ok || claude.SignIn.IsSet() || len(claude.Scopes) != 1 {
			t.Errorf("%s to an agent from before sign-ins = %+v, want Claude's scopes alone", name, sent)
		}
	}
	for name, sent := range map[string]map[string]poolclient.SecretMetadata{
		"create": poolCreateRequestFromOptions("sandbox-1", create, true, true, sentinelShape{}, false, true, true, false, false).SecretMetadata.Value,
		"update": (&poolAgentClient{takesSecretMetadata: true, takesSignIns: true}).updateRequest(update).SecretMetadata.Value,
	} {
		codex := sent["CODEX_OAUTH_TOKEN"].SignIn.Value
		if codex.Provider != "openai" || codex.Type != "oauth" || codex.Claims.Value["accountId"] != "acct-1" ||
			!slices.Equal(sent["CLAUDE_CODE_OAUTH_TOKEN"].SignIn.Value.Displaces, []string{"ANTHROPIC_API_KEY"}) {
			t.Errorf("%s to an agent that takes sign-ins = %+v", name, sent)
		}
	}
}

// A route with a Git block goes only to an agent that declared it takes
// them: an older one's decoder refuses the field, which would fail every
// create and sentinel update sent to it. Leaving the route out only narrows
// what the list allows.
func TestPoolRouteListsSendGitRoutesOnlyToAnAgentThatTakesThem(t *testing.T) {
	gitRoute, err := secretroute.Parse("github.com/acme/web git=fetch")
	if err != nil {
		t.Fatal(err)
	}
	plain := secretroute.Route{Hosts: []string{"api.github.com"}, Methods: []string{"GET"}}
	lists := [][]secretroute.Route{{plain, gitRoute}}
	old := poolRouteLists(lists, sentinelShape{})
	if len(old) != 1 || len(old[0]) != 1 || old[0][0].Git.IsSet() {
		t.Fatalf("an agent that takes no Git routes was sent %+v", old)
	}
	current := poolRouteLists(lists, sentinelShape{git: true})
	if len(current) != 1 || len(current[0]) != 2 || !current[0][1].Git.IsSet() || len(current[0][1].Git.Value.Operations) != 1 || current[0][1].Git.Value.Operations[0] != "fetch" {
		t.Fatalf("an agent that takes Git routes was sent %+v", current)
	}
}
