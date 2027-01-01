package codexcli

import (
	"encoding/json"
	"os/exec"
	"testing"

	"github.com/discobox-ai/discobox/harness/internal/scripttest"
)

// codex-normalize.cjs turns a ChatGPT login into a sign-in's secret for
// `go tool task dev:nested-codex-auth`, reading the login's token endpoint
// and client from the provider's signIn, where this harness declares them.
func TestNormalizeReadsTheProvidersSignIn(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("Node is required for the Codex login normalizer")
	}
	scripttest.ReadSources(t)
	script := `
const b = (o) => Buffer.from(JSON.stringify(o)).toString("base64url");
const jwt = (c) => b({ alg: "none" }) + "." + b(c) + ".";
const { oauth } = require("./codex-normalize.cjs");
const image = require("./image.json");
const provider = image.harness.providers.find((p) => p.id === "openai");
const out = oauth({ tokens: { access_token: jwt({ exp: 4102444800 }), refresh_token: "r",
  id_token: jwt({ "https://api.openai.com/auth": { chatgpt_plan_type: "plus" } }) } }, provider);
process.stdout.write(JSON.stringify({ secret: out.secret, signIn: provider.signIn }));
`
	cmd := exec.CommandContext(t.Context(), node, "-e", script)
	cmd.Dir = "."
	output, err := cmd.Output()
	if err != nil {
		t.Fatalf("normalize: %v", err)
	}
	var got struct {
		Secret struct {
			TokenURL         string `json:"tokenUrl"`
			ClientID         string `json:"clientId"`
			SubscriptionType string `json:"subscriptionType"`
		} `json:"secret"`
		SignIn struct {
			TokenURL string `json:"tokenUrl"`
			ClientID string `json:"clientId"`
		} `json:"signIn"`
	}
	if err := json.Unmarshal(output, &got); err != nil {
		t.Fatalf("decode %s: %v", output, err)
	}
	if got.Secret.TokenURL == "" || got.Secret.TokenURL != got.SignIn.TokenURL || got.Secret.ClientID != got.SignIn.ClientID || got.Secret.SubscriptionType != "plus" {
		t.Fatalf("secret = %+v, want the signIn's token endpoint and client, and the plan", got.Secret)
	}
}
