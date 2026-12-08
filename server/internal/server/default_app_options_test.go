package server

import "testing"

// A server started with none of the settings, in neither its file nor its
// environment, reconciles 32 sandboxes at once, and powers 32 down or wakes
// them at once.
func TestDefaultAppOptionsRun32BoxJobsAtOnce(t *testing.T) {
	opts := DefaultAppOptions()
	if opts.SandboxReconcileJobConcurrency != 32 {
		t.Fatalf("DefaultAppOptions().SandboxReconcileJobConcurrency = %d, want 32", opts.SandboxReconcileJobConcurrency)
	}
	if opts.SandboxPowerReconcileJobConcurrency != 32 {
		t.Fatalf("DefaultAppOptions().SandboxPowerReconcileJobConcurrency = %d, want 32", opts.SandboxPowerReconcileJobConcurrency)
	}
}

// A server started with none of the settings installs this host's default
// provider, the way every server did before the setting existed.
func TestDefaultAppOptionsInstallTheDefaultProvider(t *testing.T) {
	if !DefaultAppOptions().InstallDefaultProvider {
		t.Fatal("DefaultAppOptions().InstallDefaultProvider = false, want true")
	}
}
