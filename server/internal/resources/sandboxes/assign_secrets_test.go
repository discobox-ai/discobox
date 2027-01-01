package sandboxes

import (
	"context"
	"errors"
	"io"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/discobox-ai/discobox/pkg/execcaller"
	"github.com/discobox-ai/discobox/pkg/sourcecache"

	"github.com/discobox-ai/discobox/pkg/platform"
	"github.com/discobox-ai/discobox/pkg/secretroute"
	"github.com/discobox-ai/discobox/proxy/egress"
	"github.com/discobox-ai/discobox/proxy/gateway"
	"github.com/discobox-ai/discobox/server/internal/auth"
	"github.com/discobox-ai/discobox/server/internal/model"
	"github.com/discobox-ai/discobox/server/internal/sandbox"
	"github.com/discobox-ai/discobox/server/internal/store"
	"github.com/discobox-ai/discobox/server/internal/transport"
)

// recordingProvider is a no-op sandbox.Provider that records the sentinel set
// passed to Update.
type recordingProvider struct {
	updates []sandbox.UpdateOptions
	// updateRefs records the ref of each update, in order.
	updateRefs []sandbox.SandboxRef
	updated    [][]string
	routes     []map[string][]secretroute.Grant
	// updateErrs fail the next updates, one each, in order.
	updateErrs []error
	// egress records each egress policy pushed, and updateErr is what Update
	// answers with.
	egress []egress.Policy
	// gateways records each set of gateways pushed.
	gateways  [][]gateway.Route
	updateErr error
	createErr error
	// onCreate runs inside Create, before it answers: what changes while a
	// create is on its way.
	onCreate func()
	// onUpdate runs inside Update, before it answers: what changes while a
	// push is on its way.
	onUpdate func()
}

func (p *recordingProvider) Initialize(context.Context, *model.SandboxProviderInstance) error {
	return nil
}
func (p *recordingProvider) Close() error { return nil }
func (p *recordingProvider) Definition() sandbox.ProviderDefinition {
	return sandbox.ProviderDefinition{}
}
func (p *recordingProvider) Check(context.Context) error { return nil }

func (p *recordingProvider) Status() sandbox.ProviderStatus  { return sandbox.ProviderStatus{} }
func (p *recordingProvider) Reconcile(context.Context) error { return nil }
func (p *recordingProvider) RemoveProject(context.Context, string) error {
	return nil
}
func (p *recordingProvider) List(context.Context) ([]*sandbox.Sandbox, error) { return nil, nil }
func (p *recordingProvider) Create(context.Context, sandbox.SandboxRef, []byte, sandbox.CreateOptions) (*sandbox.Sandbox, []byte, error) {
	if p.onCreate != nil {
		p.onCreate()
	}
	return nil, nil, p.createErr
}
func (p *recordingProvider) Update(_ context.Context, ref sandbox.SandboxRef, state []byte, opts sandbox.UpdateOptions) (*sandbox.Sandbox, []byte, error) {
	p.updates = append(p.updates, opts)
	p.updateRefs = append(p.updateRefs, ref)
	if p.onUpdate != nil {
		p.onUpdate()
	}
	if len(p.updateErrs) > 0 {
		err := p.updateErrs[0]
		p.updateErrs = p.updateErrs[1:]
		if err != nil {
			return nil, state, err
		}
	}
	if p.updateErr != nil {
		return nil, state, p.updateErr
	}
	if opts.Sentinels != nil {
		p.updated = append(p.updated, append([]string{}, opts.Sentinels...))
		p.routes = append(p.routes, opts.SentinelGrants)
	}
	if opts.Egress != nil {
		p.egress = append(p.egress, *opts.Egress)
	}
	if opts.Gateways != nil {
		p.gateways = append(p.gateways, opts.Gateways)
	}
	return nil, state, nil
}
func (p *recordingProvider) Start(context.Context, sandbox.SandboxRef, []byte) ([]byte, error) {
	return nil, nil
}
func (p *recordingProvider) Stop(context.Context, sandbox.SandboxRef, []byte, time.Duration) ([]byte, error) {
	return nil, nil
}

func (p *recordingProvider) PowerDown(_ context.Context, _ sandbox.SandboxRef, state []byte, _ sandbox.PowerDownReason) (sandbox.Wake, []byte, error) {
	return sandbox.Wake{}, state, nil
}

func (p *recordingProvider) Suspend(_ context.Context, _ sandbox.SandboxRef, state []byte) ([]byte, error) {
	return state, nil
}

