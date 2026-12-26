package sandboxruntime

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"aidanwoods.dev/go-paseto"
	cerrdefs "github.com/containerd/errdefs"
	"github.com/moby/moby/client"

	"github.com/discobox-ai/discobox/pkg/agentlayer"
	"github.com/discobox-ai/discobox/pkg/fsdurable"
	"github.com/discobox-ai/discobox/pkg/sandboxconfig"
	"github.com/discobox-ai/discobox/pool-agent/proxyagent"
)

// The runtime-config document is the dynamic half of what a sandbox is: what
// can change while it exists — its secrets, its proxy credential, the pool's
// idle timeout, and whether its sources are delivered. The pool decides it,
// keeps its own record of the decision, and delivers it to the sandbox agent's
// intake, which converges on it (ADR 0126 §3, ADR 26-10-08-127). The static
// half is the bootstrap, sandbox.json, placed once before the container exists
// and never rewritten.
//
// Nothing here writes into a sandbox's volumes. The record lives in the
// sandbox's tree beside — never inside — what the sandbox mounts, so it
// survives archiving and leaves with a delete, and it is the pool's own: what
// the sandbox has applied is learned by asking it.

const (
	// runtimeConfigRecordName is the pool's record of the document it has
	// decided for a sandbox, in the sandbox's tree root.
	runtimeConfigRecordName = "runtime-config.json"

	// runtimeConfigTokenTTL bounds a pool-signed token. Each call signs its
	// own, so it only has to outlive one request.
	runtimeConfigTokenTTL = 5 * time.Minute
	// poolTokenClockSkew is how far a pool-signed token's issued-at and
	// not-before are backdated: the sandbox agent that checks it may run on
	// another machine's clock (an archil or VM sandbox), and a clock that
	// trails the pool's by up to this much still takes it.
	poolTokenClockSkew = time.Minute
	// runtimeConfigCallTimeout bounds one delivery, which includes the sandbox
	// starting the units the material it carries feeds.
	runtimeConfigCallTimeout = 2 * time.Minute

	// sandboxAgentAudience is the audience every sandbox-agent token carries,
	// as the sandbox agent requires it (sandbox-agent/server).
	sandboxAgentAudience = "sandbox-agent"

	// sandboxLabelRuntimeConfig marks a container whose bootstrap names this
	// pool's key, so its sandbox agent takes the pool's runtime-config
	// documents. A container without it was built from a bootstrap that did
	// not, and runs on the files staged for it before then until a create
	// replaces it (containerSpecDrifted).
	sandboxLabelRuntimeConfig = "discobox.runtime_config"
)

// ErrRuntimeConfigUnsupported is a sandbox agent with no runtime-config intake:
// an image built on a base from before it existed. The pool does not stage
// files around it (ADR 26-10-08-127 §7).
var ErrRuntimeConfigUnsupported = errors.New("the sandbox's image predates the runtime-config intake; rebuild it on a current discobox base")

// ErrRuntimeConfigRefused is a sandbox agent that answered a delivery with a
// refusal no retry can change: the pool's token not accepted (an image whose
// agent predates pool-signed delivery, ADR 26-10-08-127 §3), or the document
// itself refused.
var ErrRuntimeConfigRefused = errors.New("the sandbox refused the pool's runtime config")

// runtimeConfigRecord is the record file: the document as decided, without the
// client key and the SOCKS credential, which the pool derives from its own
// material and adds when it delivers.
type runtimeConfigRecord struct {
	Document sandboxconfig.RuntimeConfig `json:"document"`
	// SOCKSCredentialDigest is a digest of the SOCKS credential the document
	// carried, which the record leaves out: a credential that changed (the
	// pool's credential key replaced) is then a new revision, which the next
	// poll delivers, though nothing else in the document changed.
	SOCKSCredentialDigest string `json:"socksCredentialDigest,omitempty"`
}

// socksCredentialDigest is what the record keeps of doc's SOCKS credential:
// enough to see it change, never enough to present it.
func socksCredentialDigest(doc sandboxconfig.RuntimeConfig) string {
	if doc.Proxy == nil || doc.Proxy.SOCKSCredential == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(doc.Proxy.SOCKSCredential))
	return hex.EncodeToString(sum[:8])
}

