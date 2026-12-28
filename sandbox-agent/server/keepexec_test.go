package server

import (
	"testing"

	"github.com/discobox-ai/discobox/sandbox-agent/execs"
	"github.com/discobox-ai/discobox/sandbox-agent/monitors"
	"github.com/discobox-ai/discobox/sandbox-agent/services"
)

func TestKeepExec(t *testing.T) {
	for name, tt := range map[string]struct {
		metadata map[string]string
		want     bool
	}{
		"plain exec":       {nil, false},
		"other metadata":   {map[string]string{"note": "x"}, false},
		"primary terminal": {map[string]string{"harnessId": "claude", "primary": "true"}, true},
		"harness terminal": {map[string]string{"harnessId": "claude"}, true},
		"service":          {map[string]string{services.MetadataServiceID: "web"}, true},
		"monitor":          {map[string]string{monitors.MetadataMonitorName: "ci"}, true},
	} {
		t.Run(name, func(t *testing.T) {
			if got := keepExec(execs.Exec{Metadata: tt.metadata}); got != tt.want {
				t.Fatalf("keepExec = %v, want %v", got, tt.want)
			}
		})
	}
}
