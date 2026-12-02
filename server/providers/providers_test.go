package providers

import (
	"testing"

	sandbox "github.com/discobox-ai/discobox/server/internal/sandbox"
	"github.com/discobox-ai/discobox/server/providers/digitalocean"
	"github.com/discobox-ai/discobox/server/providers/discovm"
	"github.com/discobox-ai/discobox/server/providers/docker"
	"github.com/discobox-ai/discobox/server/providers/execvm"
	"github.com/discobox-ai/discobox/server/providers/libkrun"
	"github.com/discobox-ai/discobox/server/providers/vz"
	"github.com/discobox-ai/discobox/server/providers/wslc"
)

// The providers that declare their pools' VMs run on the server's machine are
// exactly the ones whose drivers report their VMs HostedHere: vz, libkrun
// and wslc. The two are one fact, read with and without a running driver
// (ADR 26-12-02-595 §2); a provider that set one alone would miss the memory
// warning, or restart a VM a network path silenced.
func TestPoolVMOnServerHostIsTheHostedHereProviders(t *testing.T) {
	for name, tc := range map[string]struct {
		definition sandbox.ProviderDefinition
		local      bool
	}{
		"vz":           {vz.Definition(), true},
		"libkrun":      {libkrun.Definition(), true},
		"wslc":         {wslc.Definition(), true},
		"docker":       {docker.Definition(), false},
		"digitalocean": {digitalocean.Definition(), false},
		"exec":         {execvm.Definition(), false},
		"disco-vm":     {discovm.Definition("archil"), false},
	} {
		if tc.definition.PoolVMOnServerHost != tc.local {
			t.Errorf("%s declares PoolVMOnServerHost %v, want %v", name, tc.definition.PoolVMOnServerHost, tc.local)
		}
	}
}
