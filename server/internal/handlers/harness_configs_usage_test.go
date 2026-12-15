package handlers

import (
	"testing"

	apimodel "github.com/discobox-ai/discobox/api/model"
	"github.com/discobox-ai/discobox/pkg/modelusage"
	"github.com/discobox-ai/discobox/server/internal/model"
	services "github.com/discobox-ai/discobox/server/internal/services"
)

// A harness config whose bundle declares usage routes converts to the API
// type: the snapshot is a field the contract names, never one that fails the
// listing carrying it.
func TestAHarnessConfigWithUsageRoutesConverts(t *testing.T) {
	config := model.HarnessConfig{
		ID:        "hc_1",
		ProjectID: "project-1",
		Name:      "claude",
		ImageUsageRoutes: []modelusage.Route{{
			Hosts: []string{"api.anthropic.com"}, Paths: []string{"/v1/messages"}, Format: modelusage.FormatAnthropicMessages,
		}},
	}
	body, err := services.Convert[apimodel.HarnessConfig](&config)
	if err != nil {
		t.Fatalf("Convert: %v", err)
	}
	routes := body.ImageUsageRoutes.Or(nil)
	if len(routes) != 1 || routes[0].Format != modelusage.FormatAnthropicMessages || routes[0].Hosts[0] != "api.anthropic.com" {
		t.Fatalf("imageUsageRoutes = %+v", body.ImageUsageRoutes)
	}
}
