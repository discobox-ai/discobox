package modelusage

import "testing"

func TestMatch(t *testing.T) {
	routes := []Route{
		{Hosts: []string{"api.anthropic.com"}, Paths: []string{"/v1/messages"}, Format: FormatAnthropicMessages},
		{Hosts: []string{"chatgpt.com"}, Paths: []string{"/backend-api/codex/responses"}, Format: FormatOpenAIResponses},
	}
	for _, tc := range []struct {
		method, host, url string
		upgrade           bool
		want              string
	}{
		{"POST", "api.anthropic.com", "https://api.anthropic.com/v1/messages?beta=true", false, FormatAnthropicMessages},
		{"POST", "api.anthropic.com.:443", "https://api.anthropic.com./v1/messages", false, FormatAnthropicMessages},
		{"GET", "api.anthropic.com", "https://api.anthropic.com/v1/messages", false, ""},
		{"POST", "api.anthropic.com", "https://api.anthropic.com/v1/messages/count_tokens", false, ""},
		{"POST", "api.anthropic.com", "https://api.anthropic.com/v1/../v1/messages", false, FormatAnthropicMessages},
		{"POST", "evil.example", "https://evil.example/v1/messages", false, ""},
		{"GET", "chatgpt.com", "https://chatgpt.com/backend-api/codex/responses", true, FormatOpenAIResponses},
		{"POST", "chatgpt.com", "https://chatgpt.com/backend-api/codex/responses", false, FormatOpenAIResponses},
		// A Messages API path is never a WebSocket.
		{"GET", "api.anthropic.com", "https://api.anthropic.com/v1/messages", true, ""},
	} {
		if got := Match(routes, tc.method, tc.host, tc.url, tc.upgrade); got != tc.want {
			t.Errorf("Match(%s %s upgrade=%v) = %q, want %q", tc.method, tc.url, tc.upgrade, got, tc.want)
		}
	}
}

func TestNormalizeRefusesAnUnknownFormat(t *testing.T) {
	if _, err := Normalize(Route{Hosts: []string{"api.example.com"}, Format: "chat-completions"}); err == nil {
		t.Fatal("Normalize accepted an unknown format")
	}
	if _, err := Normalize(Route{Format: FormatAnthropicMessages}); err == nil {
		t.Fatal("Normalize accepted a route with no host")
	}
	got, err := Normalize(Route{Hosts: []string{"API.Anthropic.com."}, Paths: []string{"/v1/messages"}, Format: FormatAnthropicMessages})
	if err != nil || got.Hosts[0] != "api.anthropic.com" {
		t.Fatalf("Normalize = %+v, %v", got, err)
	}
}
