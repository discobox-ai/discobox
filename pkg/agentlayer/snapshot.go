package agentlayer

import (
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"path"
	"strings"

	"github.com/discobox-ai/discobox/pkg/sandboxconfig"
	"github.com/discobox-ai/discobox/pkg/sandboxuser"
)

// A snapshot is a box provisioned for no sandbox, kept so a box wanting the
// same plan starts from it (ADR 26-10-16-423 §8, ADR 26-11-03-986). Whatever
// takes one — a pool's Docker runtime commits a container, a machine pool
// commits a disco-vm VM — starts the provider's base with the agent placed as
// Archive places it, and runs the agent's snapshot command in the box as one
// blocking exec, with a SnapshotPlan on its standard input instead of a
// sandbox's bootstrap. The plan holds the build's proxy client key, and
// behind an edge the edge's credential, so it is never written to the box's
// disk: on a VM anything written there is on the
// disk the snapshot commits, and deleting a file leaves its bytes in free
// blocks. For the same reason the command puts SnapshotDir, where the plan's
// proxy material is laid, on a tmpfs unless it is a mount already (a
// container's is a bind of its taker's). It then provisions the platform and
// harness its pins name with every step blocking, leaves out what a feature
// keeps out of a snapshot, cleans the box of what is any one machine's,
// removes everything under SnapshotDir, writes SealedFile, and reports how it
// went on its exit status and its output. It does not power the box off: the
// taker stops it in order, and snapshots what is left.
//
// The plan is anonymous: it names no sandbox, account, source, secret or
// credential of any sandbox's, and its proxy identity is the build's own, so
// nothing of the sandbox whose create asked for it reaches the snapshot. The
// one credential it carries besides its own key is the pool's: behind an
// edge, the token the pool's sandboxes share for its listener (ADR
// 26-11-16-619 §3), which reaches that listener and nothing else.
const (
	// SnapshotDir holds what the plan's runtime config lays: the directory a
	// sandbox's bootstrap is in. It is never on the disk a snapshot keeps (a
	// tmpfs or its taker's bind), and the command empties it before it
	// returns.
	SnapshotDir = sandboxconfig.SandboxConfigDir
	// SnapshotStateFile is where the snapshot's intake keeps the runtime
	// config it applied: under SnapshotDir, never on the root filesystem the
	// snapshot is taken of.
	SnapshotStateFile = SnapshotDir + "/runtime-config.json"
	// SnapshotCommand is the agent's snapshot command, as the taker runs it.
	SnapshotCommand = "snapshot"
	// SealedFile marks a box made from a snapshot: the snapshot command writes
	// it last, onto the filesystem the snapshot keeps. A box that boots its
	// sandbox with it first takes an identity of its own — a new machine ID
	// and SSH host keys — and then removes it, since a boot nobody ran (a
	// provider's own, as it captures or copies the disk) may have written the
	// ones the snapshot cleaned. It is beside SnapshotDir, not in it, and in
	// /etc, where no sandbox volume is ever mounted to hide it.
	SealedFile = "/etc/discobox-sealed"
)

// SnapshotPlan is what a snapshot provisions, and how it reaches its pool.
type SnapshotPlan struct {
	// ID is the build's own identity, which its proxy client certificate
	// names: never a sandbox's.
	ID        string `json:"id"`
	ProjectID string `json:"projectId"`
	PoolID    string `json:"poolId"`
	// Pool is where the pool serves the build: its sandboxes' hop, the name,
	// address and resolver they reach it by included, with no credentials
	// endpoint to ask and no builder to build through.
	Pool sandboxconfig.PoolEndpoints `json:"pool"`
	// Env is the proxy-trust environment the build provisions under, as a
	// sandbox's bootstrap names it in Env and ProxyEnvs.
	Env map[string]string `json:"env,omitempty"`
	// RuntimeConfig carries the build's proxy material, applied by the
	// agent's intake as a delivery would be: its own identity, and behind an
	// edge the edge the pool holds (its address and the pool's credential for
	// it). It holds nothing else.
	RuntimeConfig sandboxconfig.RuntimeConfig `json:"runtimeConfig"`
	// Features turns features off by name, as a sandbox's bootstrap does; it
	// is part of what the snapshot is keyed by.
	Features map[string]sandboxconfig.Feature `json:"features,omitempty"`
	// Warm is set for a second imaging pass over a published plan snapshot.
	Warm *WarmSnapshotPlan `json:"warm,omitempty"`
}