func (p *recordingProvider) Restart(context.Context, sandbox.SandboxRef, []byte, time.Duration) ([]byte, error) {
	return nil, nil
}
func (p *recordingProvider) Archive(context.Context, sandbox.SandboxRef, []byte) ([]byte, error) {
	return nil, nil
}

func (p *recordingProvider) Remove(context.Context, sandbox.SandboxRef, []byte) ([]byte, error) {
	return nil, nil
}
func (p *recordingProvider) Get(context.Context, sandbox.SandboxRef, []byte) (*sandbox.Sandbox, error) {
	return nil, nil
}
func (p *recordingProvider) EnsureRunning(context.Context, sandbox.SandboxRef, []byte) error {
	return nil
}

func (p *recordingProvider) AcquireHTTPClient(context.Context, sandbox.SandboxRef, []byte, []string, sandbox.Use, execcaller.Caller) (*transport.HTTPClientLease, error) {
	return nil, nil
}

func (*recordingProvider) ExportTree(context.Context, sandbox.SandboxRef, sandbox.Delivery, []byte) (io.ReadCloser, error) {
	return nil, nil
}

func (*recordingProvider) ImportTree(_ context.Context, _ sandbox.SandboxRef, poolID string, _ platform.Platform, _ io.Reader) (string, error) {
	return poolID, nil
}

func newAssignFixture(t *testing.T) (*Service, *recordingProvider) {
	t.Helper()
	svc, _ := newBindingFixture(t)
	rec := &recordingProvider{}
	manager := sandbox.NewProviderManager(svc.store)
	manager.RegisterProvider("test", rec)
	manager.SetDefault("test")
	svc.sandboxProviders = manager
	// Provider resolution is sandbox → pool → provider instance, so the fixture
	// pool's backing instance carries the registered "test" provider type.
	if err := svc.store.CreateSandboxProviderInstance(context.Background(), &model.SandboxProviderInstance{
		ID: "prov-1", ProjectID: "project-1", Type: "test", Name: "test",
	}); err != nil {
		t.Fatalf("create provider instance: %v", err)
	}
	if err := svc.store.CreatePool(context.Background(), &model.Pool{
		ID:        "pool-1",
		ProjectID: "project-1",
		PoolManifest: model.PoolManifest{
			Name:               "pool-1",
			ProviderInstanceID: "prov-1",
		},
	}); err != nil {
		t.Fatalf("create pool: %v", err)
	}
	if err := svc.store.CreateSandbox(context.Background(), &model.Sandbox{
		ID: "sb-1", ProjectID: "project-1", PoolID: "pool-1", CreatedByUserID: "user-1", Name: "sb-1",
	}); err != nil {
		t.Fatalf("create sandbox: %v", err)
	}
	return svc, rec
}

func TestAssignSandboxHarnessSecretsMintsPushesAndReuses(t *testing.T) {
	ctx := context.Background()
	svc, rec := newAssignFixture(t)
	config := codexConfig(t, svc.store) // declares OPENAI_API_KEY required
	sec := bearerSecret(t, svc.store, "openai", "")
	// The short fixture value infers sk-{hex:3}, which can randomly mint
	// sk-abc again (1 in 4096). Use an explicit, disjoint format so this
	// assignment test can distinguish a minted sentinel from the raw value.
	sec.Format, sec.FormatSet = "sentinel-{hex:32}", true
	if err := svc.store.UpdateSecret(ctx, sec); err != nil {
		t.Fatal(err)
	}
	bindUse(t, svc.store, sec.ID, model.SecretBindingTargetHarnessConfig, config.ID, "OPENAI_API_KEY")

	got, err := svc.AssignSandboxHarnessSecrets(ctx, "project-1", "sb-1", config.ID)
	if err != nil {
		t.Fatalf("assign: %v", err)
	}
	sentinel := got["OPENAI_API_KEY"]
	if sentinel == "" || sentinel == "sk-abc" {
		t.Fatalf("env = %q, want a sentinel that is not the raw value", sentinel)
	}
	if len(rec.updated) != 1 || len(rec.updated[0]) != 1 || rec.updated[0][0] != sentinel {
		t.Fatalf("provider.Update sentinels = %#v, want [%q]", rec.updated, sentinel)
	}

	// A second assignment for the same env reuses the sentinel and does not push.
	got2, err := svc.AssignSandboxHarnessSecrets(ctx, "project-1", "sb-1", config.ID)
	if err != nil {
		t.Fatalf("assign again: %v", err)
	}
	if got2["OPENAI_API_KEY"] != sentinel {
		t.Fatalf("reuse sentinel = %q, want %q", got2["OPENAI_API_KEY"], sentinel)
	}
	if len(rec.updated) != 1 {
		t.Fatalf("second assign pushed again: %#v", rec.updated)
	}
}

