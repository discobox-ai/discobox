package apigen

import (
	"strings"
	"testing"
)

// The API refuses a route carrying a retired policy field rather than reading
// it as a broader grant: a blocked carve-out or a judge's use is an unknown
// field (ADR 26-12-08-015).
func TestARouteWithARetiredFieldIsRefused(t *testing.T) {
	for _, body := range []string{
		`{"hosts":["api.github.com"],"blocked":true}`,
		`{"hosts":["api.github.com"],"blocked":false}`,
		`{"hosts":["api.github.com"],"use":"reads"}`,
	} {
		var input SecretRouteInput
		if err := input.UnmarshalJSON([]byte(body)); err == nil || !strings.Contains(err.Error(), "unexpected field") {
			t.Errorf("route input %s: err = %v, want an unexpected field", body, err)
		}
		var route SecretRoute
		if err := route.UnmarshalJSON([]byte(body)); err == nil || !strings.Contains(err.Error(), "unexpected field") {
			t.Errorf("route %s: err = %v, want an unexpected field", body, err)
		}
	}
	var ok SecretRouteInput
	if err := ok.UnmarshalJSON([]byte(`{"hosts":["api.github.com"],"methods":["GET"]}`)); err != nil {
		t.Fatalf("allow-only route: %v", err)
	}
}