func (r *sandboxCore) runtimeConfigRecordPath(sandboxID string) string {
	return filepath.Join(r.sandboxRoot(sandboxID), runtimeConfigRecordName)
}

// runtimeConfigLock serializes deciding and delivering one sandbox's document,
// so two deliveries cannot each take the other's revision.
func (r *sandboxCore) runtimeConfigLock(sandboxID string) *sync.Mutex {
	actual, _ := r.runtimeConfigLocks.LoadOrStore(sandboxID, &sync.Mutex{})
	lock, _ := actual.(*sync.Mutex)
	return lock
}

// readRuntimeConfig is the record of the decided document, which comes
// without the client key or the SOCKS credential and carries the credential's
// digest beside it, and false when nothing has been decided for the sandbox
// yet.
func (r *sandboxCore) readRuntimeConfig(sandboxID string) (runtimeConfigRecord, bool, error) {
	data, err := os.ReadFile(r.runtimeConfigRecordPath(sandboxID))
	if errors.Is(err, fs.ErrNotExist) {
		return runtimeConfigRecord{}, false, nil
	}
	if err != nil {
		return runtimeConfigRecord{}, false, err
	}
	var record runtimeConfigRecord
	if err := json.Unmarshal(data, &record); err != nil {
		return runtimeConfigRecord{}, false, fmt.Errorf("decode %s: %w", runtimeConfigRecordName, err)
	}
	return record, true, nil
}

func (r *sandboxCore) writeRuntimeConfig(sandboxID string, doc sandboxconfig.RuntimeConfig) error {
	data, err := json.MarshalIndent(runtimeConfigRecord{
		Document:              doc.WithoutPrivateKeys(),
		SOCKSCredentialDigest: socksCredentialDigest(doc),
	}, "", "  ")
	if err != nil {
		return err
	}
	path := r.runtimeConfigRecordPath(sandboxID)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	// The record names sentinels, never resolved values, but it is still the
	// pool's alone: WriteFile writes it 0600.
	return fsdurable.WriteFile(path, data, 0o600)
}

