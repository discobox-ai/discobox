package pools

import (
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	"gorm.io/gorm"

	"aidanwoods.dev/go-paseto"
	"github.com/go-faster/jx"

	serverapi "github.com/discobox-ai/discobox/api/gen"
	"github.com/discobox-ai/discobox/server/internal/auth"
	poolagentauth "github.com/discobox-ai/discobox/server/internal/auth/poolagent"
	"github.com/discobox-ai/discobox/server/internal/config"
	"github.com/discobox-ai/discobox/server/internal/database"
	"github.com/discobox-ai/discobox/server/internal/encryption"
	"github.com/discobox-ai/discobox/server/internal/model"
	"github.com/discobox-ai/discobox/server/internal/reconcile"
	"github.com/discobox-ai/discobox/server/internal/sandbox"
	services "github.com/discobox-ai/discobox/server/internal/services"
	"github.com/discobox-ai/discobox/server/internal/store"
)

func newAgentServiceTestFixture(t *testing.T) (*Service, *poolagentauth.Manager) {
	t.Helper()
	ctx := context.Background()
	db, err := database.New(database.Config{DSN: ":memory:"})
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := db.Migrate(ctx); err != nil {
		t.Fatalf("migrate db: %v", err)
	}
	appStore := store.New(db.Write, db.Read)

	key, err := encryption.GenerateLocalKey()
	if err != nil {
		t.Fatalf("generate key: %v", err)
	}
	keyring, err := encryption.New(ctx, config.EncryptionSettings{
		Provider: config.EncryptionLocal,
		Local:    config.LocalEncryptionSettings{Key: key},
	}, store.NewEncryptionKeys(db.Write, db.CurrentRead()))
	if err != nil {
		t.Fatalf("new keyring: %v", err)
	}
	agentAuth := poolagentauth.NewManager(appStore, keyring)

	controlPlane := NewControlPlane(appStore, nil, nil)
	controlPlane.SetAgentAuthManager(agentAuth)

	if err := appStore.UpsertProject(ctx, &model.Project{ID: "project-1", OwnerUserID: "user-1", Name: "project-1"}); err != nil {
		t.Fatalf("create project: %v", err)
	}
	for _, poolID := range []string{"pool-a", "pool-b"} {
		providerID := "prov-" + poolID
		if err := appStore.CreateSandboxProviderInstance(ctx, &model.SandboxProviderInstance{ID: providerID, ProjectID: "project-1", Type: "docker", Name: providerID}); err != nil {
			t.Fatalf("create provider %s: %v", providerID, err)
		}
		if err := appStore.CreatePool(ctx, &model.Pool{ID: poolID, ProjectID: "project-1", PoolManifest: model.PoolManifest{Name: poolID, ProviderInstanceID: providerID}}); err != nil {
			t.Fatalf("create pool %s: %v", poolID, err)
		}
	}
	if err := appStore.CreateSandbox(ctx, &model.Sandbox{
		ID: "sandbox-a", ProjectID: "project-1", PoolID: "pool-a", CreatedByUserID: "user-1", Name: "sandbox-a",
	}); err != nil {
		t.Fatalf("create sandbox-a: %v", err)
	}
	if err := appStore.CreateSandbox(ctx, &model.Sandbox{
		ID: "sandbox-b", ProjectID: "project-1", PoolID: "pool-b", CreatedByUserID: "user-1", Name: "sandbox-b",
	}); err != nil {
		t.Fatalf("create sandbox-b: %v", err)
	}

	return NewService(appStore, nil, controlPlane, &recordedDelivery{}, sandbox.EndpointPolicy{}), agentAuth
}

// TestMintSandboxAgentStatusTokensScopeIsAlwaysStatusRead is the load-bearing
// test for this endpoint's whole reason to exist: no matter what a caller
// requests, the minted token must carry exactly the two scopes of the pool
// agent's poll, status:read and inventory:read (ADR 26-10-11-657 §1), and
// nothing else, since a pool agent is meant to be able to read a sandbox's
// status and inventory and nothing more.
func TestMintSandboxAgentStatusTokensScopeIsAlwaysStatusRead(t *testing.T) {
	svc, agentAuth := newAgentServiceTestFixture(t)
	ctx := auth.WithPrincipal(context.Background(), auth.Principal{
		Type:   auth.PrincipalTypePool,
		PoolID: "pool-a",
	})

	resp, err := svc.MintSandboxAgentStatusTokens(ctx, "pool-a", services.MintSandboxAgentStatusTokensBody{
		SandboxIds: []string{"sandbox-a"},
	})
	if err != nil {
		t.Fatalf("mint tokens: %v", err)
	}
	if len(resp.Tokens) != 1 {
		t.Fatalf("tokens = %d, want 1", len(resp.Tokens))
	}
	tok := resp.Tokens[0]
	if tok.SandboxId != "sandbox-a" {
		t.Fatalf("sandboxId = %q, want sandbox-a", tok.SandboxId)
	}

	publicKeyText, err := agentAuth.EnsureTrustKey(ctx)
	if err != nil {
		t.Fatalf("ensure trust key: %v", err)
	}
	publicKey := decodeTestPublicKey(t, publicKeyText)
	parser := paseto.NewParserForValidNow()
	parser.AddRule(paseto.ForAudience(poolagentauth.SandboxAgentAudience))
	parsed, err := parser.ParseV4Public(publicKey, tok.Token, nil)
	if err != nil {
		t.Fatalf("parse minted token: %v", err)
	}
	var scopes []string
	if err := parsed.Get("scopes", &scopes); err != nil {
		t.Fatalf("read scopes claim: %v", err)
	}
	if want := []string{poolagentauth.ScopeStatusRead, poolagentauth.ScopeInventoryRead}; !reflect.DeepEqual(scopes, want) {
		t.Fatalf("scopes = %v, want exactly %v", scopes, want)
	}
}

func inventoryEntry(sandboxID, digest string, observedAt time.Time, inventory map[string]string) serverapi.SandboxInventoryEntry {
	entry := serverapi.SandboxInventoryEntry{SandboxId: sandboxID, Digest: digest, ObservedAt: observedAt}
	if inventory != nil {
		document := serverapi.SandboxInventoryEntryInventory{}
		for key, value := range inventory {
			document[key] = jx.Raw(value)
		}
		entry.Inventory = serverapi.NewOptSandboxInventoryEntryInventory(document)
	}
	return entry
}

// A pool's inventory report stores an inventory sent in full, moves a held one
// forward when sent by digest, and names what it does not hold so the pool
// agent sends it in full (ADR 26-10-11-657 §2).
func TestReportSandboxInventoriesStoresConfirmsAndAsksForWhatItLacks(t *testing.T) {
	svc, _ := newAgentServiceTestFixture(t)
	ctx := auth.WithPrincipal(context.Background(), auth.Principal{Type: auth.PrincipalTypePool, PoolID: "pool-a"})
	at := time.Date(2026, 10, 11, 0, 0, 0, 0, time.UTC)
	report := func(entries ...serverapi.SandboxInventoryEntry) []string {
		t.Helper()
		resp, err := svc.ReportSandboxInventories(ctx, "pool-a", services.ReportSandboxInventoriesBody{Sandboxes: entries})
		if err != nil {
			t.Fatalf("report: %v", err)
		}
		if resp.Wanted == nil {
			t.Fatal("wanted is nil: the answer must encode it as a list")
		}
		return resp.Wanted
	}

	// By digest alone, before anything is held: asked for.
	if wanted := report(inventoryEntry("sandbox-a", "sha256:one", at, nil)); !reflect.DeepEqual(wanted, []string{"sandbox-a"}) {
		t.Fatalf("wanted = %v, want sandbox-a: nothing is held for it", wanted)
	}
	if wanted := report(inventoryEntry("sandbox-a", "sha256:one", at, map[string]string{"execs": `[{"id":"exec-1"}]`, "digest": `"sha256:one"`})); len(wanted) != 0 {
		t.Fatalf("wanted = %v after a full inventory", wanted)
	}
	if wanted := report(inventoryEntry("sandbox-a", "sha256:one", at.Add(15*time.Second), nil)); len(wanted) != 0 {
		t.Fatalf("wanted = %v for the digest that is held", wanted)
	}
	held, err := svc.store.GetSandboxInventory(ctx, "project-1", "sandbox-a")
	if err != nil {
		t.Fatalf("get inventory: %v", err)
	}
	var document map[string]json.RawMessage
	if err := json.Unmarshal(held.Document, &document); err != nil {
		t.Fatalf("stored document %q: %v", held.Document, err)
	}
	if string(document["execs"]) != `[{"id":"exec-1"}]` || held.Digest != "sha256:one" || !held.ObservedAt.Equal(at.Add(15*time.Second)) {
		t.Fatalf("held = %+v (%s), want the posted inventory observed at +15s", held, held.Document)
	}
	// A digest other than the one held: asked for, and the held one untouched.
	if wanted := report(inventoryEntry("sandbox-a", "sha256:two", at.Add(30*time.Second), nil)); !reflect.DeepEqual(wanted, []string{"sandbox-a"}) {
		t.Fatalf("wanted = %v, want sandbox-a: a different inventory is held", wanted)
	}
}

