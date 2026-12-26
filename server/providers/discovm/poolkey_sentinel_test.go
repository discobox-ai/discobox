package discovm

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/discobox-ai/vm/pkg/engine"
	"github.com/discobox-ai/vm/pkg/machine"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/discobox-ai/discobox/pool-agent/bundle"
	"github.com/discobox-ai/discobox/pool-agent/proxyagent"
	"github.com/discobox-ai/discobox/server/internal/model"
	sandbox "github.com/discobox-ai/discobox/server/internal/sandbox"
	"github.com/discobox-ai/discobox/server/providers/poolruntime"
)

// archilControlPlane is the host archil sends its key to in aws-us-east-1.
const archilControlPlane = "control.green.us-east-1.aws.prod.archil.com"

// asArchil makes the fake pool's driver one that neither authenticates as its
// machine nor issues keys, and sends its key where archil does: its pools
// hold a sentinel for the provider's key (ADR 26-11-11-080 §9).
func asArchil(t *testing.T, r *Runtime, driver *poolTestDriver, providerKey string) *poolMachine {
	t.Helper()
	host := r.host.(*poolMachine)
	driver.name, driver.keysNone, driver.noPorts = "archil", true, true
	host.driverConfig = json.RawMessage(`{"region":"aws-us-east-1"}`)
	sends, err := proxyagent.DriverKeySends("archil", host.driverConfig, providerKey)
	if err != nil {
		t.Fatal(err)
	}
	host.keys.sends, host.keys.providerKey = sends, providerKey
	return host
}

// A pool on a driver that neither authenticates a machine as itself nor
// issues keys, and declares where it sends its key (archil), is made: its
// machine's key file holds a sentinel shaped as the driver's key, never the
// provider's key; nothing is issued; its record and its host credential say
// sentinel; its bootstrap tells the agent so; and the same sentinel is kept
// at every reconcile. The pool's proxy is answered for that sentinel alone,
// at a host the driver sends its key to, with the provider's key as the
// driver would send it there.
func TestFakePoolMachineHoldsASentinelForTheDriversKey(t *testing.T) {
	r, driver := newFakePool(t, "")
	ctx := context.Background()
	pool := &model.Pool{ID: "pool-sentinel", ProjectID: "project-1"}
	t.Cleanup(func() { _ = r.RemovePool(context.Background(), nil, nil, pool) })
	asArchil(t, r, driver, "key-THEPROVIDERSOWN")

	if err := r.EnsurePool(ctx, nil, nil, pool, newTestMaker(), nil); err != nil {
		t.Fatalf("EnsurePool() on an archil pool = %v, want it made", err)
	}
	if len(driver.created) != 1 {
		t.Fatalf("made %d machines, want the pool's", len(driver.created))
	}
	key := guestKey(t, r, pool)
	record := recordOf(t, pool).Key
	if key.Driver != "archil" || !strings.HasPrefix(key.Secret, "key-") || len(key.Secret) < 20 || strings.Contains(key.Secret, "THEPROVIDERSOWN") {
		t.Fatalf("the machine's key file = %+v, want a sentinel shaped as an archil key", key)
	}
	if record == nil || record.Sentinel != key.Secret || record.Issued || record.InMachine {
		t.Fatalf("record %+v, want the sentinel placed", record)
	}
	if credential := pool.HostCredential; credential == nil || credential.Key != model.PoolHostKeySentinel {
		t.Fatalf("host credential = %+v, want sentinel", credential)
	}
	if bootstrap := driver.applied[len(driver.applied)-1]; !bootstrap.KeySentinel {
		t.Fatalf("bootstrap = %+v, want it to say the key file holds a sentinel", bootstrap)
	}
	if err := r.EnsurePool(ctx, nil, nil, pool, newTestMaker(), nil); err != nil {
		t.Fatal(err)
	}
	if again := guestKey(t, r, pool); again.Secret != key.Secret || recordOf(t, pool).Key.Sentinel != key.Secret {
		t.Fatalf("the sentinel moved from %q to %q at a reconcile", key.Secret, again.Secret)
	}
	// A record lost takes the sentinel the machine holds, which its running
	// agent registered with its proxy, rather than placing another.
	host := r.host.(*poolMachine)
	if record, err := host.keys.ensure(ctx, pool, poolGuest(t, r, pool), nil, waySentinel); err != nil || record == nil || record.Sentinel != key.Secret {
		t.Fatalf("ensure() with the record lost = %+v, %v; want the sentinel the machine holds", record, err)
	}
	if again := guestKey(t, r, pool); again.Secret != key.Secret {
		t.Fatalf("a record lost placed %q over the sentinel %q", again.Secret, key.Secret)
	}
	// A key this server did not place is no sentinel, whatever its shape: a
	// real one is replaced, never kept on the disk as one.
	for _, file := range []string{
		`{"driver":"archil","secret":"` + key.Secret + `"}`,
		`{"driver":"archil","name":"discobox-sentinel","secret":"key-AREALKEYOFANOTHERSHAPE0123456789"}`,
	} {
		if err := poolruntime.PlaceBoxFiles(ctx, poolGuest(t, r, pool), poolruntime.BoxFile{Path: bundle.ProvisioningKeyFile, Data: []byte(file)}); err != nil {
			t.Fatal(err)
		}
		record, err := host.keys.ensure(ctx, pool, poolGuest(t, r, pool), nil, waySentinel)
		if err != nil || record == nil || record.Sentinel == "" || strings.Contains(file, record.Sentinel) {
			t.Fatalf("ensure() over %s = %+v, %v; want a new sentinel placed", file, record, err)
		}
		if placed := guestKey(t, r, pool); placed.Secret != record.Sentinel || placed.Name != proxyagent.EngineSentinelKeyName {
			t.Fatalf("the key file holds %+v, want the new sentinel, named as one", placed)
		}
	}

	// Through the provider the server's factory wraps the runtime in.
	provider := poolruntime.New(r, Definition("archil"), nil, nil, nil, nil)
	value, err := provider.ResolveDriverKey(ctx, nil, pool, key.Secret, archilControlPlane)
	if err != nil || value != "key-THEPROVIDERSOWN" {
		t.Fatalf("ResolveDriverKey() = %q, %v; want the provider's key", value, err)
	}
	for _, tc := range []struct{ name, sentinel, host string }{
		{"another sentinel", "key-" + strings.Repeat("x", 32), archilControlPlane},
		{"another host", key.Secret, "api.example.com"},
		{"no sentinel", "", archilControlPlane},
	} {
		if value, err := provider.ResolveDriverKey(ctx, nil, pool, tc.sentinel, tc.host); !errors.Is(err, sandbox.ErrDriverKeyRefused) || value != "" {
			t.Errorf("%s: ResolveDriverKey() = %q, %v; want it refused", tc.name, value, err)
		}
	}
}