// decideRuntimeConfig settles the sandbox's document: the record as it stands
// with change applied to it, the parts the pool owns outright — the idle
// timeout, the proxy material and its sources' origin tokens — as they are
// now, and the parts read from the pool's other records — the raw secrets
// SecretsFile holds, the secret environment and metadata records. A document that differs
// from the record is a new revision; one that does not keeps the record's, so
// deciding again is free and delivering it again is a retry. The returned
// document carries the client key; the record does not. The caller holds
// runtimeConfigLock.
//
// Deciding issues the sandbox's proxy material and writes the record, so it is
// refused for a sandbox whose tree this pool does not hold or holds archived: a
// late caller must not put back what a delete or an archive just took away.
func (r *sandboxCore) decideRuntimeConfig(sandboxID string, change func(*sandboxconfig.RuntimeConfig)) (sandboxconfig.RuntimeConfig, error) {
	switch {
	case !r.hostsSandbox(sandboxID):
		return sandboxconfig.RuntimeConfig{}, ErrNotFound
	case r.isArchived(sandboxID):
		return sandboxconfig.RuntimeConfig{}, ErrArchived
	}
	record, ok, err := r.readRuntimeConfig(sandboxID)
	if err != nil {
		return sandboxconfig.RuntimeConfig{}, err
	}
	recorded := record.Document
	// A copy, so a change that edits a map or a source in place is still a
	// change when compared with the record.
	next, err := cloneRuntimeConfig(recorded)
	if err != nil {
		return sandboxconfig.RuntimeConfig{}, err
	}
	if change != nil {
		change(&next)
	}
	next.Agent = sandboxconfig.RuntimeAgent{ControlPlanePower: r.handsOverPower(sandboxID, recorded)}
	// The SSH part of the document, its identities and the proxy's SSH CA
	// and the sandbox's SOCKS credential, goes only to an agent that said it takes it (ADR 26-12-12-398): an
	// older one's decoder refuses a field it does not know. Until this
	// agent's first poll says, the record's own answer stands.
	takes, known := r.sshIdentitiesTaken.Load(sandboxID)
	takesSSH := takes == true || (!known && (recorded.SSHIdentities != nil || (recorded.Proxy != nil && recorded.Proxy.SSHCA != "")))
	// SecretsFile is pool-wide and large: one read serves both of its parts,
	// and none is made for an agent that takes neither.
	secrets := sync.OnceValues(func() (proxyagent.PoolSecrets, error) {
		return proxyagent.ReadPoolSecrets(r.root, r.projectID, r.poolID)
	})
	if takesSSH {
		held, err := secrets()
		if err != nil {
			return sandboxconfig.RuntimeConfig{}, err
		}
		next.SSHIdentities = held.SSHIdentities(sandboxID)
	} else {
		next.SSHIdentities = nil
	}
	if next.RawSecrets, err = r.rawSecretsOf(sandboxID, recorded, secrets); err != nil {
		return sandboxconfig.RuntimeConfig{}, err
	}
	if next.SecretMetadata, err = r.secretMetadataOf(sandboxID, recorded); err != nil {
		return sandboxconfig.RuntimeConfig{}, err
	}
	if next.SecretEnv, err = r.secretEnvOf(sandboxID, next.SecretEnv); err != nil {
		return sandboxconfig.RuntimeConfig{}, err
	}
	if r.sandboxIdleTimeout > 0 {
		next.Agent.IdleTimeout = r.sandboxIdleTimeout.String()
	}
	material, err := proxyagent.EnsureSandboxMaterial(r.root, r.projectID, r.poolID, sandboxID)
	if err != nil {
		return sandboxconfig.RuntimeConfig{}, err
	}
	proxy := material.Proxy
	if !takesSSH {
		proxy.SSHCA, proxy.SOCKSCredential = "", ""
	}
	if r.poolEdge != nil {
		// Read as it is now: a renewed credential, or an address the pool's
		// host moved to, is a new revision, which the next poll delivers.
		proxy.Edge = r.poolEdge()
		// No address yet (the agent just started and its first lookup
		// failed): the one the sandbox holds still reaches the pool, since
		// the edge routes by name, and an empty one has it resolve a name
		// its fence may not let it.
		if held := recorded.Proxy; proxy.Edge.Address == "" && held != nil && held.Edge != nil {
			proxy.Edge.Address = held.Edge.Address
		}
	}
	next.Proxy = &proxy
	// Renewed for an agent its bootstrap told to serve TLS, which is new
	// enough to know the field (ADR 26-10-29-481 §3).
	serves, err := r.agentServesTLS(sandboxID)
	if err != nil {
		return sandboxconfig.RuntimeConfig{}, err
	}
	if serves {
		keypair := material.Agent
		next.Agent.TLS = &keypair
	}
	if err := r.refreshOriginTokens(sandboxID, &next); err != nil {
		return sandboxconfig.RuntimeConfig{}, err
	}
	next.Revision = recorded.Revision
	if !ok || !next.WithoutPrivateKeys().SameDocument(recorded.WithoutPrivateKeys()) || socksCredentialDigest(next) != record.SOCKSCredentialDigest {
		next.Revision = recorded.Revision + 1
		if err := r.writeRuntimeConfig(sandboxID, next); err != nil {
			return sandboxconfig.RuntimeConfig{}, fmt.Errorf("record runtime config: %w", err)
		}
	}
	return next, nil
}

// handsOverPower is whether the document hands the sandbox's power to the
// control plane: what its status last advertised, or, before the poll has
// reached it since this agent started, what the recorded document already
// said — so a pool agent's restart does not take the power back and give it
// again (ADR 26-10-16-337 §8).
func (r *sandboxCore) handsOverPower(sandboxID string, recorded sandboxconfig.RuntimeConfig) bool {
	if advertised, ok := r.powerHandover.Load(sandboxID); ok {
		if handed, ok := advertised.(bool); ok {
			return handed
		}
	}
	return recorded.Agent.ControlPlanePower
}

