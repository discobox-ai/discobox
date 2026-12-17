package cli

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	apiclientgen "github.com/discobox-ai/discobox/api/gen"
)

// A person can name a project anything, so a name another project's short ID
// reads as must not decide which project a command acts on.
func TestAProjectNameThatIsAlsoAShortIDIsRefused(t *testing.T) {
	const operators, persons = "prj_abcd1234efgh5678", "prj_zzzz0000yyyy1111"
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"projects":[` +
			`{"id":"` + operators + `","ownerUserId":"u","name":"ops","default":false,"harnessChangesExplained":true,"createdAt":"2026-01-01T00:00:00Z","updatedAt":"2026-01-01T00:00:00Z"},` +
			`{"id":"` + persons + `","ownerUserId":"p","name":"abcd","default":false,"harnessChangesExplained":true,"createdAt":"2026-01-01T00:00:00Z","updatedAt":"2026-01-01T00:00:00Z"},` +
			`{"id":"prj_mmmm9999nnnn8888","ownerUserId":"p","name":"plain","default":false,"harnessChangesExplained":true,"createdAt":"2026-01-01T00:00:00Z","updatedAt":"2026-01-01T00:00:00Z"}]}`))
	}))
	t.Cleanup(api.Close)
	client, err := apiclientgen.NewClient(api.URL)
	if err != nil {
		t.Fatal(err)
	}
	app := &App{}
	if got, err := app.resolveProjectID(t.Context(), client, "abcd"); err == nil || !strings.Contains(err.Error(), "use a full ID") {
		t.Fatalf("resolve abcd = %q, %v, want a refusal", got, err)
	}
	if got, err := app.resolveProjectID(t.Context(), client, "plain"); err != nil || got != "prj_mmmm9999nnnn8888" {
		t.Fatalf("resolve plain = %q, %v", got, err)
	}
	if got, err := app.resolveProjectID(t.Context(), client, "zzzz"); err != nil || got != persons {
		t.Fatalf("resolve zzzz = %q, %v", got, err)
	}
}