// The pool's proxy asks for its engine's key while the pass that placed the
// sentinel is still running: the pass starts the agent, which calls its
// driver at once, and the server answers by the pool's row. So the sentinel's
// record is on the row before the box's agent runs, and the row as it stands
// then is answered, not refused: a refusal leaves the sentinel in place, the
// driver's service refuses it, and the proxy holds that refusal past the pool
// turning active (#1586). A pass that places nothing new saves nothing.
func TestFakePoolMachineSentinelIsSavedBeforeItsAgentRuns(t *testing.T) {
	r, driver := newFakePool(t, "")
	ctx := context.Background()
	pool := &model.Pool{ID: "pool-sentinel-early", ProjectID: "project-1"}
	t.Cleanup(func() { _ = r.RemovePool(context.Background(), nil, nil, pool) })
	asArchil(t, r, driver, "key-THEPROVIDERSOWN")

	maker := newTestMaker()
	if err := r.EnsurePool(ctx, nil, nil, pool, maker, nil); err != nil {
		t.Fatalf("EnsurePool() on an archil pool = %v, want it made", err)
	}
	sentinel := guestKey(t, r, pool).Secret
	if len(maker.enrolled) == 0 {
		t.Fatal("the pool's box was never enrolled")
	}
	// The row as the server stores it while the pass runs on.
	row := model.Pool{ID: pool.ID, ProjectID: pool.ProjectID, RuntimeState: maker.rowAtEnroll.RuntimeState, HostCredential: maker.rowAtEnroll.HostCredential}
	if credential := row.HostCredential; credential == nil || credential.Key != model.PoolHostKeySentinel {
		t.Fatalf("host credential saved before the agent ran = %+v, want sentinel", credential)
	}
	provider := poolruntime.New(r, Definition("archil"), nil, nil, nil, nil)
	value, err := provider.ResolveDriverKey(ctx, nil, &row, sentinel, archilControlPlane)
	if err != nil || value != "key-THEPROVIDERSOWN" {
		t.Fatalf("ResolveDriverKey() by the row before the pass settled = %q, %v; want the provider's key", value, err)
	}

	again := newTestMaker()
	if err := r.EnsurePool(ctx, nil, nil, pool, again, nil); err != nil {
		t.Fatal(err)
	}
	if again.row.RuntimeState != nil {
		t.Fatalf("a pass that placed nothing saved %s on the pool's row", again.row.RuntimeState)
	}
}