// Advertised is what a sandbox's status says its agent takes, which decides
// the fields its runtime-config document may carry.
type Advertised struct {
	// ManagedSkillsRevision is nil on agents without managed skills support.
	ManagedSkillsRevision *int64
	// ControlPlanePower: the pool may hand its power to the control plane
	// (ADR 26-10-16-337 §8).
	ControlPlanePower bool
	SSHIdentities     bool
	// RawSecrets: it takes the names of its raw secrets, and asks the pool
	// for their values (ADR 26-10-27-840).
	RawSecrets bool
	// SecretMetadata: it takes each secret-bound variable's recorded scopes
	// and plan (ADR 26-12-03-730).
	SecretMetadata bool
	// SignIns: it takes what that metadata says of a sign-in (ADR
	// 26-12-15-359 §5).
	SignIns bool
}

// rawSecretsOf is the document's raw secrets, variable to delivery: the raw
// sentinels SecretsFile holds for the sandbox, for an agent that takes them —
// what its status last advertised, or, before the poll has reached it since
// this agent started, whether the recorded document already carried them.
// Never a value; the sandbox asks for those.
func (r *sandboxCore) rawSecretsOf(sandboxID string, recorded sandboxconfig.RuntimeConfig, secrets func() (proxyagent.PoolSecrets, error)) (map[string]string, error) {
	takes := recorded.RawSecrets != nil
	if advertised, ok := r.rawSecretsTaken.Load(sandboxID); ok {
		takes, _ = advertised.(bool)
	}
	if !takes {
		return nil, nil
	}
	held, err := secrets()
	if err != nil {
		return nil, err
	}
	raw := held.RawSentinels(sandboxID)
	if len(raw) == 0 {
		return nil, nil
	}
	out := make(map[string]string, len(raw))
	for _, entry := range raw {
		out[entry.EnvName] = entry.Delivery
	}
	return out, nil
}

// recordRuntimeConfig settles a change to the sandbox's document without
// delivering it, for a sandbox whose agent is not up to take it: the next
// start delivers what is recorded.
func (r *sandboxCore) recordRuntimeConfig(sandboxID string, change func(*sandboxconfig.RuntimeConfig)) error {
	lock := r.runtimeConfigLock(sandboxID)
	lock.Lock()
	defer lock.Unlock()
	_, err := r.decideRuntimeConfig(sandboxID, change)
	return err
}

// noteHealth records what an answer to the /healthz probe says the agent
// takes. An agent never heard from counts as older (ADR 26-12-15-359 §5),
// unless the document recorded for it carried a sign-in (secretMetadataOf).
// A probe that got no answer, from an agent too busy to give one, leaves
// what its status last said: forgetting it would take the sign-in out of a
// running box until its next status.
func (r *sandboxCore) noteHealth(sandboxID string, health agentlayer.Health, err error) {
	if err != nil {
		return
	}
	r.signInsTaken.Store(sandboxID, health.SignIns)
	if health.SignIns {
		// An agent that takes sign-ins takes the metadata they ride in.
		r.secretMetadataTaken.Store(sandboxID, true)
	}
}

// deliverRuntimeConfig settles the sandbox's document, change applied, and
// delivers it to the sandbox agent. A container from before the bootstrap named
// the pool's key is left as it is (sandboxLabelRuntimeConfig).
func (r *sandboxCore) deliverRuntimeConfig(ctx context.Context, sandboxID string, change func(*sandboxconfig.RuntimeConfig)) error {
	lock := r.runtimeConfigLock(sandboxID)
	lock.Lock()
	defer lock.Unlock()
	var snapshot *sandboxconfig.PublishedSandboxRuntime
	// Optional intent must not hold base runtime configuration at boot or
	// resume. Only attach freshly confirmed intent to a compatible agent.
	//
	// The same answer says whether the agent takes sign-ins: a box's first
	// harness launch has to see them, and this is before its first status.
	metadata, err := r.readSecretMetadata(sandboxID)
	if err != nil {
		return err
	}
	if r.getRuntimeIntent != nil || sandboxconfig.HasSignIn(metadata) {
		probe, cancel := context.WithTimeout(ctx, 3*time.Second)
		dial, err := r.boxes.SandboxDialer(probe, sandboxID, SandboxAgentPort)
		var health agentlayer.Health
		if err == nil {
			health, err = sandboxAgentHealth(probe, dial)
		}
		cancel()
		r.noteHealth(sandboxID, health, err)
		if err == nil && health.ManagedSkills && r.getRuntimeIntent != nil {
			snapshot, err = r.refreshRuntimeIntent(ctx, sandboxID, false)
		}
		if err != nil {
			slog.WarnContext(ctx, "defer sandbox runtime intent until convergence", "sandboxId", sandboxID, "error", err)
		}
	}
	doc, err := r.decideRuntimeConfig(sandboxID, func(next *sandboxconfig.RuntimeConfig) {
		if change != nil {
			change(next)
		}
		if r.getRuntimeIntent != nil && snapshot == nil {
			next.ManagedSkills = nil
			next.SourceResets = nil
		}
		mergeRuntimeIntent(next, snapshot)
	})
	if err != nil {
		return err
	}
	return r.sendToTakingSandbox(ctx, sandboxID, doc)
}

