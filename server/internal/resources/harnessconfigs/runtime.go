package harnessconfigs

import (
	"context"

	"gorm.io/gorm"

	"github.com/discobox-ai/discobox/server/internal/model"
	"github.com/discobox-ai/discobox/server/internal/store"
)

// SandboxRuntime owns the sandbox fan-outs that follow a config change: its
// secret bindings, its egress and its image.
type SandboxRuntime interface {
	// MarkBindingHoldersDirtyTx marks the sandboxes the bindings' targets
	// cover, in the transaction that wrote or removed them, so each is
	// materialized again and its pool sent the result (ADR 26-10-27-880 §2).
	MarkBindingHoldersDirtyTx(ctx context.Context, txStore *store.Store, txDB *gorm.DB, projectID string, bindings []model.SecretBinding) error
	// MarkSecretHoldersDirtyTx marks the sandboxes holding a secret for
	// reconcile in the transaction that changes its routes, so each converges
	// on them (ADR 26-10-02-924).
	MarkSecretHoldersDirtyTx(ctx context.Context, txStore *store.Store, txDB *gorm.DB, projectID, secretID string) error
	// UpgradeHarnessConfigSandboxes flags healthy stopped sandboxes and retries
	// eligible failures. Called wherever this config's
	// BundleDigest or ManifestDigest is written to a different value,
	// through applyResolvedPins.
	UpgradeHarnessConfigSandboxes(ctx context.Context, projectID, harnessConfigID string) error
	// MarkProxyPolicyChangedTx converges this config's discoboxes onto a changed
	// egress level — a person's, or the hosts its image declares
	// (ADR 26-10-01-032 §5) — in the transaction that changes it.
	MarkProxyPolicyChangedTx(ctx context.Context, txStore *store.Store, txDB *gorm.DB, projectID, poolID, harnessConfigID string) error
}

// SetSandboxRuntime installs this package's seam onto sandboxes: the
// fan-outs that follow a config change — its secret bindings, and its image
// (ADR 0082).
func (s *Service) SetSandboxRuntime(runtime SandboxRuntime) { s.sandboxes = runtime }
