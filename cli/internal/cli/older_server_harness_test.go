package cli

import (
	"testing"

	apiclientgen "github.com/discobox-ai/discobox/api/gen"
)

// A server before harness.providers sent a provider's sign-in on its
// save-back, in a shape without the encoding a sign-in now requires. A
// harness config from it still decodes, so listing harnesses against an
// older server keeps working; the field is read and ignored.
func TestHarnessConfigFromAServerBeforeProvidersDecodes(t *testing.T) {
	raw := `{"id":"hc-1","projectId":"p-1","slug":"copilot","builtIn":true,"name":"Copilot","revision":1,"boundSecrets":0,
	  "hookEvents":null,"createdAt":"2026-12-01T00:00:00Z","updatedAt":"2026-12-01T00:00:00Z",
	  "saveBack":{"version":1,"watch":["a"],"exportCommand":["/x"],"handoffCommand":["/y"],"settings":null,"providers":[
	    {"id":"github","envName":"COPILOT_GITHUB_TOKEN","types":["token"],"signIn":{"account":"GitHub","clientId":"Ov23","tokenUrl":"https://github.com/login/oauth/access_token","flow":{"kind":"device-code","deviceAuthorizationUrl":"https://github.com/login/device/code"}}}]}}`
	var cfg apiclientgen.HarnessConfig
	if err := cfg.UnmarshalJSON([]byte(raw)); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(cfg.Providers) != 0 || len(cfg.SaveBack.Value.Providers) != 1 {
		t.Fatalf("config = %+v", cfg)
	}
}
