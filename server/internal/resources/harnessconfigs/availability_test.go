package harnessconfigs

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"reflect"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/discobox-ai/discobox/harness"
	"github.com/discobox-ai/discobox/server/internal/harnessdefs"
	"github.com/discobox-ai/discobox/server/internal/model"
	"github.com/google/go-containerregistry/pkg/v1/remote/transport"
	"golang.org/x/net/http2"
)

type unavailableInspector struct{ err error }

func (i unavailableInspector) InspectBundle(context.Context, string, func(map[string]string) error) (bundleInspection, error) {
	return bundleInspection{}, i.err
}

// Seeding skips a bundle it cannot inspect, so one broken harness cannot stop a
// server. Skipping every one of them is a different condition: the project can
// create no sandbox at all (ADR 0048), which is what startup refuses to serve.
//
// The error names each harness and why its bundle was unusable, because "no
// harness" on its own describes none of the causes — a bundle published without
// its manifest labels, a daemon that is not running, a registry out of reach —
// and they are the only actionable part.
func TestEnsureHarnessAvailableReportsEveryUnusableBundle(t *testing.T) {
	ctx := context.Background()
	st := newTestStore(t)
	svc := &Service{store: st, harnesses: testReferences, inspector: unavailableInspector{
		err: errors.New(`image label "10-platform" is empty`),
	}}

	// Seeding still succeeds: it is best-effort per harness.
	if err := svc.SeedBuiltIns(ctx, "project-1"); err != nil {
		t.Fatalf("seed: %v", err)
	}
	configs, err := st.ListHarnessConfigs(ctx, "project-1")
	if err != nil {
		t.Fatalf("list configs: %v", err)
	}
	if len(configs) != 0 {
		t.Fatalf("configs = %v, want none seeded from unusable bundles", configs)
	}

	err = svc.EnsureHarnessAvailable(ctx, "project-1")
	if err == nil {
		t.Fatal("EnsureHarnessAvailable = nil, want a project with no harness to be refused")
	}
	seeds := svc.seeds()
	if len(seeds) == 0 {
		t.Fatal("no built-in harnesses are defined; this test proves nothing")
	}
	for _, seed := range seeds {
		if !strings.Contains(err.Error(), seed.Slug) {
			t.Fatalf("error = %q, want it to name the %s harness", err, seed.Slug)
		}
	}
	if !strings.Contains(err.Error(), "10-platform") {
		t.Fatalf("error = %q, want the reason each bundle was unusable", err)
	}
}

// Any config counts, not only a seeded built-in. A project that seeded on an
// earlier boot, or whose only harness was registered by hand, has something to
// run whatever this boot's bundles do — so a registry outage cannot stop a server
// that was working yesterday.
func TestEnsureHarnessAvailableAcceptsAConfigItDidNotSeed(t *testing.T) {
	ctx := context.Background()
	st := newTestStore(t)
	if err := st.CreateHarnessConfig(ctx, &model.HarnessConfig{
		ProjectID: "project-1", Slug: "mine", Name: "Mine",
		Bundle: "example.com/mine:v1", BundleDigest: "sha256:mine",
	}); err != nil {
		t.Fatalf("create config: %v", err)
	}
	svc := &Service{store: st, inspector: unavailableInspector{err: errors.New("no such image")}}

	if err := svc.EnsureHarnessAvailable(ctx, "project-1"); err != nil {
		t.Fatalf("EnsureHarnessAvailable = %v, want nil when the project already has a harness", err)
	}
}

func TestReleaseManifestDoesNotSilentlyKeepOldHarnessBundles(t *testing.T) {
	failure := errors.New("release bundle unavailable")
	svc := &Service{store: newTestStore(t), inspector: unavailableInspector{err: failure}, requireBuiltInImages: true, harnesses: harnessdefs.References{
		PlatformBundle: testPlatformBundle, Bundles: map[string]string{"shell": "example.com/shell:v8"},
	}}
	if err := svc.SeedBuiltIns(context.Background(), "project-1"); !errors.Is(err, failure) {
		t.Fatalf("seeding = %v; want release bundle failure", err)
	}
}

func TestReleaseManifestPreservesCustomHarnessOnSlugCollision(t *testing.T) {
	ctx := context.Background()
	st := newTestStore(t)
	custom := &model.HarnessConfig{
		ProjectID: "project-1", Slug: "other-agent", Name: "My agent",
		Bundle: "example.com/mine:v1", BundleDigest: "sha256:mine",
		RunCommand:      []string{"mine"},
		ConfiguredFiles: []model.HarnessConfigFile{{Path: "auth.json", Content: "secret"}},
	}
	if err := st.CreateHarnessConfig(ctx, custom); err != nil {
		t.Fatal(err)
	}
	before, err := st.GetHarnessConfigBySlug(ctx, "project-1", custom.Slug)
	if err != nil {
		t.Fatal(err)
	}
	svc := &Service{store: st, inspector: unavailableInspector{err: errors.New("must not inspect")},
		requireBuiltInImages: true, harnesses: harnessdefs.References{
			Bundles: map[string]string{custom.Slug: "example.com/release:v8"},
		}}
	if err := svc.SeedBuiltIns(ctx, "project-1"); err == nil || !strings.Contains(err.Error(), "other-agent conflicts with a user-created") {
		t.Fatalf("seed = %v; want a visible slug collision", err)
	}
	after, err := st.GetHarnessConfigBySlug(ctx, "project-1", custom.Slug)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(before, after) {
		t.Fatalf("custom config changed: before %#v; after %#v", before, after)
	}
}

