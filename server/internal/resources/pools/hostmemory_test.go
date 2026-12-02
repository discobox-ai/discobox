package pools

import (
	"slices"
	"testing"

	"github.com/discobox-ai/discobox/server/internal/sandbox"
)

// Only a provider that declares it runs its pools' VMs on the server's
// machine has its pools carry that machine's memory pressure (ADR
// 26-12-02-595 §2).
func TestPoolVMOnServerHostTypesAreTheProvidersThatDeclareIt(t *testing.T) {
	manager := sandbox.NewProviderManager(nil)
	manager.RegisterProviderDefinition("vz", sandbox.ProviderDefinition{BoxesInPoolVM: true, PoolVMOnServerHost: true})
	manager.RegisterProviderDefinition("libkrun", sandbox.ProviderDefinition{BoxesInPoolVM: true, PoolVMOnServerHost: true})
	manager.RegisterProviderDefinition("docker", sandbox.ProviderDefinition{})
	manager.RegisterProviderDefinition("archil", sandbox.ProviderDefinition{})
	svc := &Service{providers: manager}
	if got, want := svc.poolVMOnServerHostTypes(), []string{"libkrun", "vz"}; !slices.Equal(got, want) {
		t.Fatalf("local VM provider types = %v, want %v", got, want)
	}
	if got := (&Service{}).poolVMOnServerHostTypes(); got != nil {
		t.Fatalf("a service with no providers names %v", got)
	}
}
