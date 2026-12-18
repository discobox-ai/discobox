package sandboxruntime

import (
	"context"
	"reflect"
	"testing"

	workerclient "github.com/discobox-ai/discobox/pool-agent/api/gen"
	workerapimodel "github.com/discobox-ai/discobox/pool-agent/api/model"

	"github.com/discobox-ai/discobox/pkg/agentlayer"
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

// What the metadata says of a sign-in goes only to an agent known to take it;
// an unknown one counts as older (ADR 26-12-15-359 §5).
func TestASignInGoesOnlyToAnAgentKnownToTakeIt(t *testing.T) {
	r := runtimeConfigTestRuntime(t)
	if err := r.recordSecretMetadata("sbx_1", map[string]workerapimodel.SecretMetadata{
		"CODEX_OAUTH_TOKEN": {SubscriptionType: workerclient.NewOptString("pro"), SignIn: workerclient.NewOptSecretSignIn(workerclient.SecretSignIn{
			Provider: "openai", Type: "oauth", Displaces: []string{"OPENAI_API_KEY"},
			Claims: workerclient.NewOptSecretSignInClaims(workerclient.SecretSignInClaims{"accountId": "acct-1"})})},
	}); err != nil {
		t.Fatal(err)
	}
	r.secretMetadataTaken.Store("sbx_1", true)
	without := map[string]sandboxconfig.SecretMetadata{"CODEX_OAUTH_TOKEN": {SubscriptionType: "pro"}}
	with := map[string]sandboxconfig.SecretMetadata{"CODEX_OAUTH_TOKEN": {SubscriptionType: "pro", SignIn: &sandboxconfig.SecretSignIn{
		Provider: "openai", Type: "oauth", Claims: map[string]string{"accountId": "acct-1"}, Displaces: []string{"OPENAI_API_KEY"}}}}
	// Before its status or health reaches this agent, a box whose recorded
	// document carried a sign-in has an agent that took one: a pool agent
	// that restarts keeps the box's sign-in. One whose document carried none
	// is not known to take them.
	if got, err := r.secretMetadataOf("sbx_1", sandboxconfig.RuntimeConfig{SecretMetadata: with}); err != nil || !reflect.DeepEqual(got, with) {
		t.Fatalf("to the agent that took the recorded sign-in = %+v, %v", got, err)
	}
	if got, err := r.secretMetadataOf("sbx_1", sandboxconfig.RuntimeConfig{SecretMetadata: without}); err != nil || !reflect.DeepEqual(got, without) {
		t.Fatalf("to an unknown agent = %+v, %v", got, err)
	}
	r.signInsTaken.Store("sbx_1", true)
	if got, err := r.secretMetadataOf("sbx_1", sandboxconfig.RuntimeConfig{}); err != nil || !reflect.DeepEqual(got, with) {
		t.Fatalf("to an agent that takes sign-ins = %+v, %v", got, err)
	}
	r.signInsTaken.Store("sbx_1", false)
	if got, err := r.secretMetadataOf("sbx_1", sandboxconfig.RuntimeConfig{SecretMetadata: with}); err != nil || !reflect.DeepEqual(got, without) {
		t.Fatalf("to an agent that stopped taking them = %+v, %v", got, err)
	}
}

// A probe that gets no answer leaves what the agent last said it takes; one
// that gets an answer records it.
func TestAHealthProbeWithNoAnswerKeepsWhatTheAgentSaid(t *testing.T) {
	r := runtimeConfigTestRuntime(t)
	r.signInsTaken.Store("sbx_1", true)
	r.noteHealth("sbx_1", agentlayer.Health{}, context.DeadlineExceeded)
	if taken, _ := r.signInsTaken.Load("sbx_1"); taken != true {
		t.Fatalf("a probe with no answer forgot the agent takes sign-ins: %v", taken)
	}
	r.noteHealth("sbx_1", agentlayer.Health{OK: true}, nil)
	if taken, _ := r.signInsTaken.Load("sbx_1"); taken != false {
		t.Fatalf("an answer that it does not was not recorded: %v", taken)
	}
	r.noteHealth("sbx_2", agentlayer.Health{}, context.DeadlineExceeded)
	if _, known := r.signInsTaken.Load("sbx_2"); known {
		t.Fatal("a probe with no answer recorded an agent it never heard from")
	}
}
