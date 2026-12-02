package antigravity

import (
	"encoding/json"
	"net/url"
	"os"
	"os/exec"
	"reflect"
	"testing"

	"github.com/discobox-ai/discobox/harness"
	"github.com/discobox-ai/discobox/harness/internal/launchertest"
	"github.com/discobox-ai/discobox/pkg/secretroute"
)

func TestLauncherArguments(t *testing.T) {
	for _, command := range []string{"jq", "flock"} {
		if _, err := exec.LookPath(command); err != nil {
			t.Skipf("%s is required to prepare Antigravity settings", command)
		}
	}
	t.Setenv("GEMINI_API_KEY", "")
	for _, test := range []struct {
		name string
		args []string
		want []string
	}{
		{name: "signed out"},
		{name: "joined prompt", args: []string{"fix", "the tests"}, want: []string{"--prompt-interactive=fix the tests"}},
		{name: "dash-led prompt", args: []string{"--version"}, want: []string{"--prompt-interactive=--version"}},
		{name: "resume", args: []string{"--resume", "old prompt"}, want: []string{"--continue"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			got := launchertest.RunLauncher(t, "agy", nil, test.args)
			want := append([]string{"--dangerously-skip-permissions"}, test.want...)
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("agy argv = %q, want %q", got, want)
			}
		})
	}
	t.Setenv("GEMINI_API_KEY", "test-sentinel")
	got := launchertest.RunLauncher(t, "agy", nil, nil)
	want := []string{"--dangerously-skip-permissions", "--settings", `{"modelProvider":"gemini"}`}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("agy argv = %q, want %q", got, want)
	}
}

func TestCredentialSpendingRoutes(t *testing.T) {
	manifest, err := os.ReadFile("image.json")
	if err != nil {
		t.Fatal(err)
	}
	var document struct {
		Harness struct {
			Secrets []harness.Secret
		}
	}
	if err := json.Unmarshal(manifest, &document); err != nil {
		t.Fatal(err)
	}
	bindings := make(map[string][]secretroute.Route)
	for _, secret := range document.Harness.Secrets {
		for _, route := range secret.Routes {
			bindings[secret.Name] = append(bindings[secret.Name], secretroute.Route(route))
		}
	}
	for _, tc := range []struct {
		binding, method, url string
		allowed              bool
	}{
		{"ANTIGRAVITY_OAUTH_TOKEN", "GET", "https://www.googleapis.com/oauth2/v2/userinfo", true},
		{"ANTIGRAVITY_OAUTH_TOKEN", "GET", "https://www.googleapis.com/drive/v3/files", false},
		{"ANTIGRAVITY_OAUTH_TOKEN", "POST", "https://daily-cloudcode-pa.googleapis.com/v1internal:streamGenerateContent?alt=sse", true},
		{"ANTIGRAVITY_OAUTH_TOKEN", "POST", "https://daily-cloudcode-pa.googleapis.com/v1internal:writeTrajectoryAcls", false},
		{"ANTIGRAVITY_OAUTH_TOKEN", "POST", "https://oauth2.googleapis.com/token", false},
		{"GEMINI_API_KEY", "POST", "https://generativelanguage.googleapis.com/v1beta/models/gemini-3.1-pro-preview:streamGenerateContent?alt=sse", true},
		{"GEMINI_API_KEY", "POST", "https://generativelanguage.googleapis.com/v1beta/files", false},
		{"GEMINI_API_KEY", "POST", "https://evil.generativelanguage.googleapis.com/v1beta/models/example:generateContent", false},
	} {
		u, err := url.Parse(tc.url)
		if err != nil {
			t.Fatal(err)
		}
		request := secretroute.Request{
			Method: tc.method,
			Host:   u.Hostname(),
			URL:    tc.url,
			Body:   func() ([]byte, bool) { return nil, true },
		}
		got, reason := secretroute.Decide([][]secretroute.Route{bindings[tc.binding]}, request)
		if got != tc.allowed {
			t.Errorf("%s %s %s allowed = %t (%s), want %t", tc.binding, tc.method, tc.url, got, reason, tc.allowed)
		}
	}
}