func TestAllFailedSeedsLogErrorAndRetainExistingConfigs(t *testing.T) {
	ctx := t.Context()
	st := newTestStore(t)
	existing := &model.HarnessConfig{ProjectID: "project-1", Slug: "codex", Name: "Codex", BuiltIn: true, Bundle: "old:bundle", BundleDigest: "sha256:old", ConfiguredFiles: []model.HarnessConfigFile{{Path: "settings.json", Content: "saved"}}}
	if err := st.CreateHarnessConfig(ctx, existing); err != nil {
		t.Fatal(err)
	}
	before, err := st.GetHarnessConfigBySlug(ctx, "project-1", "codex")
	if err != nil {
		t.Fatal(err)
	}
	var logs bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(old) })
	svc := &Service{store: st, harnesses: testReferences, inspector: unavailableInspector{err: errors.New("stale bundle")}}
	if err := svc.SeedBuiltIns(ctx, "project-1"); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(logs.String(), `"level":"ERROR"`) || !strings.Contains(logs.String(), "all built-in harness seeds failed") || !strings.Contains(logs.String(), `"projectId":"project-1"`) {
		t.Fatalf("missing aggregate error: %s", logs.String())
	}
	after, err := st.GetHarnessConfigBySlug(ctx, "project-1", "codex")
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(before, after) {
		t.Fatalf("failed seed changed durable config: before %#v; after %#v", before, after)
	}
	if err := svc.EnsureHarnessAvailable(ctx, "project-1"); err != nil {
		t.Fatalf("existing config should still run: %v", err)
	}
}

// flakyPlatformInspector fails the first n inspections of the platform bundle
// with a transient registry error, as one reset HTTP/2 stream does, and answers
// as its stub does after.
type flakyPlatformInspector struct {
	*stubInspector
	failures int
	// platformCalls counts the inspections of the platform bundle.
	platformCalls int
}

func (i *flakyPlatformInspector) InspectBundle(ctx context.Context, bundle string, admit func(map[string]string) error) (bundleInspection, error) {
	if bundle == testPlatformBundle {
		i.platformCalls++
	}
	if bundle == testPlatformBundle && i.failures > 0 {
		i.failures--
		return bundleInspection{}, fmt.Errorf("layer sha256:4fec: %w", http2.StreamError{StreamID: 47, Code: http2.ErrCodeInternal})
	}
	return i.stubInspector.InspectBundle(ctx, bundle, admit)
}

// shortBackoff retries as often as the real backoff, without its waits.
var shortBackoff = make([]time.Duration, len(platformFetchBackoff))

// flakyPlatformService is a service on every built-in, each with a bundle the
// inspector answers, whose platform bundle fails its first failures fetches.
func flakyPlatformService(t *testing.T, failures int) (*Service, *flakyPlatformInspector, int) {
	t.Helper()
	refs := map[string]string{}
	byImage := map[string]imageMetadata{}
	for _, seed := range harnessdefs.Seeds(testReferences, false) {
		ref := "example.com/" + seed.Slug + ":v1"
		refs[seed.Slug] = ref
		byImage[ref] = imageMetadata{BundleDigest: "sha256:" + seed.Slug, ImageMetadata: harness.ImageMetadata{
			Harness: &harness.Image{ID: seed.Slug, Name: seed.Name},
		}}
	}
	inspector := &flakyPlatformInspector{stubInspector: &stubInspector{byImage: byImage}, failures: failures}
	return &Service{store: newTestStore(t), harnesses: bundleReferences(refs), inspector: inspector,
		platformFetchBackoff: shortBackoff}, inspector, len(refs)
}

// Every built-in composes on the one platform bundle, so a single failed fetch
// of it must not cost the server every harness: a first start whose platform
// fetch fails once still seeds them all and starts.
func TestSeedBuiltInsSurvivesOneFailedPlatformFetch(t *testing.T) {
	ctx := context.Background()
	svc, _, want := flakyPlatformService(t, 1)

	if err := svc.SeedBuiltIns(ctx, "project-1"); err != nil {
		t.Fatalf("seed: %v", err)
	}
	if err := svc.EnsureHarnessAvailable(ctx, "project-1"); err != nil {
		t.Fatalf("EnsureHarnessAvailable = %v, want one failed platform fetch retried rather than every harness lost", err)
	}
	configs, err := svc.store.ListHarnessConfigs(ctx, "project-1")
	if err != nil {
		t.Fatalf("list configs: %v", err)
	}
	if len(configs) != want {
		t.Fatalf("seeded %d configs, want all %d built-ins", len(configs), want)
	}
}

