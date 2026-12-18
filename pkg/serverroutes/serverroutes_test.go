package serverroutes

import "testing"

func TestOlderServerPath(t *testing.T) {
	for published, want := range map[string]string{
		"/api/projects":                                      "/projects",
		"/api/projects/p":                                    "/projects/p",
		"/api/server/peer":                                   "/peer",
		"/api/projects/p/events":                             "/api/projects/p/events",
		"/api/ssh/connect":                                   "/ssh/connect",
		"/api/pool-agent/p/status":                           "/pool-agent/p/status",
		"/api/projects/p/sandboxes/s/agent/files/list":       "/api/projects/p/sandboxes/s/files/list",
		"/api/projects/p/sandboxes/s/harness-config-changes": "/api/projects/p/sandboxes/s/harness-config-changes",
		// Newer than the form without the agent segment.
		"/api/projects/p/sandboxes/s/agent/watch": "/projects/p/sandboxes/s/agent/watch",
		// A route added since /api has no root form.
		"/api/projects/p/added-since":             "/api/projects/p/added-since",
		"/api/projects/p/sandboxes/s/agent/added": "/api/projects/p/sandboxes/s/agent/added",
		"/api/projects//sandboxes":                "/api/projects//sandboxes",
		"/healthz":                                "/healthz",
	} {
		if got := OlderServerPath(published); got != want {
			t.Errorf("OlderServerPath(%q) = %q, want %q", published, got, want)
		}
	}
}
