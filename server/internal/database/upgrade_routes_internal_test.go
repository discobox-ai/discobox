package database

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/discobox-ai/discobox/pkg/secretroute"
	"github.com/discobox-ai/discobox/server/internal/model"
)

// The route scan runs on every start, so a pattern it looks for that matches
// a current document reads every row of its column on every start: the first
// filter's "use" matched every binding snapshot, whose own use is a bool. The
// large columns hold bindings, binding snapshots and request parts; written
// as the server writes them, with every route attribute, none matches.
// (A harness config's declared credentials and save-back providers carry a
// "host" of their own, and are read every start: there are a handful.)
func TestRetiredRouteMembersMatchNoCurrentDocument(t *testing.T) {
	routes := []model.SecretRoute{
		{Hosts: []string{"api.github.com"}, Methods: []string{"GET", "POST"}, Paths: []string{"/repos/**"}},
		{Hosts: []string{"*.example.com"}, GraphQL: &secretroute.GraphQL{Operations: []string{"query"}, Fields: []string{"user*"}}},
		{Hosts: []string{"mcp.example.com"}, MCP: &secretroute.MCP{Tools: []string{"use_tool"}}},
		{Hosts: []string{"form.example.com"}, Body: &secretroute.Body{Places: []string{"/api_key", "form:client_secret"}}},
	}
	routes = append(routes, secretroute.RefusingList()...)
	at := time.Now().UTC()
	expires := at.Add(time.Hour)
	receipt := &model.SecretGrantReceipt{BindingID: "bind-1", SecretID: "sec-1", SecretName: "github", SandboxID: "sbx-1", EnvVar: "GH_TOKEN",
		Actor: "user-1", At: at, ExpiresAt: &expires, RouteLists: [][]model.SecretRoute{routes, secretroute.RefusingList()}}
	binding := model.SecretBinding{ID: "bind-1", ProjectID: "project-1", SecretID: "sec-1", TargetKind: model.SecretBindingTargetSandbox,
		TargetID: "sbx-1", Use: true, Delegate: true, EnvName: "GH_TOKEN", Routes: routes, Receipt: receipt, ExpiresAt: &expires}
	part := model.SecretRequestPart{Receipt: receipt, Asked: true, Routes: routes, Outcome: model.SecretRequestPartApproved,
		Grant:    &model.SecretRequestGrant{SecretID: "sec-1", Delivery: "sentinel", Mode: "use", RouteLists: []model.SecretRequestGrantRouteList{{SourceID: "sec-1", Source: "secret", Routes: routes}}},
		Policies: []model.SecretRequestPolicy{{File: "github.json", Name: "github", Digest: "sha256:x", Routes: routes}}}
	for name, document := range map[string]any{
		"binding routes":         binding.Routes,
		"binding snapshot":       binding,
		"receipt":                receipt,
		"request routes":         part.Routes,
		"request grant":          part.Grant,
		"request policies":       part.Policies,
		"secret route lists":     receipt.RouteLists,
		"binding event replaced": &binding,
	} {
		encoded, err := json.Marshal(document)
		if err != nil {
			t.Fatal(err)
		}
		text := strings.ToLower(string(encoded))
		for _, member := range retiredRouteMembers {
			// SQLite's LIKE ignores ASCII case, so match as it does.
			if strings.Contains(text, strings.ToLower(member)) {
				t.Errorf("%s %s matches %s, so the scan would read it on every start", name, encoded, member)
			}
		}
	}
}
