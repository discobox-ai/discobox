package pools

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"

	serverapi "github.com/discobox-ai/discobox/api/gen"
	"github.com/discobox-ai/discobox/server/internal/apperrors"
	"github.com/discobox-ai/discobox/server/internal/database"
	"github.com/discobox-ai/discobox/server/internal/model"
	sandbox "github.com/discobox-ai/discobox/server/internal/sandbox"
	services "github.com/discobox-ai/discobox/server/internal/services"
	"github.com/discobox-ai/discobox/server/internal/store"
)

// The provider types here are invented on purpose. What a pool may set is
// whatever its provider declares, and a test that used a real provider type
// could pass just as well against a list of type names in the pool service.
const (
	sizedType   = "test-sized-vm"    // declares CPU and memory
	unsizedType = "test-shared-host" // declares nothing
	// machineType declares CPU and memory, and its pool machine's size.
	machineType = "test-pool-machine"
)

func newSizeFixture(t *testing.T) *Service {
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
	if err := appStore.UpsertProject(ctx, &model.Project{ID: "project-1", OwnerUserID: "user-1", Name: "project-1"}); err != nil {
		t.Fatalf("create project: %v", err)
	}
	for _, provider := range []model.SandboxProviderInstance{
		{ID: "prov-sized", ProjectID: "project-1", Type: sizedType, Name: "Sized"},
		{ID: "prov-unsized", ProjectID: "project-1", Type: unsizedType, Name: "Shared"},
		{ID: "prov-machine", ProjectID: "project-1", Type: machineType, Name: "Machine"},
	} {
		if err := appStore.CreateSandboxProviderInstance(ctx, &provider); err != nil {
			t.Fatalf("create provider %s: %v", provider.ID, err)
		}
	}

	manager := sandbox.NewProviderManager(appStore)
	manager.RegisterProviderDefinition(sizedType, sandbox.ProviderDefinition{
		Name:       sizedType,
		SizeFields: []sandbox.SizeField{sandbox.SizeCPU, sandbox.SizeMemory},
	})
	manager.RegisterProviderDefinition(unsizedType, sandbox.ProviderDefinition{Name: unsizedType})
	manager.RegisterProviderDefinition(machineType, sandbox.ProviderDefinition{
		Name:       machineType,
		SizeFields: []sandbox.SizeField{sandbox.SizeCPU, sandbox.SizeMemory, sandbox.SizePoolMachineCPU, sandbox.SizePoolMachineMemory},
	})
	// Each type is buildable here, as every type with a definition is on a
	// real server; a type that is not takes no pools at all.
	for _, providerType := range []string{sizedType, unsizedType, machineType} {
		manager.RegisterFactory(providerType, func(context.Context, *model.SandboxProviderInstance) (sandbox.Provider, error) {
			return nil, errors.New("not built in this test")
		})
	}
	return NewService(appStore, manager, nil, &recordedDelivery{}, sandbox.EndpointPolicy{})
}

func requireBadRequest(t *testing.T, err error, mentions ...string) {
	t.Helper()
	if err == nil {
		t.Fatal("request was accepted, want it refused")
	}
	var status apperrors.StatusError
	if !errors.As(err, &status) || status.Status != http.StatusBadRequest {
		t.Fatalf("error = %v, want a 400", err)
	}
	for _, want := range mentions {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error = %v, want it to mention %q", err, want)
		}
	}
}

// A setting the provider declares is accepted; one it does not declare is
// refused rather than stored and ignored, and the refusal names the field and
// what the provider does act on.
func TestCreatePoolHoldsSizesToTheProvidersDeclaration(t *testing.T) {
	svc := newSizeFixture(t)
	ctx := context.Background()

	pool, err := svc.CreatePool(ctx, "project-1", services.CreatePoolBody{
		Name: "sized", ProviderInstanceId: "prov-sized",
		CpuVcpus: serverapi.NewOptFloat64(4), MemoryBytes: serverapi.NewOptInt64(8 << 30),
	})
	if err != nil {
		t.Fatalf("CreatePool with declared fields: %v", err)
	}
	if pool.CPUVCPUs != 4 || pool.MemoryBytes != 8<<30 {
		t.Fatalf("pool size = %v vCPUs, %d bytes; want what was set", pool.CPUVCPUs, pool.MemoryBytes)
	}

	_, err = svc.CreatePool(ctx, "project-1", services.CreatePoolBody{
		Name: "sized-storage", ProviderInstanceId: "prov-sized",
		StorageBytes: serverapi.NewOptInt64(100 << 30),
	})
	requireBadRequest(t, err, "storageBytes", "acts only on cpuVcpus, memoryBytes")

	_, err = svc.CreatePool(ctx, "project-1", services.CreatePoolBody{
		Name: "shared", ProviderInstanceId: "prov-unsized",
		MemoryBytes: serverapi.NewOptInt64(8 << 30),
	})
	requireBadRequest(t, err, "memoryBytes", unsizedType, "takes no size settings")

	// Zero is unset, and every provider accepts unset; the copy path and older
	// clients send explicit zeros.
	if _, err := svc.CreatePool(ctx, "project-1", services.CreatePoolBody{
		Name: "shared-zero", ProviderInstanceId: "prov-unsized",
		CpuVcpus: serverapi.NewOptFloat64(0), MemoryBytes: serverapi.NewOptInt64(0), StorageBytes: serverapi.NewOptInt64(0),
	}); err != nil {
		t.Fatalf("CreatePool with explicit zeros: %v", err)
	}

	_, err = svc.CreatePool(ctx, "project-1", services.CreatePoolBody{
		Name: "negative", ProviderInstanceId: "prov-sized", CpuVcpus: serverapi.NewOptFloat64(-1),
	})
	requireBadRequest(t, err, "cpuVcpus", "negative")
}