// A second harness with no credential bound still runs: it starts signed out,
// and is signed in inside the box (ADR 26-11-02-152 §1).
func TestAssignSandboxHarnessSecretsRunsAnUnboundHarnessSignedOut(t *testing.T) {
	ctx := context.Background()
	svc, _ := newAssignFixture(t)
	config := codexConfig(t, svc.store) // OPENAI_API_KEY declared required, no binding

	sentinels, err := svc.AssignSandboxHarnessSecrets(ctx, "project-1", "sb-1", config.ID)
	if err != nil {
		t.Fatalf("assign an unbound harness: %v", err)
	}
	if _, ok := sentinels["OPENAI_API_KEY"]; ok {
		t.Fatalf("sentinels = %v, want none for a variable nothing binds", sentinels)
	}
}

func (p *recordingProvider) PullSource(context.Context, sandbox.SandboxRef, sourcecache.PullRequest) (sourcecache.Delivery, error) {
	panic("unexpected source pull")
}

func (p *recordingProvider) RefreshSource(context.Context, sandbox.SandboxRef, sourcecache.RefreshRequest) (sourcecache.Refresh, error) {
	panic("unexpected source refresh")
}

// A harness config given to a sandbox for a second harness is attached, not
// copied: removing its binding later reaches the sandbox as it reaches every
// sandbox running the config, and a discobox does not attach one.
func TestAnAttachedHarnessConfigsBindingsStayItsOwn(t *testing.T) {
	ctx := context.Background()
	svc, _ := newAssignFixture(t)
	st := svc.store
	config := codexConfig(t, st)
	sec := bearerSecret(t, st, "openai", "")
	binding := bindUse(t, st, sec.ID, model.SecretBindingTargetHarnessConfig, config.ID, "OPENAI_API_KEY")

	asBox := auth.WithPrincipal(ctx, auth.Principal{Type: auth.PrincipalTypeSandbox, SandboxID: "sb-1", ProjectID: "project-1"})
	if _, err := svc.AssignSandboxHarnessSecrets(asBox, "project-1", "sb-1", config.ID); err == nil {
		t.Fatal("a discobox attached a harness config")
	}
	if _, err := svc.AssignSandboxHarnessSecrets(ctx, "project-1", "sb-1", config.ID); err != nil {
		t.Fatalf("assign: %v", err)
	}
	own, err := st.ListSecretBindings(ctx, "project-1", store.SecretBindingFilter{TargetKind: model.SecretBindingTargetSandbox, TargetID: "sb-1"})
	if err != nil || len(own) != 0 {
		t.Fatalf("sandbox bindings = %+v, %v; want none copied", own, err)
	}
	covered, err := st.ListSandboxIDsCoveredBy(ctx, "project-1", model.SecretBindingTargetHarnessConfig, config.ID)
	if err != nil || len(covered) != 1 || covered[0] != "sb-1" {
		t.Fatalf("covered = %v, %v; want the attached sandbox", covered, err)
	}
	if _, err := st.DeleteSecretBinding(ctx, "project-1", binding.ID, store.BindingChange{Actor: "user-1"}); err != nil {
		t.Fatal(err)
	}
	if rows := materialized(t, st, "sb-1"); len(rows) != 0 {
		t.Fatalf("rows = %+v, want the harness config's removal to reach the sandbox", rows)
	}
}

