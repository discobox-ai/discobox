package cli

import (
	"testing"

	apiclientgen "github.com/discobox-ai/discobox/api/gen"
)

// A server before harness.providers sent a provider's sign-in on its
// save-back, in a shape without the encoding a sign-in now requires, and a
// server that saved a box's harness changes sent them as configuredFiles. A
// harness config from either still decodes, so listing harnesses against an
// older server keeps working, and neither field is read: a box is given the
// person's files over the bundle's.
func TestHarnessConfigFromAnOlderServerDecodes(t *testing.T) {
	raw := `{"id":"hc-1","projectId":"p-1","slug":"copilot","builtIn":true,"name":"Copilot","revision":1,"boundSecrets":0,
	  "hookEvents":null,"createdAt":"2026-12-01T00:00:00Z","updatedAt":"2026-12-01T00:00:00Z",
	  "files":[{"path":"settings.json","content":"{}"}],
	  "configuredFiles":[{"path":"saved.json","content":"{}"}],
	  "saveBack":{"version":1,"watch":["a"],"exportCommand":["/x"],"handoffCommand":["/y"],"settings":null,"providers":[
	    {"id":"github","envName":"COPILOT_GITHUB_TOKEN","types":["token"],"signIn":{"account":"GitHub","clientId":"Ov23","tokenUrl":"https://github.com/login/oauth/access_token","flow":{"kind":"device-code","deviceAuthorizationUrl":"https://github.com/login/device/code"}}}]}}`
	var cfg apiclientgen.HarnessConfig
	if err := cfg.UnmarshalJSON([]byte(raw)); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(cfg.Providers) != 0 || !cfg.SaveBack.Set || !cfg.ConfiguredFiles.Set { //nolint:staticcheck // the deprecated fields an older server sends are what this test decodes
		t.Fatalf("config = %+v", cfg)
	}
	if files := harnessEffectiveFiles(&cfg); len(files) != 1 || files[0].Path != "settings.json" {
		t.Fatalf("files = %+v, want the bundle's alone", files)
	}
}