// An update is judged on the fields it names. Clearing a value is always
// allowed, and a rename never fails over a size stored before providers
// declared what they act on.
func TestUpdatePoolJudgesOnlyTheFieldsItSets(t *testing.T) {
	svc := newSizeFixture(t)
	ctx := context.Background()

	// A pool from before the declaration existed: stored directly, holding a
	// size its provider never acted on.
	stale := &model.Pool{ID: "pool-stale", ProjectID: "project-1", PoolManifest: model.PoolManifest{
		Name: "stale", ProviderInstanceID: "prov-unsized", MemoryBytes: 8 << 30,
	}}
	if err := svc.store.CreatePool(ctx, stale); err != nil {
		t.Fatalf("store stale pool: %v", err)
	}

	if _, err := svc.UpdatePool(ctx, "project-1", "pool-stale", services.UpdatePoolBody{Name: serverapi.NewOptString("renamed")}); err != nil {
		t.Fatalf("rename of a pool with a stale size: %v", err)
	}

	_, err := svc.UpdatePool(ctx, "project-1", "pool-stale", services.UpdatePoolBody{CpuVcpus: serverapi.NewOptFloat64(2)})
	requireBadRequest(t, err, "cpuVcpus", unsizedType)

	cleared, err := svc.UpdatePool(ctx, "project-1", "pool-stale", services.UpdatePoolBody{MemoryBytes: serverapi.NewOptInt64(0)})
	if err != nil {
		t.Fatalf("clearing a size the provider never acted on: %v", err)
	}
	if cleared.MemoryBytes != 0 {
		t.Fatalf("memory = %d after clearing, want 0", cleared.MemoryBytes)
	}
}

// A pool's own machine's size is a size field like any other (ADR
// 26-11-23-445 §8): stored apart from its boxes' where the provider declares
// it, changed by an update, and refused, naming the field, where it does
// not, rather than stored and ignored.
func TestPoolMachineSizeIsHeldToTheProvidersDeclaration(t *testing.T) {
	svc := newSizeFixture(t)
	ctx := context.Background()

	pool, err := svc.CreatePool(ctx, "project-1", services.CreatePoolBody{
		Name: "machine", ProviderInstanceId: "prov-machine",
		CpuVcpus:            serverapi.NewOptFloat64(1),
		PoolMachineCpuVcpus: serverapi.NewOptFloat64(4), PoolMachineMemoryBytes: serverapi.NewOptInt64(8 << 30),
	})
	if err != nil {
		t.Fatalf("CreatePool with a pool machine size: %v", err)
	}
	if pool.CPUVCPUs != 1 || pool.MemoryBytes != 0 || pool.PoolMachineCPUVCPUs != 4 || pool.PoolMachineMemoryBytes != 8<<30 {
		t.Fatalf("pool = %v vCPUs, %d bytes, machine %v vCPUs, %d bytes; want the boxes' and the machine's apart, as set",
			pool.CPUVCPUs, pool.MemoryBytes, pool.PoolMachineCPUVCPUs, pool.PoolMachineMemoryBytes)
	}
	if pool.PoolMachineSize != nil {
		t.Fatalf("a pool with no machine yet says it runs at %+v", pool.PoolMachineSize)
	}

	updated, err := svc.UpdatePool(ctx, "project-1", pool.ID, services.UpdatePoolBody{PoolMachineMemoryBytes: serverapi.NewOptInt64(16 << 30)})
	if err != nil {
		t.Fatalf("UpdatePool of the pool machine's memory: %v", err)
	}
	if updated.PoolMachineCPUVCPUs != 4 || updated.PoolMachineMemoryBytes != 16<<30 {
		t.Fatalf("updated machine = %v vCPUs, %d bytes; want 4 and 16 GiB", updated.PoolMachineCPUVCPUs, updated.PoolMachineMemoryBytes)
	}
	stored, err := svc.store.GetPool(ctx, "project-1", pool.ID)
	if err != nil {
		t.Fatal(err)
	}
	if stored.PoolMachineMemoryBytes != 16<<30 {
		t.Fatalf("stored machine memory = %d, want the update saved", stored.PoolMachineMemoryBytes)
	}

	_, err = svc.CreatePool(ctx, "project-1", services.CreatePoolBody{
		Name: "sized-machine", ProviderInstanceId: "prov-sized",
		PoolMachineCpuVcpus: serverapi.NewOptFloat64(4),
	})
	requireBadRequest(t, err, "poolMachineCpuVcpus", sizedType, "acts only on cpuVcpus, memoryBytes")

	sized, err := svc.CreatePool(ctx, "project-1", services.CreatePoolBody{Name: "sized-plain", ProviderInstanceId: "prov-sized"})
	if err != nil {
		t.Fatal(err)
	}
	_, err = svc.UpdatePool(ctx, "project-1", sized.ID, services.UpdatePoolBody{PoolMachineMemoryBytes: serverapi.NewOptInt64(8 << 30)})
	requireBadRequest(t, err, "poolMachineMemoryBytes", sizedType)

	_, err = svc.CreatePool(ctx, "project-1", services.CreatePoolBody{
		Name: "negative-machine", ProviderInstanceId: "prov-machine", PoolMachineMemoryBytes: serverapi.NewOptInt64(-1),
	})
	requireBadRequest(t, err, "poolMachineMemoryBytes", "negative")
}