// A provider key an older server placed on such a pool's machine is replaced
// by the sentinel: the file holds the sentinel, and the record says so.
func TestFakePoolMachineSentinelReplacesTheProvidersKeyAnOlderServerPlaced(t *testing.T) {
	r, driver := newFakePool(t, "")
	ctx := context.Background()
	pool := &model.Pool{ID: "pool-sentinel-old", ProjectID: "project-1"}
	t.Cleanup(func() { _ = r.RemovePool(context.Background(), nil, nil, pool) })
	host := asArchil(t, r, driver, "key-THEPROVIDERSOWN")
	if err := r.EnsurePool(ctx, nil, nil, pool, newTestMaker(), nil); err != nil {
		t.Fatal(err)
	}
	guest := poolGuest(t, r, pool)
	if err := poolruntime.PlaceBoxFiles(ctx, guest, poolruntime.BoxFile{Path: bundle.ProvisioningKeyFile, Data: []byte(`{"driver":"archil","secret":"key-THEPROVIDERSOWN"}`)}); err != nil {
		t.Fatal(err)
	}
	record, err := host.keys.ensure(ctx, pool, guest, &poolKeyRecord{Fingerprint: "an-old-provider-key"}, waySentinel)
	if err != nil || record == nil || record.Sentinel == "" {
		t.Fatalf("ensure() over an older server's key = %+v, %v; want a sentinel", record, err)
	}
	if key := guestKey(t, r, pool); key.Secret != record.Sentinel {
		t.Fatalf("the key file holds %q, want the sentinel %q in place of the provider's key", key.Secret, record.Sentinel)
	}
}

// What the proxy puts in a sentinel's place is the provider's key as the
// driver would send it there: a key typed without archil's "key-" prefix
// still reaches Archil as "Bearer key-…", as the driver would send it, and a
// JSON field's is the key itself.
func TestDriverKeyInPlaceOfASentinel(t *testing.T) {
	header := machine.SecretSend{Header: "Authorization", ValuePrefix: "Bearer key-", TrimPrefix: "key-"}
	for _, tc := range []struct {
		send          machine.SecretSend
		sentinel, key string
		want          string
	}{
		{header, "key-SENTINEL", "key-REAL", "key-REAL"},
		{header, "key-SENTINEL", "REAL", "key-REAL"},
		{header, "SENTINEL", "key-REAL", "REAL"},
		{machine.SecretSend{Header: "X-Api-Key"}, "SENTINEL", "REAL", "REAL"},
		{machine.SecretSend{JSONField: "api_key"}, "SENTINEL", "REAL", "REAL"},
	} {
		got, err := inPlaceOf(tc.send, tc.sentinel, tc.key)
		if err != nil || got != tc.want {
			t.Errorf("inPlaceOf(%+v, %q, %q) = %q, %v; want %q", tc.send, tc.sentinel, tc.key, got, err, tc.want)
			continue
		}
		// The request the proxy sends is the one the driver would send.
		sent := strings.Replace(sentAs(tc.send, tc.sentinel), tc.sentinel, got, 1)
		if want := sentAs(tc.send, tc.key); sent != want {
			t.Errorf("%+v: the proxy sends %q, the driver would send %q", tc.send, sent, want)
		}
	}
}

// boxdExchangeHost is where boxd exchanges an API key for a token.
const boxdExchangeHost = "app.boxd.sh"

// asBoxd makes the fake pool's driver boxd's in how its pools authenticate
// (ADR 26-12-23-322): an in-machine setting whose use depends on the key's
// kind, "member" or "org", and an API key sent to the token exchange.
func asBoxd(t *testing.T, r *Runtime, driver *poolTestDriver, kind, providerKey string) *poolMachine {
	t.Helper()
	host := r.host.(*poolMachine)
	driver.name, driver.noPorts = "boxd", true
	host.driverConfig = json.RawMessage(`{"region":"fra"}`)
	host.keys.inMachineField = "inMachine"
	withKey(t, r, driver, kind, providerKey)
	return host
}

// withKey replaces the provider's key as a provider write or a server restart
// does: a new driver, which has passed no check.
func withKey(t *testing.T, r *Runtime, driver *poolTestDriver, kind, providerKey string) {
	t.Helper()
	host := r.host.(*poolMachine)
	driver.mu.Lock()
	driver.boxdKey, driver.kind, driver.checkErr = kind, "", nil
	driver.mu.Unlock()
	host.keys.providerKey, host.keys.check = providerKey, &driverCheck{}
	host.keys.sends, host.keys.noSends = proxyagent.DriverKeySends("boxd", host.driverConfig, providerKey)
}

