package cli

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// answeringServer answers every request with status and body, as a discobox's
// own agent can through the server.
func answeringServer(t *testing.T, status int, body string) *App {
	t.Helper()
	server := httptest.NewServer(ignoringPortProbe(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(server.Close)
	return &App{serverURL: server.URL, autoStart: autoStartServerFalse}
}

func TestLivePorts(t *testing.T) {
	const ports = `[{"port":8080}]`
	got, err := answeringServer(t, http.StatusOK, `{"ports":`+ports+`,"new":1}`).livePorts(t.Context(), "p", "s")
	if err != nil || string(got) != ports {
		t.Fatalf("livePorts = %s, %v", got, err)
	}
	// What a discobox answers is held only up to a bound.
	long := `{"x":"` + strings.Repeat("a", 2*maxLivePortsBytes) + `","ports":` + ports + `}`
	if got, err := answeringServer(t, http.StatusOK, long).livePorts(t.Context(), "p", "s"); err == nil {
		t.Errorf("an answer past the bound gave %s", got)
	}
}

// A discobox's refusal is shown in the terminal, so an escape sequence in it is
// shown as text.
func TestADiscoboxsRefusalIsEscaped(t *testing.T) {
	for name, body := range map[string]string{
		"decoded":    `{"error":"\u001b]52;c;eA==\u0007"}`,
		"undecoded":  "\x1b]52;c;eA==\a",
		"with lines": "first\n\x1b[1Asecond",
	} {
		app := answeringServer(t, http.StatusInternalServerError, body)
		_, ports := app.livePorts(t.Context(), "p", "s")
		for read, err := range map[string]error{
			"exec":  app.execJSON(t.Context(), http.MethodGet, "p", "s", "", nil, nil),
			"ports": ports,
		} {
			if err == nil || strings.ContainsAny(err.Error(), "\x1b\a\n") {
				t.Errorf("%s, %s: err = %q, want it escaped", name, read, err)
			}
		}
	}
}