// ConvergeRuntimeConfig delivers the sandbox's document when the revision its
// agent reports applying is not the one decided, deciding it again
// first so a changed idle timeout or renewed material reaches a sandbox that is
// already running. It is how a delivery that did not land is repaired: the
// pool converges on what the sandbox says it applied, never on having sent it.
//
// It also settles the sources of a running sandbox no create is waiting on
// (settleConverged), which is how a sandbox that was started rather than
// created — unarchived, imported — comes to have its sources delivered.
//
// It steps aside for anything holding the sandbox's power lock — a create, a
// start, an archive, a delete — rather than waiting on it or racing it: the
// boot that work ends in delivers for itself, and the next poll looks again.
func (r *sandboxCore) ConvergeRuntimeConfig(ctx context.Context, sandboxID string, applied int64, advertised Advertised) error {
	r.powerHandover.Store(sandboxID, advertised.ControlPlanePower)
	r.rawSecretsTaken.Store(sandboxID, advertised.RawSecrets)
	r.sshIdentitiesTaken.Store(sandboxID, advertised.SSHIdentities)
	r.secretMetadataTaken.Store(sandboxID, advertised.SecretMetadata)
	r.signInsTaken.Store(sandboxID, advertised.SignIns)
	unlock, locked, err := r.tryLockPower(sandboxID, "runtime-config convergence")
	if err != nil || !locked {
		return err
	}
	defer unlock()
	takes, err := r.boxes.takesRuntimeConfig(ctx, sandboxID)
	if err != nil || !takes {
		return err
	}
	doc, err := r.convergeDocument(ctx, sandboxID, applied, advertised.ManagedSkillsRevision)
	if err != nil {
		return err
	}
	// A sandbox that was started rather than created has nobody waiting to
	// settle its sources, so the poll does (settleConverged).
	if doc.SourcesDelivered() {
		return nil
	}
	sb, err := r.boxes.GetSandbox(ctx, sandboxID)
	if err != nil || sb.Status != StatusRunning {
		return err
	}
	return r.settleConverged(ctx, sb)
}

// convergeDocument decides the sandbox's document again and delivers it when
// the revision the sandbox reports applying is not the one decided, and
// returns the document decided.
func (r *sandboxCore) convergeDocument(ctx context.Context, sandboxID string, applied int64, skillsApplied *int64) (sandboxconfig.RuntimeConfig, error) {
	lock := r.runtimeConfigLock(sandboxID)
	lock.Lock()
	defer lock.Unlock()
	var snapshot *sandboxconfig.PublishedSandboxRuntime
	if skillsApplied != nil {
		var err error
		snapshot, err = r.refreshRuntimeIntent(ctx, sandboxID, true)
		if err != nil {
			slog.WarnContext(ctx, "refresh managed skills", "sandboxId", sandboxID, "error", err)
		}
	}
	doc, err := r.decideRuntimeConfig(sandboxID, func(next *sandboxconfig.RuntimeConfig) {
		if skillsApplied == nil {
			next.ManagedSkills = nil
			next.SourceResets = nil
		}
		mergeRuntimeIntent(next, snapshot)
	})
	if err != nil {
		return sandboxconfig.RuntimeConfig{}, err
	}
	// Only an equal revision is converged. A sandbox ahead of the record —
	// the record lost, or the sandbox moved here with its kept document — is
	// delivered to as well, so putRuntimeConfig can learn its revision, move
	// the record past it, and deliver what the pool decides now.
	if applied == doc.Revision && (doc.ManagedSkills == nil || skillsApplied == nil || *skillsApplied >= doc.ManagedSkills.Revision) {
		return doc, nil
	}
	dial, err := r.boxes.SandboxDialer(ctx, sandboxID, SandboxAgentPort)
	if err != nil {
		return sandboxconfig.RuntimeConfig{}, err
	}
	return doc, r.putRuntimeConfig(ctx, dial, sandboxID, doc)
}