// A pool cannot write an inventory onto a sandbox it does not host, nor learn
// from the answer that such a sandbox exists; and only a pool may report.
func TestReportSandboxInventoriesIsLimitedToThePoolsOwnSandboxes(t *testing.T) {
	svc, _ := newAgentServiceTestFixture(t)
	ctx := auth.WithPrincipal(context.Background(), auth.Principal{Type: auth.PrincipalTypePool, PoolID: "pool-a"})
	at := time.Now().UTC()

	resp, err := svc.ReportSandboxInventories(ctx, "pool-a", services.ReportSandboxInventoriesBody{Sandboxes: []serverapi.SandboxInventoryEntry{
		inventoryEntry("sandbox-b", "sha256:one", at, map[string]string{"execs": `[]`}),
		inventoryEntry("sandbox-b", "sha256:one", at, nil),
		inventoryEntry("does-not-exist", "sha256:one", at, nil),
	}})
	if err != nil {
		t.Fatalf("report: %v", err)
	}
	if len(resp.Wanted) != 0 {
		t.Fatalf("wanted = %v, want nothing named for sandboxes the pool does not host", resp.Wanted)
	}
	if _, err := svc.store.GetSandboxInventory(ctx, "project-1", "sandbox-b"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("sandbox-b inventory: %v, want none written by another pool", err)
	}

	for name, caller := range map[string]context.Context{
		"another pool": auth.WithPrincipal(context.Background(), auth.Principal{Type: auth.PrincipalTypePool, PoolID: "pool-b"}),
		"a user":       auth.WithPrincipal(context.Background(), auth.Principal{Type: auth.PrincipalTypeUser, UserID: "user-1", Scopes: []string{auth.ScopeAll}}),
	} {
		if _, err := svc.ReportSandboxInventories(caller, "pool-a", services.ReportSandboxInventoriesBody{}); err == nil {
			t.Errorf("%s reported inventories for pool-a", name)
		}
	}
}

// TestMintSandboxAgentStatusTokensSkipsSandboxesOutsidePool confirms a pool
// cannot obtain a status token for a sandbox it does not host, and that one
// such request does not fail the whole batch.
func TestMintSandboxAgentStatusTokensSkipsSandboxesOutsidePool(t *testing.T) {
	svc, _ := newAgentServiceTestFixture(t)
	ctx := auth.WithPrincipal(context.Background(), auth.Principal{
		Type:   auth.PrincipalTypePool,
		PoolID: "pool-a",
	})

	resp, err := svc.MintSandboxAgentStatusTokens(ctx, "pool-a", services.MintSandboxAgentStatusTokensBody{
		SandboxIds: []string{"sandbox-a", "sandbox-b", "does-not-exist"},
	})
	if err != nil {
		t.Fatalf("mint tokens: %v", err)
	}
	if len(resp.Tokens) != 1 || resp.Tokens[0].SandboxId != "sandbox-a" {
		t.Fatalf("tokens = %+v, want exactly sandbox-a", resp.Tokens)
	}
}

// TestReportSandboxAgentStatusWritesOwnedSandbox confirms a pool's status
// report lands on a sandbox it hosts.
func TestReportSandboxAgentStatusWritesOwnedSandbox(t *testing.T) {
	svc, _ := newAgentServiceTestFixture(t)
	ctx := auth.WithPrincipal(context.Background(), auth.Principal{
		Type:   auth.PrincipalTypePool,
		PoolID: "pool-a",
	})
	observedAt := time.Now().UTC().Truncate(time.Second)

	err := svc.ReportSandboxAgentStatus(ctx, "pool-a", time.Time{}, services.ReportSandboxAgentStatusBody{
		Sandboxes: []serverapi.SandboxAgentStatusEntry{
			{
				SandboxId:  "sandbox-a",
				Status:     serverapi.NewOptSandboxAgentStatusEntryStatus(serverapi.SandboxAgentStatusEntryStatus{"sessions": jx.Raw("[]")}),
				ObservedAt: observedAt,
			},
		},
	})
	if err != nil {
		t.Fatalf("report status: %v", err)
	}

	got := reportsOf(t, svc, "sandbox-a").Agent
	if got.ObservedAt == nil || !got.ObservedAt.Equal(observedAt) {
		t.Fatalf("agentStatusObservedAt = %v, want %v", got.ObservedAt, observedAt)
	}
}

// reportsOf is what the store holds of the last reports about a sandbox.
func reportsOf(t *testing.T, svc *Service, sandboxID string) model.SandboxReports {
	t.Helper()
	reports, err := svc.store.SandboxReports(context.Background(), sandboxID)
	if err != nil {
		t.Fatalf("read reports: %v", err)
	}
	return reports[sandboxID]
}

