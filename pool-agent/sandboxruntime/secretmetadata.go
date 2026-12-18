package sandboxruntime

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"

	workerapimodel "github.com/discobox-ai/discobox/pool-agent/api/model"

	"github.com/discobox-ai/discobox/pkg/fsdurable"
	"github.com/discobox-ai/discobox/pkg/sandboxconfig"
)

// secretMetadataRecordName is the pool's record of the per-variable secret
// metadata the control plane last sent for a sandbox (ADR 26-12-03-730), in
// the sandbox's tree root beside file-secrets.json. It is kept apart from the
// runtime-config document because the document carries it only to an agent
// that advertised it: what an older agent is not sent still has to be there
// for the revision that follows its upgrade.
const secretMetadataRecordName = "secret-metadata.json"

func (r *sandboxCore) secretMetadataRecordPath(sandboxID string) string {
	return filepath.Join(r.sandboxRoot(sandboxID), secretMetadataRecordName)
}

// recordSecretMetadata replaces the sandbox's secret metadata record with
// what the control plane sent beside its secret environment.
func (r *sandboxCore) recordSecretMetadata(sandboxID string, metadata map[string]workerapimodel.SecretMetadata) error {
	record := make(map[string]sandboxconfig.SecretMetadata, len(metadata))
	for name, entry := range metadata {
		metadata := sandboxconfig.SecretMetadata{Scopes: entry.Scopes, SubscriptionType: entry.SubscriptionType.Or("")}
		if signIn, ok := entry.SignIn.Get(); ok {
			metadata.SignIn = &sandboxconfig.SecretSignIn{Provider: signIn.Provider, Type: signIn.Type, Claims: signIn.Claims.Or(nil), Displaces: signIn.Displaces}
		}
		record[name] = metadata
	}
	data, err := json.MarshalIndent(record, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(r.sandboxRoot(sandboxID), 0o755); err != nil {
		return fmt.Errorf("record secret metadata: %w", err)
	}
	if err := fsdurable.WriteFile(r.secretMetadataRecordPath(sandboxID), data, 0o600); err != nil {
		return fmt.Errorf("record secret metadata: %w", err)
	}
	return nil
}

// secretMetadataOf is the document's secret metadata, for an agent that takes
// it: what its status last advertised, or, before the poll has reached it
// since this agent started, whether the recorded document already carried it,
// as rawSecretsOf decides. What it says of sign-ins goes only to an agent
// known to take them: what its status or health last said (signInsTaken),
// or, before either has reached it since this agent started, whether the
// recorded document already carried a sign-in, which went only to an agent
// that took it. A pool agent that restarts then keeps a box's sign-in. None
// is nil, so a document without any is the same document whichever agent it
// is for.
func (r *sandboxCore) secretMetadataOf(sandboxID string, recorded sandboxconfig.RuntimeConfig) (map[string]sandboxconfig.SecretMetadata, error) {
	takes := recorded.SecretMetadata != nil
	if advertised, ok := r.secretMetadataTaken.Load(sandboxID); ok {
		takes, _ = advertised.(bool)
	}
	if !takes {
		return nil, nil
	}
	record, err := r.readSecretMetadata(sandboxID)
	if err != nil {
		return nil, err
	}
	signIns := sandboxconfig.HasSignIn(recorded.SecretMetadata)
	if advertised, ok := r.signInsTaken.Load(sandboxID); ok {
		signIns, _ = advertised.(bool)
	}
	if !signIns {
		record = sandboxconfig.WithoutSignIns(record)
	}
	if len(record) == 0 {
		return nil, nil
	}
	return record, nil
}

// readSecretMetadata is the sandbox's secret metadata record, nil when there
// is none.
func (r *sandboxCore) readSecretMetadata(sandboxID string) (map[string]sandboxconfig.SecretMetadata, error) {
	data, err := os.ReadFile(r.secretMetadataRecordPath(sandboxID))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var record map[string]sandboxconfig.SecretMetadata
	if err := json.Unmarshal(data, &record); err != nil {
		return nil, fmt.Errorf("parse %s: %w", secretMetadataRecordName, err)
	}
	return record, nil
}

// secretEnvRecordName is the pool's record of the secret environment the
// control plane last sent for a sandbox, in the sandbox's tree root beside
// secret-metadata.json. A push writes it under the sandbox's proxy-record
// lock alone, and deciding the runtime-config document reads it (ADR
// 26-12-10-861 §3): a push never writes the document's record itself, so a
// decision another agent of a handover makes from an older record cannot
// overwrite what the push sent.
const secretEnvRecordName = "secret-env.json" //nolint:gosec // G101: a file name, not a credential.

func (r *sandboxCore) secretEnvRecordPath(sandboxID string) string {
	return filepath.Join(r.sandboxRoot(sandboxID), secretEnvRecordName)
}

// recordSecretEnv replaces the sandbox's secret environment record.
func (r *sandboxCore) recordSecretEnv(sandboxID string, secretEnv map[string]string) error {
	if secretEnv == nil {
		secretEnv = map[string]string{}
	}
	data, err := json.MarshalIndent(secretEnv, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(r.sandboxRoot(sandboxID), 0o755); err != nil {
		return fmt.Errorf("record secret environment: %w", err)
	}
	if err := fsdurable.WriteFile(r.secretEnvRecordPath(sandboxID), data, 0o600); err != nil {
		return fmt.Errorf("record secret environment: %w", err)
	}
	return nil
}

// secretEnvOf is the document's secret environment: the record's, or, for a
// sandbox a pool from before the record created and nothing has pushed to
// since, held, the one the document being decided already holds. None is
// nil, so a document without any is the same document either way.
func (r *sandboxCore) secretEnvOf(sandboxID string, held map[string]string) (map[string]string, error) {
	data, err := os.ReadFile(r.secretEnvRecordPath(sandboxID))
	if errors.Is(err, fs.ErrNotExist) {
		return held, nil
	}
	if err != nil {
		return nil, err
	}
	var record map[string]string
	if err := json.Unmarshal(data, &record); err != nil {
		return nil, fmt.Errorf("parse %s: %w", secretEnvRecordName, err)
	}
	if len(record) == 0 {
		return nil, nil
	}
	return record, nil
}