// sendToTakingSandbox delivers doc to a sandbox whose container takes runtime
// config. One that does not is from before the bootstrap named the pool's key:
// what was decided is recorded, and reaches it when its next start rebuilds it
// (retireContainerWithoutRuntimeConfig).
func (r *sandboxCore) sendToTakingSandbox(ctx context.Context, sandboxID string, doc sandboxconfig.RuntimeConfig) error {
	takes, err := r.boxes.takesRuntimeConfig(ctx, sandboxID)
	if err != nil {
		return err
	}
	if !takes {
		slog.InfoContext(ctx, "sandbox container predates runtime-config delivery; the change reaches it when its next start rebuilds it", "sandboxId", sandboxID, "revision", doc.Revision)
		return nil
	}
	dial, err := r.boxes.SandboxDialer(ctx, sandboxID, SandboxAgentPort)
	if err != nil {
		return err
	}
	return r.putRuntimeConfig(ctx, dial, sandboxID, doc)
}

// takesRuntimeConfig reports whether the sandbox's container was built from a
// bootstrap that names this pool's key.
func (r *DockerSandboxRuntime) takesRuntimeConfig(ctx context.Context, sandboxID string) (bool, error) {
	sb, err := r.GetSandbox(ctx, sandboxID)
	if err != nil {
		return false, err
	}
	return r.containerTakesRuntimeConfig(ctx, sb.ID)
}

func (r *DockerSandboxRuntime) containerTakesRuntimeConfig(ctx context.Context, containerID string) (bool, error) {
	inspect, err := r.client.ContainerInspect(ctx, containerID, client.ContainerInspectOptions{})
	if err != nil {
		if cerrdefs.IsNotFound(err) {
			return false, ErrNotFound
		}
		return false, err
	}
	if inspect.Container.Config == nil {
		return false, nil
	}
	return inspect.Container.Config.Labels[sandboxLabelRuntimeConfig] != "", nil
}

// putRuntimeConfig delivers doc. The sandbox answers with the document it holds:
// doc itself, or a newer one when the pool's record has fallen behind what the
// sandbox kept — a record lost with the pool's state, or a sandbox moved here
// with its kept document. A conflict is the same thing seen from the other
// side, a revision already spent on another document. Either way the record
// moves past the sandbox's and the document goes again, once.
func (r *sandboxCore) putRuntimeConfig(ctx context.Context, dial *Dialer, sandboxID string, doc sandboxconfig.RuntimeConfig) error {
	for attempt := 0; ; attempt++ {
		held, conflict, err := r.sendRuntimeConfig(ctx, dial, sandboxID, doc)
		if err != nil {
			return err
		}
		if !conflict && held.Revision <= doc.Revision {
			return nil
		}
		if attempt > 0 {
			return fmt.Errorf("sandbox %s holds runtime config revision %d, past the pool's %d, after one advance", sandboxID, held.Revision, doc.Revision)
		}
		doc.Revision = max(doc.Revision, held.Revision) + 1
		if err := r.writeRuntimeConfig(sandboxID, doc); err != nil {
			return fmt.Errorf("record runtime config: %w", err)
		}
	}
}

