package proxy

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
)

// answerMessage is the message of an answer the proxy wrote itself, failing
// the test unless it is the JSON object API clients read an error from.
func answerMessage(t *testing.T, contentType string, body []byte) string {
	t.Helper()
	var answer struct {
		Message string `json:"message"`
	}
	if contentType != "application/json" || json.Unmarshal(body, &answer) != nil || answer.Message == "" {
		t.Fatalf("answer = %s %q, want a JSON object carrying a message", contentType, body)
	}
	return answer.Message
}

func TestProxyAnswerShapes(t *testing.T) {
	const message = "blocked by proxy: <reason> & more\n  on a second line"
	api := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "https://api.example.test/repos", nil)
	advertisement := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "https://git.example.test/r.git/info/refs?service=git-upload-pack", nil)
	uploadPack := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "https://git.example.test/r.git/git-upload-pack", nil)
	uploadPack.Header.Set("Content-Type", "application/x-git-upload-pack-request")
	receivePack := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "https://git.example.test/r.git/git-receive-pack", nil)
	receivePack.Header.Set("Content-Type", "application/x-git-receive-pack-request")

	cases := []struct {
		name        string
		answer      func() *http.Response
		status      int
		contentType string
		body        string
	}{
		{"an API request's answer", func() *http.Response { return proxyAnswer(api, http.StatusServiceUnavailable, message) },
			http.StatusServiceUnavailable, "application/json", `{"message":"blocked by proxy: <reason> & more\n  on a second line"}` + "\n"},
		{"an API request's refusal", func() *http.Response { return refusalResponse(api, http.StatusForbidden, message) },
			http.StatusForbidden, "application/json", `{"message":"blocked by proxy: <reason> & more\n  on a second line"}` + "\n"},
		{"a git advertisement's answer keeps its status", func() *http.Response { return proxyAnswer(advertisement, http.StatusBadGateway, message) },
			http.StatusBadGateway, "text/plain; charset=utf-8", message + "\n"},
		{"a git advertisement's refusal keeps its status", func() *http.Response { return refusalResponse(advertisement, http.StatusServiceUnavailable, message) },
			http.StatusServiceUnavailable, "text/plain; charset=utf-8", message + "\n"},
		{"a refused upload-pack RPC is an ERR pkt-line", func() *http.Response { return refusalResponse(uploadPack, http.StatusForbidden, "no") },
			http.StatusOK, "application/x-git-upload-pack-result", "000bERR no\n"},
		{"a refused receive-pack RPC is a side-band error", func() *http.Response { return refusalResponse(receivePack, http.StatusForbidden, "no") },
			http.StatusOK, "application/x-git-receive-pack-result", "0008\x03no\n"},
		{"a refused RPC keeps a status other than 403", func() *http.Response {
			return refusalResponse(receivePack, http.StatusServiceUnavailable, "retry shortly")
		},
			http.StatusServiceUnavailable, "application/json", `{"message":"retry shortly"}` + "\n"},
		{"an RPC that may have gone out keeps its status", func() *http.Response { return proxyAnswer(uploadPack, http.StatusBadGateway, "upstream failed") },
			http.StatusBadGateway, "application/json", `{"message":"upstream failed"}` + "\n"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			resp := tc.answer()
			defer resp.Body.Close()
			body, err := io.ReadAll(resp.Body)
			if err != nil {
				t.Fatal(err)
			}
			if resp.StatusCode != tc.status || resp.Header.Get("Content-Type") != tc.contentType || string(body) != tc.body {
				t.Fatalf("answer = %d %s %q, want %d %s %q", resp.StatusCode, resp.Header.Get("Content-Type"), body, tc.status, tc.contentType, tc.body)
			}
			if tc.contentType == "application/json" {
				answerMessage(t, tc.contentType, body)
			}
		})
	}
}