// A pool's report that a running sandbox's agent is unreachable tells the
// sandboxes service which sandbox it is, and leaves the stored status for that
// service to read, so the power-down the status asks for is tried again
// (ADR 26-12-09-943 §1).
func TestAnUnreachableReportHandsOnTheSandbox(t *testing.T) {
	svc, _ := newAgentServiceTestFixture(t)
	reporter := &capturingReporter{}
	svc.sandboxReporter = reporter
	ctx := auth.WithPrincipal(context.Background(), auth.Principal{Type: auth.PrincipalTypePool, PoolID: "pool-a"})
	stored := `{"autostop":{"sleep":{"request":"agent"}}}`
	if err := svc.store.Transaction(ctx, func(_ *store.Store, tx *gorm.DB) error {
		return tx.Model(&model.Sandbox{}).Where("id = ?", "sandbox-a").Update("runtime_state", model.SandboxRuntimeStateRunning).Error
	}); err != nil {
		t.Fatal(err)
	}
	if err := svc.store.UpdateSandboxAgentStatus(ctx, store.SandboxAgentStatusReport{
		ProjectID: "project-1", SandboxID: "sandbox-a", Status: model.RawJSON(stored), ObservedAt: time.Now().UTC(),
	}); err != nil {
		t.Fatal(err)
	}
	err := svc.ReportSandboxAgentStatus(ctx, "pool-a", time.Now().UTC(), services.ReportSandboxAgentStatusBody{
		Sandboxes: []serverapi.SandboxAgentStatusEntry{{
			SandboxId: "sandbox-a", ObservedAt: time.Now().UTC(),
			Unreachable: serverapi.NewOptString("connection refused"),
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(reporter.unreachable, []string{"sandbox-a"}) {
		t.Fatalf("handed on %v, want sandbox-a", reporter.unreachable)
	}
	sb, err := svc.store.GetSandbox(ctx, "project-1", "sandbox-a")
	if err != nil {
		t.Fatal(err)
	}
	if string(reportsOf(t, svc, "sandbox-a").Agent.Status) != stored || sb.RuntimeState != model.SandboxRuntimeStateRunning {
		t.Fatalf("status = %s, runtime state = %s, want both as they stood before the report", reportsOf(t, svc, "sandbox-a").Agent.Status, sb.RuntimeState)
	}
}

// A time that a sandbox's status carries can decode and then not encode. It is
// left out, and neither the rest of that status nor the other sandboxes of the
// report are lost with it.
func TestReportSandboxAgentStatusSurvivesATimeThatDoesNotEncode(t *testing.T) {
	for _, at := range []string{"9999-12-31T23:59:59-01:00", "0000-01-01T00:00:00+01:00"} {
		t.Run(at, func(t *testing.T) {
			svc, _ := newAgentServiceTestFixture(t)
			if err := svc.store.CreateSandbox(t.Context(), &model.Sandbox{
				ID: "sandbox-c", ProjectID: "project-1", PoolID: "pool-a", CreatedByUserID: "user-1", Name: "sandbox-c",
			}); err != nil {
				t.Fatal(err)
			}
			ctx := auth.WithPrincipal(context.Background(), auth.Principal{Type: auth.PrincipalTypePool, PoolID: "pool-a"})
			observedAt := time.Now().UTC().Truncate(time.Second)
			entry := func(id string, status serverapi.SandboxAgentStatusEntryStatus) serverapi.SandboxAgentStatusEntry {
				return serverapi.SandboxAgentStatusEntry{SandboxId: id, Status: serverapi.NewOptSandboxAgentStatusEntryStatus(status), ObservedAt: observedAt}
			}
			err := svc.ReportSandboxAgentStatus(ctx, "pool-a", time.Time{}, services.ReportSandboxAgentStatusBody{
				Sandboxes: []serverapi.SandboxAgentStatusEntry{
					entry("sandbox-a", serverapi.SandboxAgentStatusEntryStatus{
						"autostop": jx.Raw(`{"idle":true,"wakeAt":"` + at + `"}`),
						"oomKills": jx.Raw(`{"count":1,"last":{"at":"` + at + `"}}`),
						"sessions": jx.Raw(`[{"lastAccessedAt":"` + at + `"}]`),
					}),
					entry("sandbox-c", serverapi.SandboxAgentStatusEntryStatus{"sessions": jx.Raw("[]")}),
				},
			})
			if err != nil {
				t.Fatalf("report status: %v", err)
			}
			for _, id := range []string{"sandbox-a", "sandbox-c"} {
				if got := reportsOf(t, svc, id).Agent; got.ObservedAt == nil || got.LastActiveAt != nil {
					t.Fatalf("%s: observed at %v, last active at %v, want it recorded with no access", id, got.ObservedAt, got.LastActiveAt)
				}
			}
			box, err := svc.store.GetSandbox(ctx, "project-1", "sandbox-a")
			if err != nil {
				t.Fatal(err)
			}
			if facts := box.AgentFacts; facts == nil || facts.PowerDown != model.SandboxPowerDownIdle || facts.WakeAt != nil || facts.OOMKill != nil {
				t.Fatalf("facts = %+v, want the power-down without the times", facts)
			}
		})
	}
}

// The same time in a resource report is replaced by the report's own.
func TestReportPoolResourcesSurvivesATimeThatDoesNotEncode(t *testing.T) {
	svc, _ := newAgentServiceTestFixture(t)
	ctx := auth.WithPrincipal(context.Background(), auth.Principal{Type: auth.PrincipalTypePool, PoolID: "pool-a"})
	sent, err := time.Parse(time.RFC3339, "9999-12-31T23:59:59-01:00")
	if err != nil {
		t.Fatal(err)
	}
	reportedAt := time.Now().UTC().Truncate(time.Second)
	if err := svc.ReportPoolResources(ctx, "pool-a", services.ReportPoolResourcesBody{
		Report:    serverapi.PoolResourceReport{ReportedAt: reportedAt},
		Sandboxes: []serverapi.SandboxResourceConsumption{{SandboxId: "sandbox-a", ObservedAt: serverapi.NewOptDateTime(sent)}},
	}); err != nil {
		t.Fatal(err)
	}
	if got := reportsOf(t, svc, "sandbox-a").Resources.ObservedAt; got == nil || !got.Equal(reportedAt) {
		t.Fatalf("observed at %v, want the report's own time %v", got, reportedAt)
	}
}

// TestReportSandboxAgentStatusSkipsSandboxOutsidePool confirms a pool cannot
// write status onto a sandbox it does not host, and that this does not error
// the whole request (the entry is silently skipped).
func TestReportSandboxAgentStatusSkipsSandboxOutsidePool(t *testing.T) {
	svc, _ := newAgentServiceTestFixture(t)
	ctx := auth.WithPrincipal(context.Background(), auth.Principal{
		Type:   auth.PrincipalTypePool,
		PoolID: "pool-a",
	})
	observedAt := time.Now().UTC().Truncate(time.Second)

	err := svc.ReportSandboxAgentStatus(ctx, "pool-a", time.Time{}, services.ReportSandboxAgentStatusBody{
		Sandboxes: []serverapi.SandboxAgentStatusEntry{
			{SandboxId: "sandbox-b", Status: serverapi.NewOptSandboxAgentStatusEntryStatus(serverapi.SandboxAgentStatusEntryStatus{}), ObservedAt: observedAt},
		},
	})
	if err != nil {
		t.Fatalf("report status: %v", err)
	}

	got := reportsOf(t, svc, "sandbox-b").Agent
	if got.ObservedAt != nil {
		t.Fatalf("agentStatusObservedAt = %v, want nil (pool-a must not write onto pool-b's sandbox)", got.ObservedAt)
	}
}

// Each handler that takes a pool's list of sandboxes acts on the pool's own,
// skips another pool's and unknown ones without an error, and reads which are
// the pool's with one query however many the list names. Loading every named
// sandbox whole was a third of the server's CPU (#3025).
func TestAPoolsListOfSandboxesIsCheckedWithOneQuery(t *testing.T) {
	ids := []string{"sandbox-b", "sandbox-a", "does-not-exist", "sandbox-a2"}
	owned := []string{"sandbox-a", "sandbox-a2"}
	at := time.Now().UTC().Truncate(time.Second)

	// reported is which sandboxes hold what a handler writes, by the column
	// it dates the write with.
	reported := func(observedAt func(model.SandboxReports) *time.Time) func(*testing.T, *Service) []string {
		return func(t *testing.T, svc *Service) []string {
			t.Helper()
			var written []string
			for _, id := range []string{"sandbox-a", "sandbox-a2", "sandbox-b"} {
				if observedAt(reportsOf(t, svc, id)) != nil {
					written = append(written, id)
				}
			}
			return written
		}
	}
	for name, tc := range map[string]struct {
		// call sends the list and returns the sandboxes the answer names.
		call func(context.Context, *Service) ([]string, error)
		// written is the sandboxes the call wrote, where the answer names none.
		written func(*testing.T, *Service) []string
	}{
		"mint tokens": {call: func(ctx context.Context, svc *Service) ([]string, error) {
			resp, err := svc.MintSandboxAgentStatusTokens(ctx, "pool-a", services.MintSandboxAgentStatusTokensBody{SandboxIds: ids})
			if err != nil {
				return nil, err
			}
			var minted []string
			for _, token := range resp.Tokens {
				minted = append(minted, token.SandboxId)
			}
			return minted, nil
		}},
		"agent status": {
			call: func(ctx context.Context, svc *Service) ([]string, error) {
				var body services.ReportSandboxAgentStatusBody
				for _, id := range ids {
					body.Sandboxes = append(body.Sandboxes, serverapi.SandboxAgentStatusEntry{
						SandboxId: id, ObservedAt: at,
						Status: serverapi.NewOptSandboxAgentStatusEntryStatus(serverapi.SandboxAgentStatusEntryStatus{}),
					})
				}
				return nil, svc.ReportSandboxAgentStatus(ctx, "pool-a", time.Time{}, body)
			},
			written: reported(func(reports model.SandboxReports) *time.Time { return reports.Agent.ObservedAt }),
		},
		"inventories": {call: func(ctx context.Context, svc *Service) ([]string, error) {
			var body services.ReportSandboxInventoriesBody
			for _, id := range ids {
				body.Sandboxes = append(body.Sandboxes, inventoryEntry(id, "sha256:one", at, nil))
			}
			resp, err := svc.ReportSandboxInventories(ctx, "pool-a", body)
			if err != nil {
				return nil, err
			}
			return resp.Wanted, nil
		}},
		"resources": {
			call: func(ctx context.Context, svc *Service) ([]string, error) {
				body := services.ReportPoolResourcesBody{Report: serverapi.PoolResourceReport{ReportedAt: at}}
				for _, id := range ids {
					body.Sandboxes = append(body.Sandboxes, serverapi.SandboxResourceConsumption{SandboxId: id})
				}
				return nil, svc.ReportPoolResources(ctx, "pool-a", body)
			},
			written: reported(func(reports model.SandboxReports) *time.Time { return reports.Resources.ObservedAt }),
		},
	} {
		t.Run(name, func(t *testing.T) {
			svc, _ := newAgentServiceTestFixture(t)
			ctx := poolPrincipalContext(t, "pool-a")
			if err := svc.store.CreateSandbox(ctx, &model.Sandbox{
				ID: "sandbox-a2", ProjectID: "project-1", PoolID: "pool-a", CreatedByUserID: "user-1", Name: "sandbox-a2",
			}); err != nil {
				t.Fatal(err)
			}
			var ownership, whole int
			if err := svc.store.Transaction(ctx, func(_ *store.Store, tx *gorm.DB) error {
				return tx.Callback().Query().After("gorm:query").Register("test:count", func(db *gorm.DB) {
					sql := strings.NewReplacer("`", "", `"`, "").Replace(db.Statement.SQL.String())
					switch {
					case strings.HasPrefix(sql, "SELECT id FROM sandboxes WHERE project_id = ? AND pool_id = ?"):
						ownership++
					case strings.HasPrefix(sql, "SELECT * FROM sandboxes"):
						whole++
					}
				})
			}); err != nil {
				t.Fatal(err)
			}

			got, err := tc.call(ctx, svc)
			if err != nil {
				t.Fatal(err)
			}
			if ownership != 1 || whole != 0 {
				t.Errorf("ownership queries = %d, whole sandbox loads = %d, want 1 and 0", ownership, whole)
			}
			if tc.written != nil {
				got = tc.written(t, svc)
			}
			if !reflect.DeepEqual(got, owned) {
				t.Errorf("acted on %v, want %v", got, owned)
			}
		})
	}
}

// TestReportSandboxAgentStatusRequiresPoolPrincipal confirms a user principal
// (or none) cannot report status — only an authenticated pool agent can.
func TestReportSandboxAgentStatusRequiresPoolPrincipal(t *testing.T) {
	svc, _ := newAgentServiceTestFixture(t)
	ctx := auth.WithPrincipal(context.Background(), auth.Principal{
		Type:   auth.PrincipalTypeUser,
		UserID: "user-1",
	})

	err := svc.ReportSandboxAgentStatus(ctx, "pool-a", time.Time{}, services.ReportSandboxAgentStatusBody{})
	var statusErr interface{ StatusCode() int }
	if err == nil || !errors.As(err, &statusErr) || statusErr.StatusCode() != 403 {
		t.Fatalf("report status = %v, want 403 forbidden", err)
	}
}

func TestReportPoolResourcesSplitsAcrossPoolAndSandboxRows(t *testing.T) {
	svc, _ := newAgentServiceTestFixture(t)
	ctx := auth.WithPrincipal(context.Background(), auth.Principal{
		Type:   auth.PrincipalTypePool,
		PoolID: "pool-a",
	})
	reportedAt := time.Now().UTC().Truncate(time.Second)
	observedAt := reportedAt.Add(-3 * time.Second)

	err := svc.ReportPoolResources(ctx, "pool-a", services.ReportPoolResourcesBody{
		Report: serverapi.PoolResourceReport{
			ReportedAt: reportedAt,
			CPU: serverapi.PoolCPUUsage{
				UsageUsec: 900_000_000,
				Vcpus:     serverapi.NewOptFloat64(8.1),
			},
			Memory:  serverapi.PoolMemoryUsage{CurrentBytes: 24 << 30},
			Storage: serverapi.PoolStorageUsage{Root: "/var/lib/discobox"},
		},
		Sandboxes: []serverapi.SandboxResourceConsumption{{
			SandboxId:  "sandbox-a",
			ObservedAt: serverapi.NewOptDateTime(observedAt),
			CPU: serverapi.NewOptSandboxCPUConsumption(serverapi.SandboxCPUConsumption{
				UsageUsec: 8_204_113_000,
				Vcpus:     serverapi.NewOptFloat64(3.71),
			}),
		}},
	})
	if err != nil {
		t.Fatalf("report resources: %v", err)
	}

	pool, err := svc.store.GetPoolByID(ctx, "pool-a")
	if err != nil {
		t.Fatalf("get pool: %v", err)
	}
	if pool.ResourcesReportedAt == nil || !pool.ResourcesReportedAt.Equal(reportedAt) {
		t.Fatalf("resourcesReportedAt = %v, want %v", pool.ResourcesReportedAt, reportedAt)
	}
	// The pool row carries the pool-wide half and deliberately not the
	// per-sandbox array, which lives on the sandbox rows.
	if !strings.Contains(string(pool.Resources), `"root":"/var/lib/discobox"`) {
		t.Errorf("pool resources missing pool-wide storage: %s", pool.Resources)
	}
	if strings.Contains(string(pool.Resources), "sandbox-a") {
		t.Errorf("pool resources duplicated the per-sandbox array: %s", pool.Resources)
	}

	sandbox, err := svc.store.GetSandbox(ctx, "project-1", "sandbox-a")
	if err != nil {
		t.Fatalf("get sandbox: %v", err)
	}
	resources := reportsOf(t, svc, "sandbox-a").Resources
	if resources.ObservedAt == nil || !resources.ObservedAt.Equal(observedAt) {
		t.Fatalf("resourcesObservedAt = %v, want the sandbox's own observation %v",
			resources.ObservedAt, observedAt)
	}
	if !strings.Contains(string(resources.Resources), `"vcpus":3.71`) {
		t.Errorf("sandbox resources missing its rate: %s", resources.Resources)
	}
	// Resource consumption is not evidence a person touched the sandbox: a
	// build burns CPU with nobody watching.
	if sandbox.LastActiveAt != nil {
		t.Errorf("lastActiveAt = %v, want nil (CPU use is not client activity)", sandbox.LastActiveAt)
	}
}

// The stored blobs must survive the API projection. Both schemas forbid
// additional properties, so a stored shape that does not match the contract
// fails the read rather than the write — which would surface as `pool get`
// breaking only once a pool had actually reported.
func TestReportedResourcesSurviveTheAPIProjection(t *testing.T) {
	svc, _ := newAgentServiceTestFixture(t)
	ctx := auth.WithPrincipal(context.Background(), auth.Principal{
		Type:   auth.PrincipalTypePool,
		PoolID: "pool-a",
	})
	reportedAt := time.Now().UTC().Truncate(time.Second)

	err := svc.ReportPoolResources(ctx, "pool-a", services.ReportPoolResourcesBody{
		Report: serverapi.PoolResourceReport{
			ReportedAt: reportedAt,
			CPU: serverapi.PoolCPUUsage{
				UsageUsec: 900_000_000, UserUsec: 700_000_000, SystemUsec: 200_000_000,
				Vcpus: serverapi.NewOptFloat64(8.1), CapacityVcpus: serverapi.NewOptFloat64(16),
			},
			Memory: serverapi.PoolMemoryUsage{CurrentBytes: 24 << 30},
			Storage: serverapi.PoolStorageUsage{
				Root:       "/var/lib/discobox",
				Filesystem: serverapi.PoolFilesystemUsage{TotalBytes: 500 << 30, UsedBytes: 120 << 30, FreeBytes: 380 << 30},
				// The walked half is stamped with its own schedule, because it
				// is deliberately older than the report that carries it.
				Walk: serverapi.NewOptPoolStorageWalk(serverapi.PoolStorageWalk{
					ObservedAt:      reportedAt.Add(-8 * time.Minute),
					DurationMillis:  11400,
					IntervalSeconds: 570,
					NextScanAt:      reportedAt.Add(90 * time.Second),
					CacheBytes:      41 << 30,
					BuildBytes:      9 << 30,
				}),
			},
			Snapshots: serverapi.NewOptPoolSnapshots(serverapi.PoolSnapshots{
				Held: []serverapi.PoolSnapshot{{Key: "k1", BuiltAt: reportedAt, Boxes: 1, Plan: serverapi.NewOptPoolSnapshotPlan(serverapi.PoolSnapshotPlan{Base: "sha256:base"})}},
				Building: []serverapi.PoolSnapshotBuild{{
					Key: "k3", Plan: serverapi.PoolSnapshotPlan{Base: "sha256:base"}, RequestedAt: reportedAt,
					Box: serverapi.NewOptString("snap-k3"),
					Progress: serverapi.NewOptPoolSnapshotProgress(serverapi.PoolSnapshotProgress{
						State:    "provisioning",
						Features: serverapi.NewOptPoolSnapshotProgressFeatures(serverapi.PoolSnapshotProgressFeatures{"docker": {State: "provisioning", Step: serverapi.NewOptString("install")}}),
					}),
				}},
				Failed: []serverapi.PoolSnapshotFailure{{Key: "k2", FailedAt: reportedAt, RetryAfter: reportedAt.Add(time.Hour), Error: serverapi.NewOptString("feature go failed")}},
			}),
		},
		Sandboxes: []serverapi.SandboxResourceConsumption{{
			SandboxId: "sandbox-a",
			CPU: serverapi.NewOptSandboxCPUConsumption(serverapi.SandboxCPUConsumption{
				UsageUsec: 8_204_113_000, Vcpus: serverapi.NewOptFloat64(3.71),
			}),
			Memory: serverapi.NewOptSandboxMemoryConsumption(serverapi.SandboxMemoryConsumption{
				CurrentBytes: 6 << 30, VirtualBytes: 12 << 30, ResidentBytes: 5 << 30,
			}),
		}},
	})
	if err != nil {
		t.Fatalf("report resources: %v", err)
	}

	poolModel, err := svc.store.GetPoolByID(ctx, "pool-a")
	if err != nil {
		t.Fatalf("get pool: %v", err)
	}
	apiPool, err := services.PoolToAPI(context.Background(), poolModel)
	if err != nil {
		t.Fatalf("project pool through the API schema: %v\nstored: %s", err, poolModel.Resources)
	}
	// The blob rides an open object so an unreadable one can never fail the
	// pool's own read; a consumer decodes it into the documented shape.
	report, ok := decodeOpaqueForTest[serverapi.PoolResourceReport](t, apiPool.Resources)
	if !ok {
		t.Fatal("pool.resources did not survive the projection")
	}
	if report.CPU.Vcpus.Or(0) != 8.1 {
		t.Errorf("pool vcpus = %v, want 8.1", report.CPU.Vcpus.Or(0))
	}
	if report.Storage.Filesystem.FreeBytes != 380<<30 {
		t.Errorf("pool filesystem = %+v", report.Storage.Filesystem)
	}
	walk, ok := report.Storage.Walk.Get()
	if !ok {
		t.Fatal("the walked attribution did not survive the projection")
	}
	if walk.CacheBytes != 41<<30 || walk.BuildBytes != 9<<30 {
		t.Errorf("walked totals = %+v", walk)
	}
	// Without the schedule a reader cannot tell a fresh figure from an hour-old
	// one, which is the whole basis for caching the sweep at all.
	if walk.DurationMillis != 11400 || walk.IntervalSeconds != 570 || walk.NextScanAt.IsZero() {
		t.Errorf("walk schedule = %+v", walk)
	}
	// The pool's snapshots are part of the report it stores whole
	// (ADR 26-11-17-316 §4).
	snapshots, ok := report.Snapshots.Get()
	if !ok || len(snapshots.Held) != 1 || snapshots.Held[0].Key != "k1" || len(snapshots.Failed) != 1 || snapshots.Failed[0].Error.Or("") != "feature go failed" {
		t.Errorf("snapshots = %+v (present=%v)", snapshots, ok)
	}
	// A build's box and progress ride with it (ADR 26-11-23-004 §2).
	if len(snapshots.Building) != 1 || snapshots.Building[0].Box.Or("") != "snap-k3" ||
		snapshots.Building[0].Progress.Value.Features.Value["docker"].Step.Or("") != "install" {
		t.Errorf("building = %+v", snapshots.Building)
	}

	sandboxModel, err := svc.store.GetSandbox(ctx, "project-1", "sandbox-a")
	if err != nil {
		t.Fatalf("get sandbox: %v", err)
	}
	apiSandbox, err := services.SandboxToAPI(context.Background(), sandboxModel, reportsOf(t, svc, "sandbox-a"), nil, services.SandboxUpgradeBasis{})
	if err != nil {
		t.Fatalf("project sandbox through the API schema: %v\nstored: %s", err, reportsOf(t, svc, "sandbox-a").Resources.Resources)
	}
	consumption, ok := decodeOpaqueForTest[serverapi.SandboxResourceConsumption](t, apiSandbox.Runtime.Resources)
	if !ok {
		t.Fatal("sandbox runtime.resources did not survive the projection")
	}
	cpu, ok := consumption.CPU.Get()
	if !ok || cpu.Vcpus.Or(0) != 3.71 {
		t.Errorf("sandbox cpu = %+v (present=%v)", cpu, ok)
	}
	memory, ok := consumption.Memory.Get()
	if !ok || memory.ResidentBytes != 5<<30 {
		t.Errorf("sandbox memory = %+v (present=%v)", memory, ok)
	}
}

// A blob this build cannot read must cost its own field, never the read of the
// resource carrying it — the failure a strictly-typed field caused in practice,
// where one stale pool row 500'd every pool listing.
func TestAPoolResourceBlobFromAnotherVersionDoesNotFailThePoolRead(t *testing.T) {
	svc, _ := newAgentServiceTestFixture(t)
	ctx := context.Background()
	// A shape no current schema describes, as an older or newer agent might
	// have written it.
	stale := model.RawJSON(`{"reportedAt":"2026-01-01T00:00:00Z","somethingElse":{"gone":1}}`)
	if err := svc.store.RecordPoolResources(ctx, "pool-a", stale, time.Now().UTC()); err != nil {
		t.Fatalf("record stale resources: %v", err)
	}

	poolModel, err := svc.store.GetPoolByID(ctx, "pool-a")
	if err != nil {
		t.Fatalf("get pool: %v", err)
	}
	apiPool, err := services.PoolToAPI(context.Background(), poolModel)
	if err != nil {
		t.Fatalf("an unreadable resource blob failed the whole pool read: %v", err)
	}
	if apiPool.ID != "pool-a" {
		t.Errorf("pool = %+v", apiPool)
	}
}

func decodeOpaqueForTest[T any, PT interface {
	*T
	UnmarshalJSON([]byte) error
}, O interface{ Get() (M, bool) }, M ~map[string]jx.Raw](t *testing.T, opt O) (T, bool) {
	t.Helper()
	var out T
	raw, present := opt.Get()
	if !present || len(raw) == 0 {
		return out, false
	}
	// Rebuilt with jx, not encoding/json: a jx.Raw is a bare []byte with no
	// MarshalJSON, so encoding/json would base64-encode each field.
	var encoder jx.Encoder
	encoder.ObjStart()
	for field, value := range raw {
		encoder.FieldStart(field)
		encoder.Raw(value)
	}
	encoder.ObjEnd()
	if err := PT(&out).UnmarshalJSON(encoder.Bytes()); err != nil {
		return out, false
	}
	return out, true
}

// A pool must not write accounting onto a sandbox it does not host, and one// A pool must not write accounting onto a sandbox it does not host, and one
// such entry must not discard every other sandbox's figures for this tick.
func TestReportPoolResourcesSkipsSandboxOutsidePool(t *testing.T) {
	svc, _ := newAgentServiceTestFixture(t)
	ctx := auth.WithPrincipal(context.Background(), auth.Principal{
		Type:   auth.PrincipalTypePool,
		PoolID: "pool-a",
	})

	err := svc.ReportPoolResources(ctx, "pool-a", services.ReportPoolResourcesBody{
		Report: serverapi.PoolResourceReport{ReportedAt: time.Now().UTC()},
		Sandboxes: []serverapi.SandboxResourceConsumption{
			{SandboxId: "sandbox-b"},
			{SandboxId: "sandbox-a"},
		},
	})
	if err != nil {
		t.Fatalf("report resources: %v", err)
	}

	foreign := reportsOf(t, svc, "sandbox-b").Resources
	if foreign.ObservedAt != nil {
		t.Errorf("pool-a wrote resources onto pool-b's sandbox: %v", foreign.ObservedAt)
	}
	if reportsOf(t, svc, "sandbox-a").Resources.ObservedAt == nil {
		t.Error("the owned sandbox was skipped along with the foreign one")
	}
}

// A sandbox that reported no counters has no observation time of its own, and
// must still be datable against the report that carried its disk usage.
func TestReportPoolResourcesDatesCounterlessSandboxByReportTime(t *testing.T) {
	svc, _ := newAgentServiceTestFixture(t)
	ctx := auth.WithPrincipal(context.Background(), auth.Principal{
		Type:   auth.PrincipalTypePool,
		PoolID: "pool-a",
	})
	reportedAt := time.Now().UTC().Truncate(time.Second)

	err := svc.ReportPoolResources(ctx, "pool-a", services.ReportPoolResourcesBody{
		Report:    serverapi.PoolResourceReport{ReportedAt: reportedAt},
		Sandboxes: []serverapi.SandboxResourceConsumption{{SandboxId: "sandbox-a"}},
	})
	if err != nil {
		t.Fatalf("report resources: %v", err)
	}

	resources := reportsOf(t, svc, "sandbox-a").Resources
	if resources.ObservedAt == nil || !resources.ObservedAt.Equal(reportedAt) {
		t.Fatalf("resourcesObservedAt = %v, want the report time %v", resources.ObservedAt, reportedAt)
	}
}

func TestReportPoolResourcesRequiresPoolPrincipal(t *testing.T) {
	svc, _ := newAgentServiceTestFixture(t)
	ctx := auth.WithPrincipal(context.Background(), auth.Principal{
		Type:   auth.PrincipalTypeUser,
		UserID: "user-1",
	})

	err := svc.ReportPoolResources(ctx, "pool-a", services.ReportPoolResourcesBody{})
	var statusErr interface{ StatusCode() int }
	if err == nil || !errors.As(err, &statusErr) || statusErr.StatusCode() != 403 {
		t.Fatalf("report resources = %v, want 403 forbidden", err)
	}
}

func decodeTestPublicKey(t *testing.T, text string) paseto.V4AsymmetricPublicKey {
	t.Helper()
	raw, err := base64.StdEncoding.DecodeString(text)
	if err != nil {
		t.Fatalf("decode public key: %v", err)
	}
	key, err := paseto.NewV4AsymmetricPublicKeyFromEd25519(ed25519.PublicKey(raw))
	if err != nil {
		t.Fatalf("load public key: %v", err)
	}
	return key
}

// reportedLastAccess is the newest client access the payload carries: the max
// of the sessions' lastAccessedAt, taken as observedAt when a client is
// attached at observation, and nil when the payload says nothing about access.
func TestReportedLastAccess(t *testing.T) {
	observed := time.Date(2026, 8, 13, 12, 0, 0, 0, time.UTC)
	access := observed.Add(-10 * time.Minute)
	older := observed.Add(-2 * time.Hour)

	sessions := func(body string) map[string]jx.Raw {
		return map[string]jx.Raw{"sessions": jx.Raw(body)}
	}

	if got := reportedLastAccess(map[string]jx.Raw{}, observed); got != nil {
		t.Fatalf("no sessions: %v, want nil", got)
	}
	if got := reportedLastAccess(sessions(`[]`), observed); got != nil {
		t.Fatalf("empty sessions: %v, want nil", got)
	}
	if got := reportedLastAccess(sessions(`[{"terminalId":"t1","primary":true,"state":"running","attacherCount":0,"execStatus":"running"}]`), observed); got != nil {
		t.Fatalf("never accessed: %v, want nil", got)
	}
	// The first entry carries "state"/"lastEvent", the fields an older
	// sandbox-agent reported and this server no longer declares. Rows like it
	// are already stored, and relayed payloads come from whatever agent
	// version a sandbox runs, so an unknown field must not void the whole
	// report.
	got := reportedLastAccess(sessions(
		`[{"terminalId":"t1","primary":true,"state":"running","lastEvent":"Stop","attacherCount":0,"execStatus":"running","lastAccessedAt":"`+older.Format(time.RFC3339)+`"},`+
			`{"terminalId":"t2","primary":false,"state":"running","attacherCount":0,"execStatus":"running","lastAccessedAt":"`+access.Format(time.RFC3339)+`"}]`), observed)
	if got == nil || !got.Equal(access) {
		t.Fatalf("max of session access = %v, want %v", got, access)
	}
	// A client attached at observation is access at observation.
	got = reportedLastAccess(sessions(
		`[{"terminalId":"t1","primary":true,"state":"running","attacherCount":1,"execStatus":"running","lastAccessedAt":"`+older.Format(time.RFC3339)+`"}]`), observed)
	if got == nil || !got.Equal(observed) {
		t.Fatalf("attached now = %v, want %v", got, observed)
	}
}

// A status report carries the sandbox's meta, and the report is how an edit
// made inside the sandbox reaches the recorded copy. A report without it — an
// agent that could not read its meta file, or one older than meta — leaves the
// copy alone rather than recording the description cleared and every tag
// removed (ADR 0136).
func TestReportSandboxAgentStatusRecordsMeta(t *testing.T) {
	svc, _ := newAgentServiceTestFixture(t)
	ctx := auth.WithPrincipal(context.Background(), auth.Principal{
		Type:   auth.PrincipalTypePool,
		PoolID: "pool-a",
	})
	observedAt := time.Now().UTC().Truncate(time.Second)
	report := func(at time.Time, status serverapi.SandboxAgentStatusEntryStatus) {
		t.Helper()
		err := svc.ReportSandboxAgentStatus(ctx, "pool-a", time.Time{}, services.ReportSandboxAgentStatusBody{
			Sandboxes: []serverapi.SandboxAgentStatusEntry{{SandboxId: "sandbox-a", Status: serverapi.NewOptSandboxAgentStatusEntryStatus(status), ObservedAt: at}},
		})
		if err != nil {
			t.Fatalf("report status: %v", err)
		}
	}
	recorded := func() (string, map[string]string) {
		t.Helper()
		got, err := svc.store.GetSandbox(ctx, "project-1", "sandbox-a")
		if err != nil {
			t.Fatalf("get sandbox: %v", err)
		}
		description := ""
		if got.Description != nil {
			description = *got.Description
		}
		return description, got.Tags
	}
	wantTags := map[string]string{"wip": "", "ticket": "ENG-12"}

	report(observedAt, serverapi.SandboxAgentStatusEntryStatus{"meta": jx.Raw(`{"description":"fix the reaper","tags":{"wip":"","ticket":"ENG-12"}}`)})
	if description, tags := recorded(); description != "fix the reaper" || !reflect.DeepEqual(tags, wantTags) {
		t.Fatalf("recorded %q %v", description, tags)
	}

	report(observedAt.Add(time.Second), serverapi.SandboxAgentStatusEntryStatus{"metaError": jx.Raw(`"the meta file is not valid"`)})
	report(observedAt.Add(2*time.Second), serverapi.SandboxAgentStatusEntryStatus{"meta": jx.Raw(`{"tags":{"bad key":""}}`)})
	if description, tags := recorded(); description != "fix the reaper" || !reflect.DeepEqual(tags, wantTags) {
		t.Fatalf("after reports carrying none, recorded %q %v; want the copy kept", description, tags)
	}

	// A meta naming a field this server does not know is not recorded, and
	// neither is a null one: each leaves the copy as it was.
	report(observedAt.Add(2*time.Second+time.Millisecond), serverapi.SandboxAgentStatusEntryStatus{"meta": jx.Raw(`{"title":"x"}`)})
	report(observedAt.Add(2*time.Second+2*time.Millisecond), serverapi.SandboxAgentStatusEntryStatus{"meta": jx.Raw(`null`)})
	if description, tags := recorded(); description != "fix the reaper" || !reflect.DeepEqual(tags, wantTags) {
		t.Fatalf("after a meta this server cannot read, recorded %q %v; want the copy kept", description, tags)
	}

	// Every field of a meta is optional (ADR 26-10-12-026 §1): one holding
	// only a name is the whole file, so the name is recorded and the
	// description and tags it leaves out are unset.
	report(observedAt.Add(3*time.Second), serverapi.SandboxAgentStatusEntryStatus{"meta": jx.Raw(`{"name":"Daily GH Check In"}`)})
	got, err := svc.store.GetSandbox(ctx, "project-1", "sandbox-a")
	if err != nil {
		t.Fatalf("get sandbox: %v", err)
	}
	if got.MetaName == nil || *got.MetaName != "Daily GH Check In" || got.Description != nil || len(got.Tags) != 0 {
		t.Fatalf("recorded name %v, description %v, tags %v; want only the name", got.MetaName, got.Description, got.Tags)
	}

	report(observedAt.Add(4*time.Second), serverapi.SandboxAgentStatusEntryStatus{"meta": jx.Raw(`{}`)})
	got, err = svc.store.GetSandbox(ctx, "project-1", "sandbox-a")
	if err != nil {
		t.Fatalf("get sandbox: %v", err)
	}
	if description, tags := recorded(); description != "" || len(tags) != 0 || got.MetaName != nil {
		t.Fatalf("recorded %q %v and name %v, want nothing once the sandbox reports nothing", description, tags, got.MetaName)
	}
}

// The held set bounds what a pool agent's volume reaper may collect
// (ADR 26-10-01-876), so every row on the pool is in it whatever its state: a
// failed sandbox waiting for its repair and an archived one held by intent both
// own their trees, and a sandbox on its way out owns its tree until the delete
// that removes it is confirmed. A sandbox on another pool is not this pool's to
// hold, and listing it would let a reaper's set grow wider than its tree.
func TestListPoolHeldSandboxesIsEveryRowOnThePool(t *testing.T) {
	svc, _ := newAgentServiceTestFixture(t)
	ctx := auth.WithPrincipal(context.Background(), auth.Principal{
		Type:   auth.PrincipalTypePool,
		PoolID: "pool-a",
	})
	for _, sb := range []model.Sandbox{
		{ID: "sandbox-failed", ResourceLifecycle: model.ResourceLifecycle{DesiredState: model.DesiredStatePresent, State: model.SandboxStateFailed}},
		{ID: "sandbox-archived", ResourceLifecycle: model.ResourceLifecycle{DesiredState: model.DesiredStateArchived, State: model.SandboxStateArchived}},
		{ID: "sandbox-deleting", ResourceLifecycle: model.ResourceLifecycle{DesiredState: model.DesiredStateDeleted, State: model.SandboxStateFailed}},
	} {
		sb.ProjectID, sb.PoolID, sb.CreatedByUserID, sb.Name = "project-1", "pool-a", "user-1", sb.ID
		if err := svc.store.CreateSandbox(context.Background(), &sb); err != nil {
			t.Fatalf("create %s: %v", sb.ID, err)
		}
	}

	ids, err := svc.ListPoolHeldSandboxes(ctx, "pool-a")
	if err != nil {
		t.Fatalf("list held sandboxes: %v", err)
	}
	got := map[string]bool{}
	for _, id := range ids {
		got[id] = true
	}
	want := []string{"sandbox-a", "sandbox-failed", "sandbox-archived", "sandbox-deleting"}
	if len(ids) != len(want) {
		t.Fatalf("held = %v, want exactly %v", ids, want)
	}
	for _, id := range want {
		if !got[id] {
			t.Fatalf("held = %v, missing %s", ids, id)
		}
	}
}

// Only the pool itself may ask: another pool's agent, or a user, is refused.
func TestListPoolHeldSandboxesRequiresThePoolsOwnPrincipal(t *testing.T) {
	svc, _ := newAgentServiceTestFixture(t)
	for _, principal := range []auth.Principal{
		{Type: auth.PrincipalTypePool, PoolID: "pool-b"},
		{Type: auth.PrincipalTypeUser, UserID: "user-1"},
	} {
		ctx := auth.WithPrincipal(context.Background(), principal)
		_, err := svc.ListPoolHeldSandboxes(ctx, "pool-a")
		var statusErr interface{ StatusCode() int }
		if err == nil || !errors.As(err, &statusErr) || statusErr.StatusCode() != 403 {
			t.Fatalf("%+v: list held sandboxes = %v, want 403 forbidden", principal, err)
		}
	}
}

// An agent's report that it now holds sentinels to grants, or no longer
// does, marks its pool's sandboxes' sentinel delivery in the transaction
// that records it, so they are sent again in the shape it takes; a report
// that changes nothing marks nothing (ADR 26-11-03-329 §3).
func TestAReportThatChangesWhatAnAgentTakesResendsItsSentinels(t *testing.T) {
	svc, _ := newAgentServiceTestFixture(t)
	recorded := svc.sandboxes.(*recordedDelivery)
	ctx := auth.WithPrincipal(context.Background(), auth.Principal{Type: auth.PrincipalTypePool, PoolID: "pool-a"})
	report := func(grants bool) {
		t.Helper()
		if _, err := svc.UpdatePoolStatus(ctx, "pool-a", services.UpdatePoolStatusBody{
			Ready: true, Schedulable: true, SentinelGrants: serverapi.NewOptBool(grants),
		}); err != nil {
			t.Fatalf("report: %v", err)
		}
	}
	report(false)
	if len(recorded.sentinels) != 0 {
		t.Fatalf("marked %v, want nothing for an agent that still takes route lists", recorded.sentinels)
	}
	report(true)
	report(true)
	if len(recorded.sentinels) != 1 || recorded.sentinels[0] != "project-1/pool-a" {
		t.Fatalf("marked %v, want pool-a's sentinels once, when its agent first declared grants", recorded.sentinels)
	}
	if pool, err := svc.store.GetPoolByID(context.Background(), "pool-a"); err != nil || !pool.SentinelGrants {
		t.Fatalf("pool = %+v, %v; want it recorded as holding grants", pool, err)
	}
	report(false)
	if len(recorded.sentinels) != 2 {
		t.Fatalf("marked %v, want them again when the agent is rolled back", recorded.sentinels)
	}
}

// An agent that now takes its sentinels' value generations is recorded as
// taking them, and sent its sandboxes' sentinels again with them (#1022).
func TestAReportThatAnAgentTakesGenerationsResendsItsSentinels(t *testing.T) {
	svc, _ := newAgentServiceTestFixture(t)
	recorded := svc.sandboxes.(*recordedDelivery)
	ctx := auth.WithPrincipal(context.Background(), auth.Principal{Type: auth.PrincipalTypePool, PoolID: "pool-a"})
	report := func(generations bool) {
		t.Helper()
		if _, err := svc.UpdatePoolStatus(ctx, "pool-a", services.UpdatePoolStatusBody{
			Ready: true, Schedulable: true, SentinelGrants: serverapi.NewOptBool(true), SentinelGenerations: serverapi.NewOptBool(generations),
		}); err != nil {
			t.Fatalf("report: %v", err)
		}
	}
	report(false)
	marked := len(recorded.sentinels)
	report(true)
	report(true)
	if len(recorded.sentinels) != marked+1 {
		t.Fatalf("marked %v, want pool-a's sentinels once more, when its agent first declared generations", recorded.sentinels)
	}
	if pool, err := svc.store.GetPoolByID(context.Background(), "pool-a"); err != nil || !pool.SentinelGenerations {
		t.Fatalf("pool = %+v, %v; want it recorded as taking generations", pool, err)
	}
}

// An agent that now takes a route's body block is recorded as taking it, and
// sent its sandboxes' sentinels again, its body routes with them (#1012).
func TestAReportThatAnAgentTakesBodyPlacesResendsItsSentinels(t *testing.T) {
	svc, _ := newAgentServiceTestFixture(t)
	recorded := svc.sandboxes.(*recordedDelivery)
	ctx := auth.WithPrincipal(context.Background(), auth.Principal{Type: auth.PrincipalTypePool, PoolID: "pool-a"})
	report := func(places bool) {
		t.Helper()
		if _, err := svc.UpdatePoolStatus(ctx, "pool-a", services.UpdatePoolStatusBody{
			Ready: true, Schedulable: true, SentinelGrants: serverapi.NewOptBool(true), SentinelGenerations: serverapi.NewOptBool(true),
			SentinelBodyPlaces: serverapi.NewOptBool(places),
		}); err != nil {
			t.Fatalf("report: %v", err)
		}
	}
	report(false)
	marked := len(recorded.sentinels)
	report(true)
	report(true)
	if len(recorded.sentinels) != marked+1 {
		t.Fatalf("marked %v, want pool-a's sentinels once more, when its agent first declared body places", recorded.sentinels)
	}
	if pool, err := svc.store.GetPoolByID(context.Background(), "pool-a"); err != nil || !pool.SentinelBodyPlaces {
		t.Fatalf("pool = %+v, %v; want it recorded as taking body places", pool, err)
	}
}

// An agent's declaration that it takes a git source's default branch is
// recorded from every report, both ways, and resends no sentinels: it is
// read when a sandbox is created (#245).
func TestAReportRecordsWhetherAnAgentTakesASourcesDefaultBranch(t *testing.T) {
	svc, _ := newAgentServiceTestFixture(t)
	recorded := svc.sandboxes.(*recordedDelivery)
	ctx := auth.WithPrincipal(context.Background(), auth.Principal{Type: auth.PrincipalTypePool, PoolID: "pool-a"})
	report := func(takes bool) {
		t.Helper()
		if _, err := svc.UpdatePoolStatus(ctx, "pool-a", services.UpdatePoolStatusBody{
			Ready: true, Schedulable: true, SentinelGrants: serverapi.NewOptBool(true), SentinelGenerations: serverapi.NewOptBool(true),
			SentinelBodyPlaces: serverapi.NewOptBool(true), SourceDefaultBranch: serverapi.NewOptBool(takes),
		}); err != nil {
			t.Fatalf("report: %v", err)
		}
	}
	report(false)
	marked := len(recorded.sentinels)
	for _, takes := range []bool{true, false} {
		report(takes)
		if pool, err := svc.store.GetPoolByID(context.Background(), "pool-a"); err != nil || pool.SourceDefaultBranch != takes {
			t.Fatalf("pool = %+v, %v; want it recorded as taking a default branch: %v", pool, err, takes)
		}
	}
	if len(recorded.sentinels) != marked {
		t.Fatalf("marked %v, want no sentinels sent again for a source declaration", recorded.sentinels)
	}
}

// An agent that now takes a route's WebSocket block is recorded as taking
// it, and sent its sandboxes' sentinels again, its WebSocket routes with
// them.
func TestAReportThatAnAgentTakesWebSocketPlacesResendsItsSentinels(t *testing.T) {
	svc, _ := newAgentServiceTestFixture(t)
	recorded := svc.sandboxes.(*recordedDelivery)
	ctx := auth.WithPrincipal(context.Background(), auth.Principal{Type: auth.PrincipalTypePool, PoolID: "pool-a"})
	report := func(ws bool) {
		t.Helper()
		if _, err := svc.UpdatePoolStatus(ctx, "pool-a", services.UpdatePoolStatusBody{
			Ready: true, Schedulable: true, SentinelGrants: serverapi.NewOptBool(true), SentinelGenerations: serverapi.NewOptBool(true),
			SentinelBodyPlaces: serverapi.NewOptBool(true), SentinelWebSocket: serverapi.NewOptBool(ws),
		}); err != nil {
			t.Fatalf("report: %v", err)
		}
	}
	report(false)
	marked := len(recorded.sentinels)
	report(true)
	report(true)
	if len(recorded.sentinels) != marked+1 {
		t.Fatalf("marked %v, want pool-a's sentinels once more, when its agent first declared WebSocket places", recorded.sentinels)
	}
	if pool, err := svc.store.GetPoolByID(context.Background(), "pool-a"); err != nil || !pool.SentinelWebSocket {
		t.Fatalf("pool = %+v, %v; want it recorded as taking WebSocket places", pool, err)
	}
}

// An agent that now takes a body block's form places is recorded as taking
// them, and sent its sandboxes' sentinels again, its form places with them
// (#1577).
func TestAReportThatAnAgentTakesFormPlacesResendsItsSentinels(t *testing.T) {
	svc, _ := newAgentServiceTestFixture(t)
	recorded := svc.sandboxes.(*recordedDelivery)
	ctx := auth.WithPrincipal(context.Background(), auth.Principal{Type: auth.PrincipalTypePool, PoolID: "pool-a"})
	report := func(form bool) {
		t.Helper()
		if _, err := svc.UpdatePoolStatus(ctx, "pool-a", services.UpdatePoolStatusBody{
			Ready: true, Schedulable: true, SentinelGrants: serverapi.NewOptBool(true), SentinelGenerations: serverapi.NewOptBool(true),
			SentinelBodyPlaces: serverapi.NewOptBool(true), SentinelWebSocket: serverapi.NewOptBool(true), SentinelFormPlaces: serverapi.NewOptBool(form),
		}); err != nil {
			t.Fatalf("report: %v", err)
		}
	}
	report(false)
	marked := len(recorded.sentinels)
	report(true)
	report(true)
	if len(recorded.sentinels) != marked+1 {
		t.Fatalf("marked %v, want pool-a's sentinels once more, when its agent first declared form places", recorded.sentinels)
	}
	if pool, err := svc.store.GetPoolByID(context.Background(), "pool-a"); err != nil || !pool.SentinelFormPlaces {
		t.Fatalf("pool = %+v, %v; want it recorded as taking form places", pool, err)
	}
}

// Whether an agent takes a wake's time on a wake's start is recorded from
// every report, so one rolled back to an agent from before it is sent the
// start without it again (ADR 26-12-05-903 §1).
func TestAReportRecordsWhetherTheAgentTakesWakeStarts(t *testing.T) {
	svc, _ := newAgentServiceTestFixture(t)
	ctx := auth.WithPrincipal(context.Background(), auth.Principal{Type: auth.PrincipalTypePool, PoolID: "pool-a"})
	for _, takes := range []bool{true, false} {
		body := services.UpdatePoolStatusBody{Ready: true, Schedulable: true}
		if takes {
			body.WakeStarts = serverapi.NewOptBool(true)
		}
		if _, err := svc.UpdatePoolStatus(ctx, "pool-a", body); err != nil {
			t.Fatalf("report: %v", err)
		}
		if pool, err := svc.store.GetPoolByID(context.Background(), "pool-a"); err != nil || pool.WakeStarts != takes {
			t.Fatalf("pool = %+v, %v; want WakeStarts %v", pool, err, takes)
		}
	}
}

// An agent that now takes grant marks is recorded as taking them, and sent
// its sandboxes' sentinels again, marked (ADR 26-12-04-514 §2).
func TestAReportThatAnAgentTakesGrantMarksResendsItsSentinels(t *testing.T) {
	svc, _ := newAgentServiceTestFixture(t)
	recorded := svc.sandboxes.(*recordedDelivery)
	ctx := auth.WithPrincipal(context.Background(), auth.Principal{Type: auth.PrincipalTypePool, PoolID: "pool-a"})
	report := func(marks bool) {
		t.Helper()
		if _, err := svc.UpdatePoolStatus(ctx, "pool-a", services.UpdatePoolStatusBody{
			Ready: true, Schedulable: true, SentinelGrants: serverapi.NewOptBool(true), SentinelGenerations: serverapi.NewOptBool(true),
			SentinelBodyPlaces: serverapi.NewOptBool(true), SentinelWebSocket: serverapi.NewOptBool(true), SentinelFormPlaces: serverapi.NewOptBool(true),
			SentinelGrantMarks: serverapi.NewOptBool(marks),
		}); err != nil {
			t.Fatalf("report: %v", err)
		}
	}
	report(false)
	marked := len(recorded.sentinels)
	report(true)
	report(true)
	if len(recorded.sentinels) != marked+1 {
		t.Fatalf("marked %v, want pool-a's sentinels once more, when its agent first declared grant marks", recorded.sentinels)
	}
	if pool, err := svc.store.GetPoolByID(context.Background(), "pool-a"); err != nil || !pool.SentinelGrantMarks {
		t.Fatalf("pool = %+v, %v; want it recorded as taking grant marks", pool, err)
	}
}

// An agent that now matches methods strictly is recorded as doing so, and sent
// its sandboxes' sentinels again with the POST routes it was held back from;
// one rolled back is recorded as not, and sent them again without (ADR
// 26-12-08-015).
func TestAReportOfStrictMethodsResendsItsSentinels(t *testing.T) {
	svc, _ := newAgentServiceTestFixture(t)
	recorded := svc.sandboxes.(*recordedDelivery)
	ctx := auth.WithPrincipal(context.Background(), auth.Principal{Type: auth.PrincipalTypePool, PoolID: "pool-a"})
	report := func(strict bool) {
		t.Helper()
		if _, err := svc.UpdatePoolStatus(ctx, "pool-a", services.UpdatePoolStatusBody{
			Ready: true, Schedulable: true, SentinelGrants: serverapi.NewOptBool(true), SentinelGenerations: serverapi.NewOptBool(true),
			SentinelBodyPlaces: serverapi.NewOptBool(true), SentinelWebSocket: serverapi.NewOptBool(true), SentinelFormPlaces: serverapi.NewOptBool(true),
			SentinelGrantMarks: serverapi.NewOptBool(true), SentinelStrictMethods: serverapi.NewOptBool(strict),
		}); err != nil {
			t.Fatalf("report: %v", err)
		}
		if pool, err := svc.store.GetPoolByID(context.Background(), "pool-a"); err != nil || pool.SentinelStrictMethods != strict {
			t.Fatalf("pool = %+v, %v; want SentinelStrictMethods %v", pool, err, strict)
		}
	}
	report(false)
	marked := len(recorded.sentinels)
	report(true)
	report(true)
	if len(recorded.sentinels) != marked+1 {
		t.Fatalf("marked %v, want pool-a's sentinels once more, when its agent first declared strict methods", recorded.sentinels)
	}
	report(false)
	if len(recorded.sentinels) != marked+2 {
		t.Fatalf("marked %v, want pool-a's sentinels once more, when its agent was rolled back", recorded.sentinels)
	}
}

// An agent that now takes SSH identities and a route's ssh block is recorded
// as taking them, and sent its sandboxes' sentinels again, with them (ADR
// 26-12-12-398 §§4-5): an agent upgraded in place over running sandboxes is
// otherwise sent none until some other change pushes.
func TestAReportThatAnAgentTakesSSHResendsItsSentinels(t *testing.T) {
	svc, _ := newAgentServiceTestFixture(t)
	recorded := svc.sandboxes.(*recordedDelivery)
	ctx := auth.WithPrincipal(context.Background(), auth.Principal{Type: auth.PrincipalTypePool, PoolID: "pool-a"})
	report := func(ssh bool) {
		t.Helper()
		if _, err := svc.UpdatePoolStatus(ctx, "pool-a", services.UpdatePoolStatusBody{
			Ready: true, Schedulable: true, SentinelGrants: serverapi.NewOptBool(true), SentinelGenerations: serverapi.NewOptBool(true),
			SentinelBodyPlaces: serverapi.NewOptBool(true), SentinelWebSocket: serverapi.NewOptBool(true), SentinelFormPlaces: serverapi.NewOptBool(true),
			SourceSSH: serverapi.NewOptBool(true), SentinelSSH: serverapi.NewOptBool(ssh),
		}); err != nil {
			t.Fatalf("report: %v", err)
		}
	}
	report(false)
	marked := len(recorded.sentinels)
	report(true)
	report(true)
	if len(recorded.sentinels) != marked+1 {
		t.Fatalf("marked %v, want pool-a's sentinels once more, when its agent first declared SSH", recorded.sentinels)
	}
	if pool, err := svc.store.GetPoolByID(context.Background(), "pool-a"); err != nil || !pool.SentinelSSH || !pool.SourceSSH {
		t.Fatalf("pool = %+v, %v; want it recorded as taking SSH", pool, err)
	}
}

// A ready report the agent marks as its process's first is told to the
// upgrade watch, at the time the report was stored with; a heartbeat, and a
// first report that is not ready, are not (ADR 26-11-15-602 §2).
func TestAReadyFirstReportIsToldToTheUpgradeWatch(t *testing.T) {
	svc, _ := newAgentServiceTestFixture(t)
	ctx := auth.WithPrincipal(context.Background(), auth.Principal{Type: auth.PrincipalTypePool, PoolID: "pool-a"})
	watch := svc.pools.Upgrades()
	report := func(first, ready bool) *model.Pool {
		t.Helper()
		body := services.UpdatePoolStatusBody{Ready: ready, Schedulable: ready}
		if first {
			body.FirstReport = serverapi.NewOptBool(true)
		}
		pool, err := svc.UpdatePoolStatus(ctx, "pool-a", body)
		if err != nil {
			t.Fatalf("report: %v", err)
		}
		return pool
	}
	told := func() time.Time {
		watch.mu.Lock()
		defer watch.mu.Unlock()
		return watch.firstReport["pool-a"]
	}

	report(false, true)
	report(true, false)
	if at := told(); !at.IsZero() {
		t.Fatalf("a heartbeat or a first report not ready was told as a first report, at %v", at)
	}
	pool := report(true, true)
	if at := told(); !at.Equal(*pool.StatusReportedAt) {
		t.Fatalf("a ready first report was told at %v; want the time it was stored with, %v", at, *pool.StatusReportedAt)
	}
	report(false, true)
	if at := told(); !at.Equal(*pool.StatusReportedAt) {
		t.Fatalf("a heartbeat moved the first report to %v", at)
	}
}

func TestStartAuthorizationUsesCurrentEpochAndPoolOwnership(t *testing.T) {
	svc, _ := newAgentServiceTestFixture(t)
	principal := auth.Principal{Type: auth.PrincipalTypePool, PoolID: "pool-a"}
	ctx := auth.WithPrincipal(context.Background(), principal)
	sb, err := svc.store.GetSandbox(ctx, "project-1", "sandbox-a")
	if err != nil {
		t.Fatal(err)
	}
	if err := svc.AuthorizePoolSandboxStart(ctx, "pool-a", sb.ID, sb.WakeEpoch); err != nil {
		t.Fatal(err)
	}
	// Whole-row saves must not put back a superseded token.
	if err := svc.store.Transaction(ctx, func(st *store.Store, tx *gorm.DB) error {
		_, err := st.CancelSandboxWakeTx(ctx, tx, "project-1", sb.ID, nil)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if err := svc.store.UpdateSandbox(ctx, sb); err != nil {
		t.Fatal(err)
	}
	if err := svc.AuthorizePoolSandboxStart(ctx, "pool-a", sb.ID, sb.WakeEpoch); err == nil {
		t.Fatal("stale start authorized")
	}
	if err := svc.AuthorizePoolSandboxStart(ctx, "pool-b", sb.ID, sb.WakeEpoch); err == nil {
		t.Fatal("another pool authorized")
	}
	if err := svc.AuthorizePoolSandboxStart(auth.WithPrincipal(ctx, auth.Principal{Type: auth.PrincipalTypeUser, UserID: "user-1"}), "pool-a", sb.ID, sb.WakeEpoch); err == nil {
		t.Fatal("user authorized as a pool")
	}
}

// Every report hands the sandbox service the pool as the report found it and
// as it left it, in the transaction that records it: the turn from one to the
// other is what sends the wakes that fell due while the server or the pool
// was down (ADR 26-11-15-829 §2), and the sandbox service judges it.
func TestAPoolReportHandsOnItsReadinessForDueWakes(t *testing.T) {
	svc, _ := newAgentServiceTestFixture(t)
	recorded := svc.sandboxes.(*recordedDelivery)
	ctx := auth.WithPrincipal(context.Background(), auth.Principal{Type: auth.PrincipalTypePool, PoolID: "pool-a"})
	for range 2 {
		if _, err := svc.UpdatePoolStatus(ctx, "pool-a", services.UpdatePoolStatusBody{Ready: true, Schedulable: true}); err != nil {
			t.Fatalf("report: %v", err)
		}
	}
	want := []string{"project-1/pool-a pending,ready=false -> pending,ready=true", "project-1/pool-a pending,ready=true -> pending,ready=true"}
	if strings.Join(recorded.wakes, ",") != strings.Join(want, ",") {
		t.Fatalf("handed %v, want %v", recorded.wakes, want)
	}
}

// An agent's declaration that it takes a pool-sync's list age is recorded
// from every report, both ways, and resends no sentinels: it is read on each
// pool-sync (#1643).
func TestAReportRecordsWhetherAnAgentTakesAPoolSyncsListAge(t *testing.T) {
	svc, _ := newAgentServiceTestFixture(t)
	recorded := svc.sandboxes.(*recordedDelivery)
	ctx := auth.WithPrincipal(context.Background(), auth.Principal{Type: auth.PrincipalTypePool, PoolID: "pool-a"})
	report := func(takes bool) {
		t.Helper()
		if _, err := svc.UpdatePoolStatus(ctx, "pool-a", services.UpdatePoolStatusBody{
			Ready: true, Schedulable: true, SentinelGrants: serverapi.NewOptBool(true), SentinelGenerations: serverapi.NewOptBool(true),
			SentinelBodyPlaces: serverapi.NewOptBool(true), PoolSyncListAge: serverapi.NewOptBool(takes),
		}); err != nil {
			t.Fatalf("report: %v", err)
		}
	}
	report(false)
	marked := len(recorded.sentinels)
	for _, takes := range []bool{true, false} {
		report(takes)
		if pool, err := svc.store.GetPoolByID(context.Background(), "pool-a"); err != nil || pool.PoolSyncListAge != takes {
			t.Fatalf("pool = %+v, %v; want it recorded as taking a list age: %v", pool, err, takes)
		}
	}
	if len(recorded.sentinels) != marked {
		t.Fatalf("marked %v, want no sentinels sent again for a pool-sync declaration", recorded.sentinels)
	}
}

// A report that newly carries the pool's edge refusing its sandboxes'
// credential marks the pool for a reconcile, which places a new one; the same
// refusal reported again marks nothing more, and a refusal of the credential
// placed in its stead does (ADR 26-12-01-339 §4).
func TestAReportOfANewSandboxEdgeRefusalReconcilesThePool(t *testing.T) {
	ctx := context.Background()
	db, err := database.New(database.Config{DSN: ":memory:"})
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := db.Migrate(ctx); err != nil {
		t.Fatalf("migrate db: %v", err)
	}
	appStore := store.New(db.Write, db.Read)
	engine, err := reconcile.New(db.Write, reconcile.Options{SingleNode: true})
	if err != nil {
		t.Fatalf("create reconcile engine: %v", err)
	}
	if err := appStore.UpsertProject(ctx, &model.Project{ID: "project-1", OwnerUserID: "user-1", Name: "project-1"}); err != nil {
		t.Fatalf("create project: %v", err)
	}
	if err := appStore.CreateSandboxProviderInstance(ctx, &model.SandboxProviderInstance{ID: "provider-1", ProjectID: "project-1", Type: "archil", Name: "provider-1"}); err != nil {
		t.Fatalf("create provider: %v", err)
	}
	if err := appStore.CreatePool(ctx, &model.Pool{ID: "pool-1", ProjectID: "project-1", State: model.PoolStateActive, PoolManifest: model.PoolManifest{Name: "pool-1", ProviderInstanceID: "provider-1"}}); err != nil {
		t.Fatalf("create pool: %v", err)
	}
	svc := NewService(appStore, nil, NewControlPlane(appStore, nil, engine), &recordedDelivery{}, sandbox.EndpointPolicy{})
	principal := auth.WithPrincipal(ctx, auth.Principal{Type: auth.PrincipalTypePool, PoolID: "pool-1"})

	marks := 0
	report := func(edge string) int {
		t.Helper()
		if _, err := svc.UpdatePoolStatus(principal, "pool-1", services.UpdatePoolStatusBody{
			Ready: true, Schedulable: true, Conditions: jx.Raw(`{"agent":{"status":"ready"}` + edge + `}`),
		}); err != nil {
			t.Fatalf("report: %v", err)
		}
		dirty, err := engine.ListDirty(ctx, PoolResourceType)
		if err != nil {
			t.Fatalf("list dirty: %v", err)
		}
		marked := len(dirty) > 0
		for _, row := range dirty {
			if err := db.Write.Exec("DELETE FROM reconcile_dirty WHERE resource_type = ? AND resource_id = ?", row.ResourceType, row.ResourceID).Error; err != nil {
				t.Fatalf("clear dirty: %v", err)
			}
		}
		if marked {
			marks++
		}
		return marks
	}
	accepted := `,"sandboxEdge":{"status":"accepted","expires":"2026-12-02T12:00:00Z"}`
	refused := `,"sandboxEdge":{"status":"refused","expires":"2026-12-02T12:00:00Z","since":"2026-12-01T12:00:00Z"}`
	refusedAgain := `,"sandboxEdge":{"status":"refused","expires":"2026-12-02T13:00:00Z","since":"2026-12-01T12:02:00Z"}`
	for _, step := range []struct {
		edge  string
		marks int
	}{
		{"", 0},
		{accepted, 0},
		{refused, 1},
		{refused, 1},
		{refusedAgain, 2},
		{accepted, 2},
		{refused, 3},
	} {
		if got := report(step.edge); got != step.marks {
			t.Fatalf("after reporting %q the pool was marked %d times, want %d", step.edge, got, step.marks)
		}
	}
}

// An agent that takes routes with a Git block is recorded as doing so, and
// sent its sandboxes' sentinels again with the routes it was held back from.
func TestAReportOfGitRoutesResendsItsSentinels(t *testing.T) {
	svc, _ := newAgentServiceTestFixture(t)
	recorded := svc.sandboxes.(*recordedDelivery)
	ctx := auth.WithPrincipal(context.Background(), auth.Principal{Type: auth.PrincipalTypePool, PoolID: "pool-a"})
	report := func(git bool) {
		t.Helper()
		if _, err := svc.UpdatePoolStatus(ctx, "pool-a", services.UpdatePoolStatusBody{
			Ready: true, Schedulable: true, SentinelGrants: serverapi.NewOptBool(true), SentinelGenerations: serverapi.NewOptBool(true),
			SentinelBodyPlaces: serverapi.NewOptBool(true), SentinelWebSocket: serverapi.NewOptBool(true), SentinelFormPlaces: serverapi.NewOptBool(true),
			SentinelGrantMarks: serverapi.NewOptBool(true), SentinelStrictMethods: serverapi.NewOptBool(true), SentinelGit: serverapi.NewOptBool(git),
		}); err != nil {
			t.Fatalf("report: %v", err)
		}
		if pool, err := svc.store.GetPoolByID(context.Background(), "pool-a"); err != nil || pool.SentinelGit != git {
			t.Fatalf("pool = %+v, %v; want SentinelGit %v", pool, err, git)
		}
	}
	report(false)
	marked := len(recorded.sentinels)
	report(true)
	report(true)
	if len(recorded.sentinels) != marked+1 {
		t.Fatalf("marked %v, want pool-a's sentinels once more, when its agent first declared Git routes", recorded.sentinels)
	}
}
