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
		record[name] = sandboxconfig.SecretMetadata{Scopes: entry.Scopes, SubscriptionType: entry.SubscriptionType.Or("")}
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
// as rawSecretsOf decides. None is nil, so a document without any is the same
// document whichever agent it is for.
func (r *sandboxCore) secretMetadataOf(sandboxID string, recorded sandboxconfig.RuntimeConfig) (map[string]sandboxconfig.SecretMetadata, error) {
	takes := recorded.SecretMetadata != nil
	if advertised, ok := r.secretMetadataTaken.Load(sandboxID); ok {
		takes, _ = advertised.(bool)
	}
	if !takes {
		return nil, nil
	}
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
	if len(record) == 0 {
		return nil, nil
	}
	return record, nil
}
