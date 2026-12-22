package oidc

import (
	"errors"
	"net/http"
	"testing"

	api "github.com/discobox-ai/discobox/api/gen"
)

// An issuer's or a rule's label is checked on every write, before anything is
// read, fetched or stored: what one caller labels a trust record, another's
// terminal prints.
func TestLabelWithControlCharactersIsRefused(t *testing.T) {
	label := api.NewOptString("Bad\x1b[31mName")
	var svc Service
	_, createErr := svc.CreateOIDCIssuer(t.Context(), api.CreateOIDCIssuerBody{URL: "https://issuer.example", Audience: "discobox", Label: label})
	_, updateErr := svc.UpdateOIDCIssuer(t.Context(), "oidci_1", api.UpdateOIDCIssuerBody{Audience: "discobox", Label: label})
	_, ruleErr := svc.CreateOIDCRule(t.Context(), api.CreateOIDCRuleBody{IssuerId: "oidci_1", ProjectId: "project-1", Claims: map[string]string{"sub": "x"}, Label: label})
	for what, err := range map[string]error{"create issuer": createErr, "update issuer": updateErr, "create rule": ruleErr} {
		var status interface{ StatusCode() int }
		if !errors.As(err, &status) || status.StatusCode() != http.StatusBadRequest {
			t.Errorf("%s = %v, want a 400 refusing the label", what, err)
		}
	}
}