// The pool's read carries the size it asks of its own machine, resolved as
// the machine is made (ADR 26-11-29-024 §§1, 3): its pool-machine size,
// else its own, else the driver's default, and only where the provider
// declares the pool-machine fields (§2). A change to the pool's size is a
// change to what its machine asks where it has no size of its own.
func TestPoolReadCarriesThePoolMachinesAskedSize(t *testing.T) {
	svc := newSizeFixture(t)
	ctx := context.Background()
	const gib = int64(1) << 30

	inherits, err := svc.CreatePool(ctx, "project-1", services.CreatePoolBody{
		Name: "inherits", ProviderInstanceId: "prov-machine",
		CpuVcpus: serverapi.NewOptFloat64(4), MemoryBytes: serverapi.NewOptInt64(8 * gib),
	})
	if err != nil {
		t.Fatal(err)
	}
	if want := (model.PoolMachineSize{CPUs: 4, MemoryBytes: 8 * gib}); inherits.PoolMachineAskedSize == nil || *inherits.PoolMachineAskedSize != want {
		t.Fatalf("asked = %+v, want the pool's size %+v", inherits.PoolMachineAskedSize, want)
	}

	updated, err := svc.UpdatePool(ctx, "project-1", inherits.ID, services.UpdatePoolBody{
		CpuVcpus: serverapi.NewOptFloat64(2.5), PoolMachineMemoryBytes: serverapi.NewOptInt64(2 * gib),
	})
	if err != nil {
		t.Fatal(err)
	}
	if want := (model.PoolMachineSize{CPUs: 3, MemoryBytes: 2 * gib}); updated.PoolMachineAskedSize == nil || *updated.PoolMachineAskedSize != want {
		t.Fatalf("asked after update = %+v, want %+v", updated.PoolMachineAskedSize, want)
	}

	if _, err := svc.CreatePool(ctx, "project-1", services.CreatePoolBody{Name: "default", ProviderInstanceId: "prov-machine"}); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.CreatePool(ctx, "project-1", services.CreatePoolBody{
		Name: "no-machine", ProviderInstanceId: "prov-sized", CpuVcpus: serverapi.NewOptFloat64(4),
	}); err != nil {
		t.Fatal(err)
	}
	listed, err := svc.ListPools(ctx, "project-1")
	if err != nil {
		t.Fatal(err)
	}
	asked := map[string]*model.PoolMachineSize{}
	for i := range listed {
		asked[listed[i].Name] = listed[i].PoolMachineAskedSize
	}
	if got := asked["default"]; got == nil || *got != (model.PoolMachineSize{}) {
		t.Errorf("a pool with no size: asked = %+v, want the driver's default (empty)", got)
	}
	if got := asked["no-machine"]; got != nil {
		t.Errorf("a pool whose provider makes no pool machine: asked = %+v, want none", got)
	}
	if got := asked["inherits"]; got == nil || *got != (model.PoolMachineSize{CPUs: 3, MemoryBytes: 2 * gib}) {
		t.Errorf("listed asked = %+v, want it as the read says", got)
	}
}
