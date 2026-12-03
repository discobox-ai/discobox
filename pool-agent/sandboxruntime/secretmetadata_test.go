package sandboxruntime

import (
	"reflect"
	"testing"

	workerclient "github.com/discobox-ai/discobox/pool-agent/api/gen"
	workerapimodel "github.com/discobox-ai/discobox/pool-agent/api/model"

	"github.com/discobox-ai/discobox/pkg/sandboxconfig"
)

// The document carries a sandbox's secret metadata — the scopes and plan its
// bindings were recorded with, never a credential — only to an agent that
// advertised it takes it, and keeps what was recorded until the poll has
// reached it since this agent started (ADR 26-12-03-730).
func TestSecretMetadataGoesOnlyToAnAgentThatTakesIt(t *testing.T) {
	r := runtimeConfigTestRuntime(t)
	if err := r.recordSecretMetadata("sbx_1", map[string]workerapimodel.SecretMetadata{
		"CLAUDE_CODE_OAUTH_TOKEN": {Scopes: []string{"user:inference"}, SubscriptionType: workerclient.NewOptString("max")},
	}); err != nil {
		t.Fatal(err)
	}
	want := map[string]sandboxconfig.SecretMetadata{"CLAUDE_CODE_OAUTH_TOKEN": {Scopes: []string{"user:inference"}, SubscriptionType: "max"}}
	if got, err := r.secretMetadataOf("sbx_1", sandboxconfig.RuntimeConfig{}); err != nil || got != nil {
		t.Fatalf("sent metadata nothing advertised: %v, %v", got, err)
	}
	if got, err := r.secretMetadataOf("sbx_1", sandboxconfig.RuntimeConfig{SecretMetadata: want}); err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("dropped what the recorded document already carried before the poll: %v, %v", got, err)
	}
	r.secretMetadataTaken.Store("sbx_1", true)
	if got, err := r.secretMetadataOf("sbx_1", sandboxconfig.RuntimeConfig{}); err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("secret metadata = %v, %v, want %v", got, err, want)
	}
	r.secretMetadataTaken.Store("sbx_1", false)
	if got, err := r.secretMetadataOf("sbx_1", sandboxconfig.RuntimeConfig{SecretMetadata: want}); err != nil || got != nil {
		t.Fatalf("kept sending metadata to an agent that stopped advertising it: %v, %v", got, err)
	}
	// A delivery with none clears the record.
	r.secretMetadataTaken.Store("sbx_1", true)
	if err := r.recordSecretMetadata("sbx_1", nil); err != nil {
		t.Fatal(err)
	}
	if got, err := r.secretMetadataOf("sbx_1", sandboxconfig.RuntimeConfig{}); err != nil || got != nil {
		t.Fatalf("metadata outlived a delivery without any: %v, %v", got, err)
	}
}