func failCheck(driver *poolTestDriver) {
	driver.mu.Lock()
	defer driver.mu.Unlock()
	driver.checkErr = status.Error(codes.Unavailable, "boxd is down")
}

// A boxd pool on an org key holds a sentinel shaped as its API key, never the
// key, and its bootstrap leaves in-machine auth off. Its proxy is answered at
// the token exchange alone. A server that restarts and cannot check the key
// keeps the sentinel, and tells the proxy to ask again rather than refusing.
func TestFakePoolMachineOnAnOrgKeyHoldsASentinel(t *testing.T) {
	r, driver := newFakePool(t, "")
	ctx := context.Background()
	pool := &model.Pool{ID: "pool-org", ProjectID: "project-1"}
	host := asBoxd(t, r, driver, "org", "bxd_THEORGSOWN")
	t.Cleanup(func() {
		withKey(t, r, driver, "org", "bxd_THEORGSOWN")
		_ = r.RemovePool(context.Background(), nil, nil, pool)
	})

	if err := r.EnsurePool(ctx, nil, nil, pool, newTestMaker(), nil); err != nil {
		t.Fatalf("EnsurePool() on an org key = %v, want the pool made", err)
	}
	key := guestKey(t, r, pool)
	if !strings.HasPrefix(key.Secret, "bxd_") || strings.Contains(key.Secret, "THEORGSOWN") || key.Name != proxyagent.EngineSentinelKeyName {
		t.Fatalf("the key file = %+v, want a sentinel shaped as a boxd API key", key)
	}
	if record := recordOf(t, pool).Key; record == nil || record.Sentinel != key.Secret || record.InMachine {
		t.Fatalf("record = %+v, want the sentinel", record)
	}
	bootstrap := driver.applied[len(driver.applied)-1]
	if !bootstrap.KeySentinel || strings.Contains(string(bootstrap.DriverConfig), "inMachine") {
		t.Fatalf("bootstrap = %+v (config %s), want a sentinel and in-machine off", bootstrap, bootstrap.DriverConfig)
	}
	if value, err := host.resolveDriverKey(ctx, pool, key.Secret, boxdExchangeHost); err != nil || value != "bxd_THEORGSOWN" {
		t.Fatalf("resolveDriverKey() = %q, %v; want the org key", value, err)
	}
	if _, err := host.resolveDriverKey(ctx, pool, key.Secret, "boxd.sh"); !errors.Is(err, sandbox.ErrDriverKeyRefused) {
		t.Fatalf("resolveDriverKey() at the API host = %v, want refused", err)
	}

	withKey(t, r, driver, "org", "bxd_THEORGSOWN")
	failCheck(driver)
	if value, err := host.resolveDriverKey(ctx, pool, key.Secret, boxdExchangeHost); err == nil || errors.Is(err, sandbox.ErrDriverKeyRefused) || value != "" {
		t.Fatalf("resolveDriverKey() before the check passes = %q, %v; want an error the proxy asks again on", value, err)
	}
	if err := r.EnsurePool(ctx, nil, nil, pool, newTestMaker(), nil); err != nil {
		t.Fatalf("EnsurePool() on a running org pool while the check fails = %v, want it kept", err)
	}
	if record := recordOf(t, pool).Key; record == nil || record.Sentinel != key.Secret || record.InMachine {
		t.Fatalf("record = %+v, want the sentinel kept", record)
	}
	// Nothing is removed over an answer the server does not have.
	if err := r.RemovePool(ctx, nil, nil, pool); !errors.Is(err, sandbox.ErrPoolNotReachable) {
		t.Fatalf("RemovePool() of a sentinel pool while the check fails = %v, want it to wait", err)
	}
	if _, err := host.instance(ctx, pool); err != nil {
		t.Fatalf("the pool's machine was removed: %v", err)
	}
}

// With no record of how the pool's machine authenticates, and no check
// passed, nothing is placed (ADR 26-12-23-322 §2).
func TestFakePoolMachineWaitsForTheCheckBeforePlacingAnything(t *testing.T) {
	r, driver := newFakePool(t, "")
	ctx := context.Background()
	pool := &model.Pool{ID: "pool-unchecked", ProjectID: "project-1"}
	asBoxd(t, r, driver, "org", "bxd_THEORGSOWN")
	failCheck(driver)
	if err := r.EnsurePool(ctx, nil, nil, pool, newTestMaker(), nil); !errors.Is(err, sandbox.ErrPoolNotReachable) {
		t.Fatalf("EnsurePool() before the check passes = %v, want it to wait", err)
	}
	if len(driver.created) != 0 || len(driver.applied) != 0 {
		t.Fatalf("created %d machines and placed %d agents, want none", len(driver.created), len(driver.applied))
	}
}