// A raw binding's row is materialized with its delivery, and its sentinel is
// only the pool's handle (ADR 26-10-27-840): pushed as a raw secret, never
// among the sentinels, and never handed to a harness run in the sandbox.
func TestARawBindingIsPushedRawAndNeverAsASentinel(t *testing.T) {
	ctx := context.Background()
	svc, rec := newAssignFixture(t)
	config := codexConfig(t, svc.store)
	sec := bearerSecret(t, svc.store, "openai", "")
	sec.AllowRaw = true
	if err := svc.store.UpdateSecret(ctx, sec); err != nil {
		t.Fatal(err)
	}
	binding := &model.SecretBinding{ProjectID: "project-1", SecretID: sec.ID, TargetKind: model.SecretBindingTargetHarnessConfig, TargetID: config.ID, Use: true, EnvName: "OPENAI_API_KEY", Raw: "file"}
	if err := svc.store.CreateSecretBinding(ctx, binding, store.BindingChange{Actor: "user-1"}); err != nil {
		t.Fatal(err)
	}
	got, err := svc.AssignSandboxHarnessSecrets(ctx, "project-1", "sb-1", config.ID)
	if err != nil {
		t.Fatalf("assign: %v", err)
	}
	if _, ok := got["OPENAI_API_KEY"]; ok {
		t.Fatalf("env = %#v, want no sentinel for a raw binding", got)
	}
	rows, err := svc.store.ListSandboxSecrets(ctx, "project-1", "sb-1")
	if err != nil || len(rows) != 1 || rows[0].Raw != "file" || rows[0].BindingID != binding.ID {
		t.Fatalf("rows = %+v, %v, want one raw file row", rows, err)
	}
	if len(rec.updates) != 1 {
		t.Fatalf("updates = %d, want one push", len(rec.updates))
	}
	pushed := rec.updates[0]
	if len(pushed.Sentinels) != 0 || len(pushed.SecretEnv) != 0 {
		t.Fatalf("pushed sentinels %v and env %v, want none for a raw binding", pushed.Sentinels, pushed.SecretEnv)
	}
	if pushed.SecretEnv == nil {
		// Nil leaves the pool's last environment standing, and with it any
		// sentinel the variable held before it turned raw, shadowing the value.
		t.Fatal("pushed no secret environment, want an empty one that replaces the last")
	}
	if raw := pushed.RawSecrets[rows[0].Sentinel]; raw != (RawSecret{EnvName: "OPENAI_API_KEY", Delivery: "file"}) {
		t.Fatalf("pushed raw = %#v, want the row's delivery by its sentinel", pushed.RawSecrets)
	}
	if len(pushed.SentinelGrants[rows[0].Sentinel]) == 0 {
		t.Fatalf("pushed grants = %#v, want the raw sentinel's grant", pushed.SentinelGrants)
	}
}

func (p *recordingProvider) CheckCreateCompatibility(context.Context, sandbox.SandboxRef) error {
	return nil
}