// sendRuntimeConfig makes one PUT. It returns the document the sandbox holds,
// or reports a conflict.
func (r *sandboxCore) sendRuntimeConfig(ctx context.Context, dial *Dialer, sandboxID string, doc sandboxconfig.RuntimeConfig) (sandboxconfig.RuntimeConfig, bool, error) {
	ctx, cancel := context.WithTimeout(ctx, runtimeConfigCallTimeout)
	defer cancel()
	token, err := r.poolToken(sandboxID, sandboxconfig.RuntimeConfigScope)
	if err != nil {
		return sandboxconfig.RuntimeConfig{}, false, err
	}
	body, err := json.Marshal(doc)
	if err != nil {
		return sandboxconfig.RuntimeConfig{}, false, err
	}
	target := HTTPURL(SandboxAgentPort, fmt.Sprintf("/api/projects/%s/sandboxes/%s/runtime-config", r.projectID, sandboxID))
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, target.String(), bytes.NewReader(body))
	if err != nil {
		return sandboxconfig.RuntimeConfig{}, false, err
	}
	req.Header.Set("Content-Type", "application/json")
	// Ask before sending the document. A refusal the agent answers before
	// reading the body (its auth, or an agent with no intake) then arrives with
	// nothing unread on the connection; without it, a document past the 256 KiB
	// net/http drains on its own is closed over unread bytes, and the reset can
	// reach the pool in place of the refusal (#106). The transport waits for the
	// agent's answer as long as the call may take, not the second it would send
	// the body after anyway: a loaded agent is when the reset happens, and an
	// agent that accepts sends the go-ahead as soon as it reads.
	req.Header.Set("Expect", "100-continue")
	// The connection is no credential: the sandbox agent decides on this token
	// alone, whatever carried it (ADR 0126 §5).
	req.Header.Set("Authorization", "Bearer "+token)
	transport := dial.Transport()
	transport.ExpectContinueTimeout = runtimeConfigCallTimeout
	resp, err := (&http.Client{Transport: transport}).Do(req)
	if err != nil {
		return sandboxconfig.RuntimeConfig{}, false, fmt.Errorf("deliver runtime config to sandbox %s: %w", sandboxID, err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return sandboxconfig.RuntimeConfig{}, false, err
	}
	switch resp.StatusCode {
	case http.StatusOK:
		var held sandboxconfig.RuntimeConfig
		if err := json.Unmarshal(data, &held); err != nil {
			return sandboxconfig.RuntimeConfig{}, false, fmt.Errorf("decode the runtime config sandbox %s holds: %w", sandboxID, err)
		}
		return held, false, nil
	case http.StatusConflict:
		return sandboxconfig.RuntimeConfig{}, true, nil
	case http.StatusNotFound:
		return sandboxconfig.RuntimeConfig{}, false, fmt.Errorf("sandbox %s: %w", sandboxID, ErrRuntimeConfigUnsupported)
	case http.StatusBadRequest, http.StatusUnauthorized, http.StatusForbidden, http.StatusUnprocessableEntity:
		return sandboxconfig.RuntimeConfig{}, false, fmt.Errorf("sandbox %s: %w: status %d: %s", sandboxID, ErrRuntimeConfigRefused, resp.StatusCode, strings.TrimSpace(string(data)))
	default:
		return sandboxconfig.RuntimeConfig{}, false, fmt.Errorf("deliver runtime config to sandbox %s: status %d: %s", sandboxID, resp.StatusCode, strings.TrimSpace(string(data)))
	}
}

// poolToken signs a token with the pool's identity key, which the sandbox's
// bootstrap names: one pool-only scope and nothing else, for this sandbox and
// pool — runtime-config for a delivery (ADR 26-10-08-127 §3), autostop-confirm
// for the confirmation a power-down asks for (ADR 26-10-16-337 §5).
func (r *sandboxCore) poolToken(sandboxID, scope string) (string, error) {
	if len(r.identityKey) != ed25519.PrivateKeySize {
		return "", errors.New("the pool has no identity key to sign a sandbox-agent token with")
	}
	secretKey, err := paseto.NewV4AsymmetricSecretKeyFromEd25519(r.identityKey)
	if err != nil {
		return "", err
	}
	now := time.Now().UTC()
	token := paseto.NewToken()
	token.SetAudience(sandboxAgentAudience)
	// Both backdated: the sandbox agent checks both as "not in the future"
	// (paseto's ValidAt), so backdating only the not-before tolerates no skew
	// at all. A sandbox whose clock trailed the pool's by a fraction of a
	// second refused a token issued in the second after its own, which is
	// how an archil box's create failed reading its project layer (#2067).
	token.SetIssuedAt(now.Add(-poolTokenClockSkew))
	token.SetNotBefore(now.Add(-poolTokenClockSkew))
	token.SetExpiration(now.Add(runtimeConfigTokenTTL))
	token.SetString("project_id", r.projectID)
	token.SetString("pool_id", r.poolID)
	token.SetString("sandbox_id", sandboxID)
	if err := token.Set("scopes", []string{scope}); err != nil {
		return "", err
	}
	return token.V4Sign(secretKey, nil), nil
}