// A seeding pass whose platform fetch failed through every retry skips every
// built-in; a fetch that works by the time startup checks for a harness seeds
// them there, rather than failing the start for a bundle that is available.
func TestEnsureHarnessAvailableSeedsWhenThePlatformFetchRecovers(t *testing.T) {
	ctx := context.Background()
	svc, inspector, want := flakyPlatformService(t, len(shortBackoff)+1)

	if err := svc.SeedBuiltIns(ctx, "project-1"); err != nil {
		t.Fatalf("seed: %v", err)
	}
	if configs, err := svc.store.ListHarnessConfigs(ctx, "project-1"); err != nil || len(configs) != 0 {
		t.Fatalf("configs after a pass whose every fetch failed = %d (%v), want none", len(configs), err)
	}
	if err := svc.EnsureHarnessAvailable(ctx, "project-1"); err != nil {
		t.Fatalf("EnsureHarnessAvailable = %v, want the recovered fetch to seed every built-in", err)
	}
	configs, err := svc.store.ListHarnessConfigs(ctx, "project-1")
	if err != nil {
		t.Fatalf("list configs: %v", err)
	}
	if len(configs) != want {
		t.Fatalf("seeded %d configs, want all %d built-ins", len(configs), want)
	}
	if got := inspector.platformCalls; got != len(shortBackoff)+2 {
		t.Fatalf("platform fetches = %d, want %d: every retry of the first pass, then one", got, len(shortBackoff)+2)
	}
}

// A platform fetch that never works names the fetch, the bundle and that the
// next start fetches again — never "bundle is available but no config was
// created", which sent the reader looking for a failed write.
func TestEnsureHarnessAvailableNamesAPersistentPlatformFetchFailure(t *testing.T) {
	ctx := context.Background()
	svc, inspector, _ := flakyPlatformService(t, 1<<20)

	if err := svc.SeedBuiltIns(ctx, "project-1"); err != nil {
		t.Fatalf("seed: %v", err)
	}
	err := svc.EnsureHarnessAvailable(ctx, "project-1")
	if err == nil {
		t.Fatal("EnsureHarnessAvailable = nil, want a project whose platform bundle never fetches refused")
	}
	for _, want := range []string{
		`fetch platform bundle "` + testPlatformBundle + `"`,
		"INTERNAL_ERROR",
		"fetched again when the server next starts",
	} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("error = %q, want it to contain %q", err, want)
		}
	}
	if strings.Contains(err.Error(), "no config was created") {
		t.Fatalf("error = %q, want the fetch failure, not a failed write", err)
	}
	// Two passes, the seeding's and the check's, each through every retry:
	// the check's reasons reuse its own pass's fetch.
	if got, want := inspector.platformCalls, 2*(len(shortBackoff)+1); got != want {
		t.Fatalf("platform fetches = %d, want %d", got, want)
	}
}

// A platform fetch that failed for a reason a retry cannot get past — a tag
// that does not exist, a host that does not resolve — answers at once rather
// than holding a start, a registration or a project create through every
// retry.
func TestPlatformFetchDoesNotRetryAPermanentFailure(t *testing.T) {
	inspector := &countingInspector{err: errors.New("MANIFEST_UNKNOWN: manifest unknown")}
	platform := &platformBundle{inspector: inspector, ref: testPlatformBundle, backoff: shortBackoff}
	if _, err := platform.inspect(context.Background()); err == nil {
		t.Fatal("inspect = nil, want the failure")
	}
	if inspector.calls != 1 {
		t.Fatalf("platform inspections = %d, want 1: a permanent failure is not fetched again", inspector.calls)
	}
}

// countingInspector fails every inspection with err, counting them.
type countingInspector struct {
	err   error
	calls int
}

func (i *countingInspector) InspectBundle(context.Context, string, func(map[string]string) error) (bundleInspection, error) {
	i.calls++
	return bundleInspection{}, i.err
}

func TestTransientFetchError(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
		want bool
	}{
		{"reset HTTP/2 stream", fmt.Errorf("layer: %w", http2.StreamError{StreamID: 47, Code: http2.ErrCodeInternal}), true},
		{"body cut short", fmt.Errorf("read layers: %w", io.ErrUnexpectedEOF), true},
		{"connection reset", &net.OpError{Op: "read", Err: syscall.ECONNRESET}, true},
		{"timeout", &net.DNSError{Err: "i/o timeout", IsTimeout: true}, true},
		// The registry's own statuses are the transport's to retry, and have
		// been by the time an error reaches here.
		{"registry unavailable", &transport.Error{StatusCode: http.StatusServiceUnavailable}, false},
		{"tag not found", &transport.Error{StatusCode: http.StatusNotFound}, false},
		{"unauthorized", &transport.Error{StatusCode: http.StatusUnauthorized}, false},
		{"host does not resolve", &net.DNSError{Err: "no such host", IsNotFound: true}, false},
		{"refused for its labels", errors.New("platform bundle carries no layer"), false},
		{"canceled", fmt.Errorf("fetch: %w", context.Canceled), false},
	} {
		if got := transientFetchError(tc.err); got != tc.want {
			t.Errorf("%s: transientFetchError(%v) = %v, want %v", tc.name, tc.err, got, tc.want)
		}
	}
}