// A pool keeps the kind of key it was made with (ADR 26-12-23-322 §5). A key
// of the other kind blocks it: nothing is created or removed, its proxy is
// refused, and it cannot be deleted until the kind is restored.
func TestFakePoolMachineBlocksAKeyOfTheOtherKind(t *testing.T) {
	for _, tc := range []struct {
		made, now string
		// gone is a key that no longer finds the pool's machine.
		gone bool
	}{
		{made: "member", now: "org", gone: true},
		{made: "org", now: "member"},
	} {
		t.Run(tc.made+" then "+tc.now, func(t *testing.T) {
			r, driver := newFakePool(t, "")
			ctx := context.Background()
			pool := &model.Pool{ID: "pool-" + tc.made, ProjectID: "project-1"}
			host := asBoxd(t, r, driver, tc.made, "bxd_first")
			if err := r.EnsurePool(ctx, nil, nil, pool, newTestMaker(), nil); err != nil {
				t.Fatal(err)
			}
			if tc.gone {
				inst, err := host.instance(ctx, pool)
				if err != nil {
					t.Fatal(err)
				}
				if err := r.engine.Remove(ctx, inst, true); err != nil {
					t.Fatal(err)
				}
			}
			before, record := len(driver.created), string(pool.RuntimeState)

			withKey(t, r, driver, tc.now, "bxd_second")
			blocked := func(what string, err error) {
				t.Helper()
				if err == nil || !strings.Contains(err.Error(), "restore a key of that kind") || errors.Is(err, sandbox.ErrPoolNotReachable) {
					t.Fatalf("%s = %v, want the pool blocked", what, err)
				}
			}
			blocked("EnsurePool()", r.EnsurePool(ctx, nil, nil, pool, newTestMaker(), nil))
			if !tc.gone {
				blocked("RepairPool()", r.RepairPool(ctx, nil, nil, pool, newTestMaker(), "", nil, nil))
			}
			blocked("RemovePool()", r.RemovePool(ctx, nil, nil, pool))
			if len(driver.created) != before || string(pool.RuntimeState) != record {
				t.Fatalf("a blocked pool made %d machines, record %s", len(driver.created)-before, pool.RuntimeState)
			}
			if !tc.gone {
				if _, err := host.instance(ctx, pool); err != nil {
					t.Fatalf("a blocked pool's machine was removed: %v", err)
				}
				sentinel := recordOf(t, pool).Key.Sentinel
				if value, err := host.resolveDriverKey(ctx, pool, sentinel, boxdExchangeHost); !errors.Is(err, sandbox.ErrDriverKeyRefused) || value != "" {
					t.Fatalf("resolveDriverKey() on a blocked pool = %q, %v; want refused", value, err)
				}
			}

			withKey(t, r, driver, tc.made, "bxd_third")
			if err := r.RemovePool(ctx, nil, nil, pool); err != nil {
				t.Fatalf("RemovePool() with a key of the pool's kind = %v", err)
			}
		})
	}
}

// A pool an older server moved to in-machine auth on an org key has a shared
// machine the key finds: it is given the sentinel (ADR 26-12-23-322 §5). A
// repair that removes that machine makes it again, rather than taking its own
// removal for a key of the other kind.
func TestFakePoolMachineAnOlderServerMovedToInMachine(t *testing.T) {
	r, driver := newFakePool(t, "")
	ctx := context.Background()
	pool := &model.Pool{ID: "pool-older", ProjectID: "project-1"}
	host := asBoxd(t, r, driver, "member", "bxd_THEORGSOWN")
	t.Cleanup(func() { _ = host.removePoolHost(context.Background(), pool) })
	if err := r.EnsurePool(ctx, nil, nil, pool, newTestMaker(), nil); err != nil {
		t.Fatal(err)
	}
	if record := recordOf(t, pool).Key; record == nil || !record.InMachine {
		t.Fatalf("record = %+v, want in-machine", record)
	}
	inMachine := slices.Clone(pool.RuntimeState)

	withKey(t, r, driver, "org", "bxd_THEORGSOWN")
	if err := r.EnsurePool(ctx, nil, nil, pool, newTestMaker(), nil); err != nil {
		t.Fatalf("EnsurePool() = %v, want the sentinel placed", err)
	}
	if record := recordOf(t, pool).Key; record == nil || record.Sentinel == "" || record.InMachine {
		t.Fatalf("record = %+v, want the sentinel", record)
	}

	// The older record again, and two repairs, the second of which removes
	// the machine.
	pool.RuntimeState = inMachine
	maker := newTestMaker()
	for range 2 {
		if err := r.RepairPool(ctx, nil, nil, pool, maker, "", nil, nil); err != nil {
			t.Fatalf("RepairPool() = %v", err)
		}
		if record := recordOf(t, pool).Key; record == nil || record.Sentinel == "" {
			t.Fatalf("record after a repair = %+v, want the sentinel", record)
		}
	}
	if len(driver.created) != 2 {
		t.Fatalf("made %d machines, want the second repair to make it again", len(driver.created))
	}
}

