package auth

import (
	"regexp"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"

	"github.com/discobox-ai/discobox/api/openapi"
)

// The pool runtime allowlist decides which routes a pool agent can authenticate
// to at all. A route missing from it answers 403 to the real agent while every
// service-level test still passes, so the allowlist gets its own test rather
// than being covered only incidentally by whichever routes happen to be
// exercised elsewhere.
func TestPoolRuntimePathAllowlist(t *testing.T) {
	for _, tc := range []struct {
		name string
		path string
		want bool
	}{
		{"a listed action", "/api/pool-agent/pool-1/status", true},
		{"sentinel resolution", "/api/pool-agent/pool-1/resolve-sandbox-secret", true},
		{"raw secret resolution", "/api/pool-agent/pool-1/resolve-sandbox-raw-secret", true},
		{"gateway header resolution", "/api/pool-agent/pool-1/resolve-gateway-headers", true},
		{"listing agent credentials", "/api/pool-agent/pool-1/sandbox-credentials", true},
		{"recording a credential request", "/api/pool-agent/pool-1/sandbox-credential-requests", true},
		{"a retired judge route", "/api/pool-agent/pool-1/judge", false},
		{"the retired policy facts route", "/api/pool-agent/pool-1/sandbox-policy-facts", false},
		{"polling one credential request", "/api/pool-agent/pool-1/sandbox-credential-requests/sreq_abc", true},
		{"recording a trust request", "/api/pool-agent/pool-1/sandbox-trust-requests", true},
		{"polling one trust request", "/api/pool-agent/pool-1/sandbox-trust-requests/treq_abc", true},
		{"reading the pool's host trusts", "/api/pool-agent/pool-1/sandbox-host-trusts", true},
		{"a subroute below the pool's host trusts", "/api/pool-agent/pool-1/sandbox-host-trusts/trust_abc", false},
		{"reading the pool's telemetry settings", "/api/pool-agent/pool-1/telemetry", true},
		{"a subroute below the pool's telemetry settings", "/api/pool-agent/pool-1/telemetry/headers", false},
		{"reading the sandboxes the pool holds", "/api/pool-agent/pool-1/sandboxes", true},
		{"a subroute below the pool's sandboxes", "/api/pool-agent/pool-1/sandboxes/sbx_abc", false},
		{"resolving an asset name", "/api/pool-agent/pool-1/assets/discobox-platform", true},
		{"reading an asset manifest", "/api/pool-agent/pool-1/assets/discobox-platform/manifests/sha256:abc", true},
		{"reading an asset blob", "/api/pool-agent/pool-1/assets/blobs/sha256:abc", true},
		{"a subroute below an asset manifest", "/api/pool-agent/pool-1/assets/discobox-platform/manifests/sha256:abc/extra", false},

		{"an unlisted action", "/api/pool-agent/pool-1/secrets", false},
		{"a misspelled action", "/api/pool-agent/pool-1/sandbox-credential", false},
		// An action that takes no resource ID must not acquire one: otherwise an
		// unlisted subroute inherits pool access from its listed parent.
		{"a resource ID on an action that has none", "/api/pool-agent/pool-1/status/extra", false},
		{"a subroute below a resource ID", "/api/pool-agent/pool-1/sandbox-credential-requests/sreq_abc/approve", false},
		{"no action at all", "/api/pool-agent/pool-1", false},
		{"a project route", "/api/projects/proj-1/sandboxes", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := isPoolRuntimePath(tc.path); got != tc.want {
				t.Fatalf("isPoolRuntimePath(%q) = %v, want %v", tc.path, got, tc.want)
			}
			// Whatever the matcher accepts, the authenticator must be able to name
			// the pool it belongs to; the two decisions cannot disagree.
			poolID, err := poolIDFromRuntimePath(tc.path)
			if tc.want && (err != nil || poolID != "pool-1") {
				t.Fatalf("poolIDFromRuntimePath(%q) = %q, %v; want pool-1", tc.path, poolID, err)
			}
			if !tc.want && err == nil {
				t.Fatalf("poolIDFromRuntimePath(%q) accepted a path the matcher rejected", tc.path)
			}
		})
	}
}

// Every route the OpenAPI contract puts under /pool-agent/{poolId}/ must be
// listed, since the contract is what the pool agent actually calls.
func TestEveryPoolRuntimeActionIsReachable(t *testing.T) {
	for action := range poolRuntimeActions {
		if !isPoolRuntimePath("/api/pool-agent/pool-1/" + action) {
			t.Fatalf("action %q is listed but its own path does not match", action)
		}
	}
}

// Every route the contract puts under /pool-agent/{poolId}/ is a pool agent's,
// and is on the allowlist. Without this, a route added to the contract and its
// handler but not to poolRuntimeActions passes every service-level test and
// answers 403 to the real agent. A route there that is not the pool agent's
// would be named here as an exception; there is none.
func TestEveryPoolRouteInTheContractIsAllowlisted(t *testing.T) {
	var doc struct {
		Paths map[string]map[string]any `yaml:"paths"`
	}
	if err := yaml.Unmarshal(openapi.ServerYAML, &doc); err != nil {
		t.Fatalf("parse server.yaml: %v", err)
	}
	param := regexp.MustCompile(`\{[^}]+\}`)
	checked := 0
	for path := range doc.Paths {
		rest, ok := strings.CutPrefix(path, "/api/pool-agent/{poolId}/")
		if !ok {
			continue
		}
		checked++
		if concrete := "/api/pool-agent/pool-1/" + param.ReplaceAllString(rest, "id-1"); !isPoolRuntimePath(concrete) {
			t.Errorf("%s is a pool agent route in the contract but not in poolRuntimeActions", path)
		}
	}
	if checked == 0 {
		t.Fatal("found no pool route in the contract")
	}
}
