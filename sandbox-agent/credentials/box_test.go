package credentials

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/discobox-ai/discobox/pkg/agentcreds"
	"github.com/discobox-ai/discobox/pkg/sandboxconfig"
	"github.com/discobox-ai/discobox/sandbox-agent/rawsecrets"
)

// heldRaw is a holder that has fetched the raw secrets set names, each
// delivered as set says.
func heldRaw(t *testing.T, set map[string]string) *rawsecrets.Holder {
	t.Helper()
	h := rawsecrets.New(rawsecrets.Config{Dir: filepath.Join(t.TempDir(), "raw"), OnMemory: func(string) error { return nil }})
	h.SetApplied(set)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		h.Run(ctx, func(context.Context) (sandboxconfig.RawSecretsResponse, error) {
			var out sandboxconfig.RawSecretsResponse
			for name, delivery := range set {
				out.Secrets = append(out.Secrets, sandboxconfig.RawSecret{Name: name, Delivery: delivery, Value: "value"})
			}
			return out, nil
		})
	}()
	t.Cleanup(func() { cancel(); <-done })
	waitCtx, stop := context.WithTimeout(context.Background(), 5*time.Second)
	defer stop()
	if err := h.AwaitFetched(waitCtx); err != nil {
		t.Fatal(err)
	}
	return h
}

// A credential the pool reports delivered waits on this sandbox until what it
// hands a process it starts has it: its sentinel in the secret environment,
// the one the pool publishes, or its raw value fetched and held in its
// delivery (ADR 26-12-04-514 §2). A delegation waits on nothing here.
func TestBoxAwaitsWhatItDoesNotHandItsProcessesYet(t *testing.T) {
	raw := heldRaw(t, map[string]string{"DB_PASSWORD": sandboxconfig.RawDeliveryEnv, "KEY_FILE": sandboxconfig.RawDeliveryFile})
	box := Box{SecretEnv: func() map[string]string { return map[string]string{"GH_TOKEN": "S-GH"} }, Raw: raw}
	pool := func(env map[string]string) func() map[string]string { return func() map[string]string { return env } }
	for _, tc := range []struct {
		name       string
		credential agentcreds.Credential
		poolEnv    map[string]string
		awaiting   string
	}{
		{name: "a sentinel the box holds", credential: agentcreds.Credential{EnvVar: "GH_TOKEN"}, poolEnv: map[string]string{"GH_TOKEN": "S-GH"}},
		{name: "a sentinel the pool does not publish", credential: agentcreds.Credential{EnvVar: "GH_TOKEN"}},
		{name: "a variable the box does not hold", credential: agentcreds.Credential{EnvVar: "NPM_TOKEN"}, awaiting: awaitingBoxEnv},
		{name: "a sentinel the box has not been sent", credential: agentcreds.Credential{EnvVar: "GH_TOKEN"}, poolEnv: map[string]string{"GH_TOKEN": "S-NEW"}, awaiting: awaitingBoxEnv},
		{name: "a raw value held", credential: agentcreds.Credential{EnvVar: "DB_PASSWORD", Raw: agentcreds.RawEnv}},
		{name: "a raw file held", credential: agentcreds.Credential{EnvVar: "KEY_FILE", Raw: agentcreds.RawFile}},
		{name: "a raw value held otherwise", credential: agentcreds.Credential{EnvVar: "DB_PASSWORD", Raw: agentcreds.RawFile}, awaiting: awaitingRawFetch},
		{name: "a raw value not fetched", credential: agentcreds.Credential{EnvVar: "OTHER", Raw: agentcreds.RawEnv}, awaiting: awaitingRawFetch},
		{name: "a delegation", credential: agentcreds.Credential{Purpose: agentcreds.PurposeDelegate}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := box.awaiting(tc.credential, pool(tc.poolEnv)); got != tc.awaiting {
				t.Fatalf("awaiting = %q, want %q", got, tc.awaiting)
			}
		})
	}
}