// A boxd token, rather than an API key, is sent to hosts no route can name,
// so a pool on an org token is blocked, saying so (ADR 26-12-23-322 §3).
func TestFakePoolMachineBlocksAnOrgToken(t *testing.T) {
	r, driver := newFakePool(t, "")
	pool := &model.Pool{ID: "pool-token", ProjectID: "project-1"}
	asBoxd(t, r, driver, "org", "eyJ.org.token")
	err := r.EnsurePool(context.Background(), nil, nil, pool, newTestMaker(), nil)
	if err == nil || !strings.Contains(err.Error(), "blocked") || !strings.Contains(err.Error(), "run time") {
		t.Fatalf("EnsurePool() on an org token = %v, want the pool blocked over where the token is sent", err)
	}
	if len(driver.created) != 0 {
		t.Fatalf("made %d machines for a pool no key could reach", len(driver.created))
	}
}

// A pool keeps its key's kind from the moment its machine is made, before
// anything is placed on it: a member pool whose first provisioning failed is
// blocked on an org key too, rather than given a second machine while the
// private one runs on (ADR 26-12-23-322 §5).
func TestFakePoolMachineThatNeverProvisionedKeepsItsKeysKind(t *testing.T) {
	r, driver := newFakePool(t, "")
	ctx := context.Background()
	pool := &model.Pool{ID: "pool-unprovisioned", ProjectID: "project-1"}
	host := asBoxd(t, r, driver, "member", "bxd_first")
	driver.applyFails = true
	if err := r.EnsurePool(ctx, nil, nil, pool, newTestMaker(), nil); err == nil {
		t.Fatal("EnsurePool() = nil, want the provisioning to fail")
	}
	inst, err := host.instance(ctx, pool)
	if err != nil {
		t.Fatal(err)
	}
	if err := r.engine.Remove(ctx, inst, true); err != nil {
		t.Fatal(err)
	}
	withKey(t, r, driver, "org", "bxd_second")
	for what, err := range map[string]error{
		"EnsurePool()": r.EnsurePool(ctx, nil, nil, pool, newTestMaker(), nil),
		"RemovePool()": r.RemovePool(ctx, nil, nil, pool),
	} {
		if err == nil || !strings.Contains(err.Error(), "restore a key of that kind") {
			t.Fatalf("%s = %v, want the pool blocked", what, err)
		}
	}
	if len(driver.created) != 1 {
		t.Fatalf("made %d machines, want no second one", len(driver.created))
	}
}

// Deleting a pool an older server moved to in-machine auth on an org key
// finishes when it is tried again after failing with the machine already gone.
func TestFakePoolMachineAnOlderServerMovedIsDeletedOnARetry(t *testing.T) {
	r, driver := newFakePool(t, "")
	ctx := context.Background()
	pool := &model.Pool{ID: "pool-older-delete", ProjectID: "project-1"}
	host := asBoxd(t, r, driver, "member", "bxd_THEORGSOWN")
	if err := r.EnsurePool(ctx, nil, nil, pool, newTestMaker(), nil); err != nil {
		t.Fatal(err)
	}
	withKey(t, r, driver, "org", "bxd_THEORGSOWN")
	scopeEngine := host.scopeEngine
	host.scopeEngine = func(string) (*engine.Engine, error) { return nil, errors.New("the scope cannot be listed") }
	if err := r.RemovePool(ctx, nil, nil, pool); err == nil {
		t.Fatal("RemovePool() = nil, want it to fail with the scope unlisted")
	}
	host.scopeEngine = scopeEngine
	if err := r.RemovePool(ctx, nil, nil, pool); err != nil {
		t.Fatalf("RemovePool() tried again = %v", err)
	}
}