// WarmSnapshotPlan names the account and the single pinned source a build
// may use. The pool origin is addressed by the enclosing plan's identity,
// using the warm source slug. OriginToken is passed only on stdin.
type WarmSnapshotPlan struct {
	Account     sandboxuser.User `json:"account"`
	Target      string           `json:"target"`
	Commit      string           `json:"commit"`
	OriginToken string           `json:"originToken"`
}

const WarmSourceSlug = "warm"

// ValidateWarmPlacement refuses an account or a source target a warm build
// cannot use: an account with no name, numeric ids or absolute home, a target
// outside /workspace, or a home and target that overlap. A pool checks it
// before it asks for a build, so a create it refuses goes the plan
// snapshot's way instead of failing a build per retry.
func ValidateWarmPlacement(account sandboxuser.User, target string) error {
	if account.Name == "" || account.UID == nil || account.GID == nil || !path.IsAbs(account.HomeDirectory) ||
		account.HomeDirectory == "/" || path.Clean(account.HomeDirectory) != account.HomeDirectory ||
		*account.UID < 0 || *account.GID < 0 || account.GroupName != "" {
		return errors.New("snapshot plan: a warm build requires an account name, numeric uid and gid, and an absolute home directory")
	}
	if path.Clean(target) != target || (target != "/workspace" && !strings.HasPrefix(target, "/workspace/")) {
		return errors.New("snapshot plan: a warm build requires a source target in /workspace")
	}
	home := account.HomeDirectory
	if home == target || strings.HasPrefix(home, target+"/") || strings.HasPrefix(target, home+"/") {
		return errors.New("snapshot plan: the warm source target and account home overlap")
	}
	return nil
}

// Validate checks the build's isolation and the single source a warm plan
// can name.
func (p SnapshotPlan) Validate() error {
	switch {
	case strings.TrimSpace(p.ID) == "" || strings.TrimSpace(p.ProjectID) == "" || strings.TrimSpace(p.PoolID) == "":
		return errors.New("snapshot plan: id, projectId and poolId are required")
	case p.Pool.Proxy == "":
		return errors.New("snapshot plan: names no pool proxy")
	case p.Pool.Credentials != "":
		return errors.New("snapshot plan: names a credentials endpoint, and a snapshot is built with no credentials")
	case p.Pool.BuildKit != "":
		return errors.New("snapshot plan: names the pool's builder, and a snapshot builds nothing through it")
	case p.RuntimeConfig.Proxy == nil:
		return errors.New("snapshot plan: carries no proxy material")
	case len(p.RuntimeConfig.SecretEnv) > 0 || len(p.RuntimeConfig.RawSecrets) > 0 || len(p.RuntimeConfig.SecretMetadata) > 0 || len(p.RuntimeConfig.Sources) > 0:
		return errors.New("snapshot plan: its runtime config carries secrets or sources")
	case p.RuntimeConfig.Agent != (sandboxconfig.RuntimeAgent{}):
		return errors.New("snapshot plan: its runtime config carries sandbox agent settings")
	}
	if p.Warm != nil {
		return p.Warm.validate()
	}
	return nil
}

func (w WarmSnapshotPlan) validate() error {
	if err := ValidateWarmPlacement(w.Account, w.Target); err != nil {
		return err
	}
	if _, err := hex.DecodeString(w.Commit); err != nil || (len(w.Commit) != 40 && len(w.Commit) != 64) {
		return errors.New("snapshot plan: a warm build requires a pinned Git commit")
	}
	if strings.TrimSpace(w.OriginToken) == "" {
		return errors.New("snapshot plan: a warm build requires an origin token")
	}
	return nil
}

// ParseSnapshotPlan reads a plan, as the snapshot command takes it on its
// standard input.
func ParseSnapshotPlan(data []byte) (SnapshotPlan, error) {
	var plan SnapshotPlan
	if err := json.Unmarshal(data, &plan); err != nil {
		return SnapshotPlan{}, fmt.Errorf("decode the snapshot plan: %w", err)
	}
	return plan, plan.Validate()
}
