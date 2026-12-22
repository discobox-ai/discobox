package execs

import (
	"context"
	"testing"

	"github.com/discobox-ai/discobox/pkg/sandboxconfig"
)

func TestExecutionsReceiveLiveSecretEnvironment(t *testing.T) {
	secrets := map[string]string{"GH_TOKEN": "sentinel-one", "FILE_TOKEN": "sentinel-file", "DISPLACED_KEY": "sentinel-displaced"}
	runner := &fakeUnitManager{}
	manager, err := NewManagerWithConfig(ManagerConfig{
		WorkingRoot: "/workspace", RuntimeDir: t.TempDir(), Units: runner,
		Env:         map[string]string{"BASE": "base", "GH_TOKEN": "base-token"},
		SecretEnv:   func() map[string]string { return secrets },
		FileSecrets: []string{"FILE_TOKEN"},
		SecretMetadata: func() map[string]sandboxconfig.SecretMetadata {
			return map[string]sandboxconfig.SecretMetadata{"FILE_TOKEN": {SignIn: &sandboxconfig.SecretSignIn{Provider: "p", Type: "oauth", Displaces: []string{"DISPLACED_KEY"}}}}
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, shell := range []bool{false, true} {
		req := CreateRequest{Shell: shell}
		if !shell {
			req.Command = []string{"echo", "ok"}
		}
		if _, err := manager.Create(context.Background(), testCaller, req); err != nil {
			t.Fatal(err)
		}
		env := runner.envs[len(runner.starts)-1]
		if env["GH_TOKEN"] != secrets["GH_TOKEN"] || env["BASE"] != "base" {
			t.Fatalf("unexpected environment: %v", env)
		}
		if _, ok := env["FILE_TOKEN"]; ok {
			t.Fatal("file credential exported")
		}
		if _, ok := env["DISPLACED_KEY"]; ok {
			t.Fatal("a credential a sign-in displaces was exported")
		}
		secrets["GH_TOKEN"] = "sentinel-two"
	}
	if _, err := manager.Create(context.Background(), testCaller, CreateRequest{Command: []string{"echo"}, Env: map[string]string{"GH_TOKEN": "override"}}); err != nil {
		t.Fatal(err)
	}
	if got := runner.envs[len(runner.starts)-1]["GH_TOKEN"]; got != "override" {
		t.Fatalf("override = %q", got)
	}
	if secrets["FILE_TOKEN"] != "sentinel-file" {
		t.Fatal("file template's sentinel was removed")
	}
}