// A sign-in on a harness config displaces the other variables of its
// oneOfGroup: a process is handed the sign-in's sentinel and not theirs, and
// theirs stays for what the sign-in does not cover (ADR 26-12-15-359 §3).
func TestAssignSandboxHarnessSecretsWithholdsWhatASignInDisplaces(t *testing.T) {
	ctx := context.Background()
	svc, _ := newAssignFixture(t)
	st := svc.store
	config := &model.HarnessConfig{ID: "hc-signed-in", ProjectID: "project-1", Slug: "signed-in", Name: "signed-in", RunCommand: []string{"x"},
		Secrets: []model.HarnessConfigSecret{{Name: "API_KEY", OneOfGroup: "auth"}, {Name: "OAUTH_TOKEN", OneOfGroup: "auth"}, {Name: "OTHER"}}}
	if err := st.CreateHarnessConfig(ctx, config); err != nil {
		t.Fatal(err)
	}
	signIn := &model.Secret{ID: "signin", ProjectID: "project-1", Name: "signin", Type: model.SecretTypeToken,
		SignInHarnessConfigID: config.ID, SignInProvider: "vendor", EncryptedValue: []byte(`{"token":"t"}`),
		Routes: []model.SecretRoute{{Hosts: []string{"api.example.com"}}}}
	if err := st.CreateSecret(ctx, signIn); err != nil {
		t.Fatal(err)
	}
	bindUse(t, st, signIn.ID, model.SecretBindingTargetHarnessConfig, config.ID, "OAUTH_TOKEN")
	for _, variable := range []string{"API_KEY", "OTHER"} {
		bindUse(t, st, bearerSecret(t, st, strings.ToLower(variable), "").ID, model.SecretBindingTargetHarnessConfig, config.ID, variable)
	}
	got, err := svc.AssignSandboxHarnessSecrets(ctx, "project-1", "sb-1", config.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, displaced := got["API_KEY"]; displaced || got["OAUTH_TOKEN"] == "" || got["OTHER"] == "" {
		t.Fatalf("env = %v, want OAUTH_TOKEN and OTHER alone", got)
	}
}

// A raw binding at a variable a sign-in displaces is not pushed at all: the
// box's agent could keep a sentinel from its processes, but a raw value would
// be a file the sandbox user reads (ADR 26-12-15-359 §3). A raw binding the
// sign-in does not cover is still pushed. The same goes for the push that
// attaches the harness config: it carries the sign-in the attach brings
// (#2799).
func TestARawBindingASignInDisplacesIsNotPushed(t *testing.T) {
	for _, test := range []struct {
		name   string
		attach bool
	}{{"its own harness config", false}, {"one it attaches", true}} {
		t.Run(test.name, func(t *testing.T) {
			ctx := context.Background()
			svc, rec := newAssignFixture(t)
			st := svc.store
			config := &model.HarnessConfig{ID: "hc-signed-in", ProjectID: "project-1", Slug: "signed-in", Name: "signed-in", RunCommand: []string{"x"},
				Secrets: []model.HarnessConfigSecret{{Name: "API_KEY", OneOfGroup: "auth"}, {Name: "OAUTH_TOKEN", OneOfGroup: "auth"}, {Name: "OTHER"}}}
			if err := st.CreateHarnessConfig(ctx, config); err != nil {
				t.Fatal(err)
			}
			signIn := &model.Secret{ID: "signin", ProjectID: "project-1", Name: "signin", Type: model.SecretTypeToken,
				SignInHarnessConfigID: config.ID, SignInProvider: "vendor", EncryptedValue: []byte(`{"token":"t"}`),
				Routes: []model.SecretRoute{{Hosts: []string{"api.example.com"}}}}
			if err := st.CreateSecret(ctx, signIn); err != nil {
				t.Fatal(err)
			}
			if !test.attach {
				sb, err := st.GetSandbox(ctx, "project-1", "sb-1")
				if err != nil {
					t.Fatal(err)
				}
				sb.HarnessConfigID = &config.ID
				if err := st.UpdateSandbox(ctx, sb); err != nil {
					t.Fatal(err)
				}
			}
			bindUse(t, st, signIn.ID, model.SecretBindingTargetHarnessConfig, config.ID, "OAUTH_TOKEN")
			for _, variable := range []string{"API_KEY", "API_KEY_2", "OTHER"} {
				sec := bearerSecret(t, st, strings.ToLower(variable), "")
				sec.AllowRaw = true
				if err := st.UpdateSecret(ctx, sec); err != nil {
					t.Fatal(err)
				}
				binding := &model.SecretBinding{ProjectID: "project-1", SecretID: sec.ID, TargetKind: model.SecretBindingTargetHarnessConfig, TargetID: config.ID, Use: true, EnvName: variable, Raw: "env"}
				if err := st.CreateSecretBinding(ctx, binding, store.BindingChange{Actor: "user-1"}); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := svc.AssignSandboxHarnessSecrets(ctx, "project-1", "sb-1", config.ID); err != nil {
				t.Fatal(err)
			}
			if len(rec.updates) == 0 {
				t.Fatal("no push, want one")
			}
			pushed := rec.updates[len(rec.updates)-1]
			var raw []string
			for _, secret := range pushed.RawSecrets {
				raw = append(raw, secret.EnvName)
			}
			if !slices.Equal(raw, []string{"OTHER"}) {
				t.Fatalf("pushed raw secrets at %v, want OTHER alone; metadata %+v", raw, pushed.SecretMetadata)
			}
			if metadata := pushed.SecretMetadata["OAUTH_TOKEN"]; metadata.SignIn == nil {
				t.Fatalf("pushed metadata = %+v, want the sign-in named", pushed.SecretMetadata)
			}
		})
	}
}

// The push that attaches a harness config carries every grant its binding
// brings: the binding's own, and that of an addition the sandbox already holds,
// which stacks on the binding once the config is attached (#2799).
func TestAFirstAttachPushesTheGrantsOfTheAttachedConfig(t *testing.T) {
	ctx := context.Background()
	svc, rec := newAssignFixture(t)
	st := svc.store
	config := codexConfig(t, st)
	sec := bearerSecret(t, st, "openai", "api.openai.com")
	bindUse(t, st, sec.ID, model.SecretBindingTargetHarnessConfig, config.ID, "OPENAI_API_KEY")
	hour := time.Now().UTC().Add(time.Hour).Truncate(time.Second)
	if err := st.CreateSecretBinding(ctx, &model.SecretBinding{
		ProjectID: "project-1", SecretID: sec.ID, TargetKind: model.SecretBindingTargetSandbox, TargetID: "sb-1",
		Use: true, Adds: true, EnvName: "OPENAI_API_KEY", Routes: []model.SecretRoute{{Hosts: []string{"api.openai.com"}, Methods: []string{"POST"}}}, ExpiresAt: &hour,
	}, store.BindingChange{Actor: "user-1"}); err != nil {
		t.Fatal(err)
	}
	env, err := svc.AssignSandboxHarnessSecrets(ctx, "project-1", "sb-1", config.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(rec.updates) != 1 {
		t.Fatalf("pushes = %d, want one", len(rec.updates))
	}
	grants := rec.updates[0].SentinelGrants[env["OPENAI_API_KEY"]]
	if len(grants) != 2 || grants[0].ExpiresAt != nil || grants[1].ExpiresAt == nil || !grants[1].ExpiresAt.Equal(hour) {
		t.Fatalf("pushed grants = %+v, want the attached binding's and the addition's with its expiry", rec.updates[0].SentinelGrants)
	}
}

// An attach marks the sandbox's delivery in its own transaction, so a push
// that fails is made again: the next call finds nothing changed and makes none
// (#2799).
func TestAnAttachWhosePushFailsLeavesTheDeliveryMarked(t *testing.T) {
	ctx, svc, st, _ := createIntentFixture(t)
	rec := &recordingProvider{updateErr: errors.New("pool unreachable")}
	manager := sandbox.NewProviderManager(st)
	manager.RegisterProvider("test", rec)
	manager.SetDefault("test")
	svc.sandboxProviders = manager
	if err := st.CreateSandbox(ctx, &model.Sandbox{ID: "sb-1", ProjectID: "project-1", CreatedByUserID: "user-1", Name: "sb-1", PoolID: "pool-1"}); err != nil {
		t.Fatal(err)
	}
	config := codexConfig(t, st)
	bindUse(t, st, bearerSecret(t, st, "openai", "").ID, model.SecretBindingTargetHarnessConfig, config.ID, "OPENAI_API_KEY")
	if _, err := svc.AssignSandboxHarnessSecrets(ctx, "project-1", "sb-1", config.ID); !errors.Is(err, rec.updateErr) {
		t.Fatalf("assign = %v, want the push's failure", err)
	}
	dirty, err := svc.engine.ListDirty(ctx, SentinelsResourceType)
	if err != nil {
		t.Fatal(err)
	}
	if len(dirty) != 1 || dirty[0].ResourceID != SandboxDirtyID("project-1", "sb-1") {
		t.Fatalf("dirty = %v, want the sandbox's delivery marked", dirty)
	}
}

// A create that loaded the sandbox before a harness config was attached can
// land after the attach's delivery and overwrite it. Its check loads the
// sandbox again, so the delivery is marked (#2799), also when the create
// removed the attached config's rows and so matches what is left.
func TestASendReadBeforeAnAttachMarksTheDeliveryAgain(t *testing.T) {
	for _, test := range []struct {
		name        string
		materialize bool
	}{{"with the attached rows", false}, {"after removing the attached rows", true}} {
		t.Run(test.name, func(t *testing.T) {
			ctx, svc, st, _ := createIntentFixture(t)
			if err := st.CreateSandbox(ctx, &model.Sandbox{ID: "sb-1", ProjectID: "project-1", CreatedByUserID: "user-1", Name: "sb-1", PoolID: "pool-1"}); err != nil {
				t.Fatal(err)
			}
			config := codexConfig(t, st)
			bindUse(t, st, bearerSecret(t, st, "openai", "").ID, model.SecretBindingTargetHarnessConfig, config.ID, "OPENAI_API_KEY")
			before, err := st.GetSandbox(ctx, "project-1", "sb-1")
			if err != nil {
				t.Fatal(err)
			}
			if _, err := st.AttachSandboxHarnessConfig(ctx, "project-1", "sb-1", config.ID); err != nil {
				t.Fatal(err)
			}
			if rows := materialized(t, st, "sb-1"); len(rows) != 1 {
				t.Fatalf("rows = %+v, want the attached config's", rows)
			}
			if test.materialize {
				if changed, err := materializeSandboxSecrets(ctx, st, before); err != nil || !changed {
					t.Fatalf("materialize = %v, %v, want the attached row removed", changed, err)
				}
			}
			sent, err := readSentinelSend(ctx, st, before)
			if err != nil {
				t.Fatal(err)
			}
			if err := markSentinelsIfStale(ctx, st, svc.engine, before, sent); err != nil {
				t.Fatal(err)
			}
			if dirty, _ := svc.engine.ListDirty(ctx, SentinelsResourceType); len(dirty) != 1 {
				t.Fatalf("dirty = %v, want the delivery marked again for the attached config", dirty)
			}
		})
	}
}