// A machine adopted by a pass that fails before placing anything is recorded
// as set up the way that pass would have set it up.
func TestFakePoolMachineAdoptedKeepsItsKeysKind(t *testing.T) {
	r, driver := newFakePool(t, "")
	ctx := context.Background()
	pool := &model.Pool{ID: "pool-adopted", ProjectID: "project-1"}
	host := asBoxd(t, r, driver, "member", "bxd_first")
	if err := r.EnsurePool(ctx, nil, nil, pool, newTestMaker(), nil); err != nil {
		t.Fatal(err)
	}
	pool.RuntimeState = nil
	// Every read of the machine's state fails.
	unread := errors.New("the machine's state cannot be read")
	driver.serviceErrs = slices.Repeat([]error{unread}, 16)
	if err := r.EnsurePool(ctx, nil, nil, pool, newTestMaker(), nil); err == nil {
		t.Fatal("EnsurePool() = nil, want the state read to fail")
	}
	driver.serviceErrs = nil
	inst, err := host.instance(ctx, pool)
	if err != nil {
		t.Fatal(err)
	}
	if err := r.engine.Remove(ctx, inst, true); err != nil {
		t.Fatal(err)
	}
	withKey(t, r, driver, "org", "bxd_second")
	if err := r.EnsurePool(ctx, nil, nil, pool, newTestMaker(), nil); err == nil || !strings.Contains(err.Error(), "restore a key of that kind") {
		t.Fatalf("EnsurePool() = %v, want the pool blocked", err)
	}
	if len(driver.created) != 1 {
		t.Fatalf("made %d machines, want no second one", len(driver.created))
	}
}

// A record from before how a machine is set up was kept, with a machine and
// nothing placed on it, is a member key's pool: an org key that cannot see the
// machine does not make a second one.
func TestFakePoolMachineBlocksAnOlderRecordWithNothingPlaced(t *testing.T) {
	r, driver := newFakePool(t, "")
	ctx := context.Background()
	pool := &model.Pool{ID: "pool-older-unplaced", ProjectID: "project-1", RuntimeState: []byte(`{"instance":"unseen"}`)}
	asBoxd(t, r, driver, "org", "bxd_THEORGSOWN")
	for what, err := range map[string]error{
		"EnsurePool()": r.EnsurePool(ctx, nil, nil, pool, newTestMaker(), nil),
		"RemovePool()": r.RemovePool(ctx, nil, nil, pool),
	} {
		if err == nil || !strings.Contains(err.Error(), "restore a key of that kind") {
			t.Fatalf("%s = %v, want the pool blocked", what, err)
		}
	}
	if len(driver.created) != 0 {
		t.Fatalf("made %d machines, want none", len(driver.created))
	}
}

// A repair that removes the pool's machine keeps the kind of key the pool was
// made with: when the machine it makes next fails, a key of the other kind
// still blocks the pool, and its deletion.
func TestFakePoolMachineRemovedByARepairKeepsItsKeysKind(t *testing.T) {
	for made, now := range map[string]string{"member": "org", "org": "member"} {
		t.Run(made+" then "+now, func(t *testing.T) {
			r, driver := newFakePool(t, "")
			ctx := context.Background()
			pool := &model.Pool{ID: "pool-repaired-" + made, ProjectID: "project-1"}
			asBoxd(t, r, driver, made, "bxd_first")
			maker := newTestMaker()
			if err := r.EnsurePool(ctx, nil, nil, pool, maker, nil); err != nil {
				t.Fatal(err)
			}
			if err := r.RepairPool(ctx, nil, nil, pool, maker, "", nil, nil); err != nil {
				t.Fatal(err)
			}
			driver.createErr = errors.New("no room")
			if err := r.RepairPool(ctx, nil, nil, pool, maker, "", nil, nil); !errors.Is(err, driver.createErr) {
				t.Fatalf("RepairPool() = %v, want the re-create to fail", err)
			}
			driver.createErr = nil
			before := len(driver.created)

			withKey(t, r, driver, now, "bxd_second")
			for what, err := range map[string]error{
				"EnsurePool()": r.EnsurePool(ctx, nil, nil, pool, maker, nil),
				"RemovePool()": r.RemovePool(ctx, nil, nil, pool),
			} {
				if err == nil || !strings.Contains(err.Error(), "restore a key of that kind") {
					t.Fatalf("%s = %v, want the pool blocked", what, err)
				}
			}
			if len(driver.created) != before {
				t.Fatalf("made %d machines on the other kind of key", len(driver.created)-before)
			}
			withKey(t, r, driver, made, "bxd_third")
			if err := r.RemovePool(ctx, nil, nil, pool); err != nil {
				t.Fatalf("RemovePool() with a key of the pool's kind = %v", err)
			}
		})
	}
}

