package model

import "testing"

// The size a pool asks of its own machine resolves per field: the pool
// machine's own, else the pool's, else the driver's default, its vCPUs
// rounded up after resolving (ADR 26-11-29-024 §1).
func TestAskedPoolMachineSizeFallsBackToThePoolsSize(t *testing.T) {
	const gib = int64(1) << 30
	for _, tc := range []struct {
		name     string
		manifest PoolManifest
		want     PoolMachineSize
	}{
		{name: "neither set: the driver's default", want: PoolMachineSize{}},
		{name: "only the pool's size: the pool's",
			manifest: PoolManifest{CPUVCPUs: 4, MemoryBytes: 8 * gib},
			want:     PoolMachineSize{CPUs: 4, MemoryBytes: 8 * gib}},
		{name: "the pool machine's own wins over the pool's",
			manifest: PoolManifest{CPUVCPUs: 8, MemoryBytes: 16 * gib, PoolMachineCPUVCPUs: 2, PoolMachineMemoryBytes: 4 * gib},
			want:     PoolMachineSize{CPUs: 2, MemoryBytes: 4 * gib}},
		{name: "per field: machine vCPUs, the pool's memory",
			manifest: PoolManifest{CPUVCPUs: 8, MemoryBytes: 16 * gib, PoolMachineCPUVCPUs: 2},
			want:     PoolMachineSize{CPUs: 2, MemoryBytes: 16 * gib}},
		{name: "per field: the pool's vCPUs only, default memory",
			manifest: PoolManifest{CPUVCPUs: 4},
			want:     PoolMachineSize{CPUs: 4}},
		{name: "the pool's fractional vCPUs rounded up after resolving",
			manifest: PoolManifest{CPUVCPUs: 1.5, PoolMachineMemoryBytes: 3 * gib},
			want:     PoolMachineSize{CPUs: 2, MemoryBytes: 3 * gib}},
	} {
		if got := tc.manifest.AskedPoolMachineSize(); got != tc.want {
			t.Errorf("%s: AskedPoolMachineSize() = %+v, want %+v", tc.name, got, tc.want)
		}
	}
}