// poolPublicKey is the public half of the pool's identity key, as the
// bootstrap carries it; empty when the runtime has no key.
func (r *sandboxCore) poolPublicKey() string {
	if len(r.identityKey) != ed25519.PrivateKeySize {
		return ""
	}
	public, _ := r.identityKey.Public().(ed25519.PublicKey)
	return encodePublicKey(public)
}

// logRuntimeConfigFailure records a delivery that did not land. The status
// poll converges on the revision the sandbox reports, so a delivery that fails
// here is retried there; an agent with no intake, or one that refuses the
// pool's delivery outright, is an error a caller has to see, since no retry
// makes that sandbox usable.
func logRuntimeConfigFailure(ctx context.Context, sandboxID string, err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, ErrRuntimeConfigUnsupported) || errors.Is(err, ErrRuntimeConfigRefused) {
		return err
	}
	slog.WarnContext(ctx, "deliver sandbox runtime config; the status poll will retry", "sandboxId", sandboxID, "error", err)
	return nil
}

// cloneStringMap is a copy of in as a plain map, nil for an empty one, so a
// document never shares a map with the request it was decided from.
func cloneStringMap[M ~map[string]string](in M) map[string]string {
	if len(in) == 0 {
		return nil
	}
	out := make(map[string]string, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}

func cloneRuntimeConfig(doc sandboxconfig.RuntimeConfig) (sandboxconfig.RuntimeConfig, error) {
	data, err := json.Marshal(doc)
	if err != nil {
		return sandboxconfig.RuntimeConfig{}, err
	}
	var out sandboxconfig.RuntimeConfig
	err = json.Unmarshal(data, &out)
	return out, err
}

// encodePublicKey is an Ed25519 public key as the sandbox agent reads one from
// its bootstrap: standard base64.
func encodePublicKey(key ed25519.PublicKey) string {
	return base64.StdEncoding.EncodeToString(key)
}

func (r *sandboxCore) refreshRuntimeIntent(ctx context.Context, sandboxID string, conditional bool) (*sandboxconfig.PublishedSandboxRuntime, error) {
	if r.getRuntimeIntent == nil {
		return nil, nil
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	var known int64
	if conditional {
		record, _, err := r.readRuntimeConfig(sandboxID)
		if err != nil {
			return nil, err
		}
		if record.Document.ManagedSkills != nil {
			known = record.Document.ManagedSkills.Revision
		}
	}
	snapshot, err := r.getRuntimeIntent(ctx, sandboxID, known)
	if err != nil {
		return nil, fmt.Errorf("read desired skills for sandbox %s: %w", sandboxID, err)
	}
	return &snapshot, nil
}

func mergeRuntimeIntent(next *sandboxconfig.RuntimeConfig, snapshot *sandboxconfig.PublishedSandboxRuntime) {
	if snapshot == nil {
		return
	}
	if snapshot.Revision > 0 && (next.ManagedSkills == nil || snapshot.Revision > next.ManagedSkills.Revision) {
		next.ManagedSkills = &snapshot.ManagedSkills
	}
	for slug, reset := range snapshot.SourceResets {
		if reset.Revision > next.SourceResets[slug].Revision {
			if next.SourceResets == nil {
				next.SourceResets = make(map[string]sandboxconfig.SourceReset)
			}
			next.SourceResets[slug] = reset
		}
	}
}