// While the check fails, a found pool set up in-machine is handled as before,
// whatever says so: its record's Way alone, a machine with nothing placed, or
// an older server's issued key.
func TestFakePoolMachineInMachineIsDeletedWhileTheCheckFails(t *testing.T) {
	for name, keep := range map[string]func(*poolRuntimeState){
		"way alone":      func(r *poolRuntimeState) { r.Key = nil },
		"nothing placed": func(r *poolRuntimeState) { r.Key, r.Way = nil, "" },
		"issued key":     func(r *poolRuntimeState) { r.Key, r.Way = &poolKeyRecord{Issued: true, ID: "key-1"}, "" },
	} {
		t.Run(name, func(t *testing.T) {
			r, driver := newFakePool(t, "")
			ctx := context.Background()
			pool := &model.Pool{ID: "pool-unchecked-own", ProjectID: "project-1"}
			asBoxd(t, r, driver, "member", "bxd_first")
			if err := r.EnsurePool(ctx, nil, nil, pool, newTestMaker(), nil); err != nil {
				t.Fatal(err)
			}
			record := recordOf(t, pool)
			keep(&record)
			state, err := json.Marshal(record)
			if err != nil {
				t.Fatal(err)
			}
			pool.RuntimeState = state
			withKey(t, r, driver, "member", "bxd_first")
			failCheck(driver)
			if err := r.RemovePool(ctx, nil, nil, pool); err != nil {
				t.Fatalf("RemovePool() while the check fails = %v", err)
			}
		})
	}
}

// A repair that would remove the pool's machine to make it again removes
// nothing until the check passes: a record alone may name a way an older server
// left behind, which the pool would then keep, and be blocked on for good.
func TestFakePoolMachineRepairRemovesNothingWhileTheCheckFails(t *testing.T) {
	for name, tc := range map[string]struct {
		kind string
		keep func(*poolRuntimeState)
		want string
	}{
		"member": {"member", func(*poolRuntimeState) {}, model.PoolHostKeyInMachine},
		"org, moved to in-machine by an older server": {"org", func(r *poolRuntimeState) {
			r.Key, r.Way = &poolKeyRecord{InMachine: true}, ""
		}, model.PoolHostKeySentinel},
	} {
		t.Run(name, func(t *testing.T) {
			r, driver := newFakePool(t, "")
			ctx := context.Background()
			pool := &model.Pool{ID: "pool-unchecked-repair", ProjectID: "project-1"}
			host := asBoxd(t, r, driver, tc.kind, "bxd_first")
			t.Cleanup(func() { _ = host.removePoolHost(context.Background(), pool) })
			maker := newTestMaker()
			if err := r.EnsurePool(ctx, nil, nil, pool, maker, nil); err != nil {
				t.Fatal(err)
			}
			if err := r.RepairPool(ctx, nil, nil, pool, maker, "", nil, nil); err != nil {
				t.Fatal(err)
			}
			record := recordOf(t, pool)
			tc.keep(&record)
			state, err := json.Marshal(record)
			if err != nil {
				t.Fatal(err)
			}
			pool.RuntimeState = state

			withKey(t, r, driver, tc.kind, "bxd_first")
			failCheck(driver)
			if err := r.RepairPool(ctx, nil, nil, pool, maker, "", nil, nil); !errors.Is(err, sandbox.ErrPoolNotReachable) {
				t.Fatalf("RepairPool() while the check fails = %v, want it to wait for the check", err)
			}
			if _, err := host.instance(ctx, pool); err != nil {
				t.Fatalf("the machine was removed: %v", err)
			}
			if string(pool.RuntimeState) != string(state) {
				t.Fatalf("record = %s, want %s", pool.RuntimeState, state)
			}

			driver.checkErr = nil
			if err := r.RepairPool(ctx, nil, nil, pool, maker, "", nil, nil); err != nil {
				t.Fatalf("RepairPool() once the check passes = %v", err)
			}
			if got := recordOf(t, pool).Way; got != tc.want || len(driver.created) != 2 {
				t.Fatalf("way = %q with %d machines made, want %q with 2", got, len(driver.created), tc.want)
			}
		})
	}
}

// The provider's check refuses an account no pool could authenticate with,
// saying why the pool would: a boxd org token.
func TestFakePoolMachineCheckRefusesAnOrgToken(t *testing.T) {
	r, driver := newFakePool(t, "")
	ctx := context.Background()
	asBoxd(t, r, driver, "org", "eyJ.org.token")
	if err := r.Check(ctx); err == nil || !strings.Contains(err.Error(), "run time") {
		t.Fatalf("Check() on an org token = %v, want it refused over where the token is sent", err)
	}
	for kind, key := range map[string]string{"org": "bxd_THEORGSOWN", "member": "eyJ.member.token"} {
		withKey(t, r, driver, kind, key)
		if err := r.Check(ctx); err != nil {
			t.Fatalf("Check() on the %s key %s = %v", kind, key, err)
		}
	}
}
