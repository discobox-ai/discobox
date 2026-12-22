package config

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

// A project's providers are read from the file, each secret from where its
// entry says, once, and handed over sorted by name with the secret's value as
// a JSON string (ADR 26-12-21-261 §§1, 2).
func TestFileNamesProjectProviders(t *testing.T) {
	clearConfigEnv(t)
	keyFile := filepath.Join(t.TempDir(), "boxd-key")
	if err := os.WriteFile(keyFile, []byte("  file-key\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	writeConfigFile(t, `
projects:
  default:
    providers:
      boxd:
        type: boxd
        config:
          driver:
            region: fra
        secrets:
          driver.apiKey:
            valueFrom: {file: `+keyFile+`}
      archil:
        type: archil
        disabled: true
        defaultForNewProjects: true
        secrets:
          driver.apiKey:
            valueFrom: {env: DISCOBOX_PROVIDER_SECRET_ARCHIL}
  `+projectID+`:
    providers:
      docker:
        type: docker
`)
	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	env := map[string]string{"DISCOBOX_PROVIDER_SECRET_ARCHIL": "env-key"}
	lookup := func(name string) (string, bool) { value, ok := env[name]; return value, ok }
	defaults, byProject, err := cfg.ConfiguredProviders(lookup, os.ReadFile)
	if err != nil {
		t.Fatalf("ConfiguredProviders() error = %v", err)
	}
	wantDefaults := []ConfiguredProvider{
		{Name: "archil", Type: "archil", Disabled: true, DefaultForNewProjects: true, Secrets: map[string]json.RawMessage{"driver.apiKey": json.RawMessage(`"env-key"`)}},
		{Name: "boxd", Type: "boxd", Config: json.RawMessage(`{"driver":{"region":"fra"}}`), Secrets: map[string]json.RawMessage{"driver.apiKey": json.RawMessage(`"file-key"`)}},
	}
	wantByProject := map[string][]ConfiguredProvider{projectID: {{Name: "docker", Type: "docker"}}}
	if !reflect.DeepEqual(defaults, wantDefaults) || !reflect.DeepEqual(byProject, wantByProject) {
		t.Fatalf("ConfiguredProviders() =\n%+v\n%+v\nwant\n%+v\n%+v", defaults, byProject, wantDefaults, wantByProject)
	}
}

// What the file can be told is wrong without the provider's type or what is
// stored stops the server at load, naming where it is and never a secret's
// value (§§1, 2).
func TestFileRefusesAProviderEntry(t *testing.T) {
	providers := func(body string) string {
		return "projects:\n  default:\n    providers:\n" + body
	}
	for _, tc := range []struct {
		name, body, want string
	}{
		{
			name: "no type",
			body: providers("      boxd:\n        config: {region: fra}\n"),
			want: "projects.default.providers.boxd: type is required",
		},
		{
			name: "an unknown key in an entry",
			body: providers("      boxd:\n        type: boxd\n        confg: {}\n"),
			want: "confg",
		},
		{
			name: "a secret written in the file",
			body: providers("      boxd:\n        type: boxd\n        secrets:\n          driver.apiKey: s3cret-value\n"),
			want: "a secret is not written in this file",
		},
		{
			name: "a secret with both places",
			body: providers("      boxd:\n        type: boxd\n        secrets:\n          driver.apiKey: {valueFrom: {file: /k, env: DISCOBOX_PROVIDER_SECRET_K}}\n"),
			want: "exactly one of file and env",
		},
		{
			name: "a secret with neither place",
			body: providers("      boxd:\n        type: boxd\n        secrets:\n          driver.apiKey: {valueFrom: {}}\n"),
			want: "exactly one of file and env",
		},
		{
			name: "a variable outside the prefix",
			body: providers("      boxd:\n        type: boxd\n        secrets:\n          driver.apiKey: {valueFrom: {env: DATABASE_DSN}}\n"),
			want: "DISCOBOX_PROVIDER_SECRET_",
		},
		{
			name: "an unknown key in valueFrom",
			body: providers("      boxd:\n        type: boxd\n        secrets:\n          driver.apiKey: {valueFrom: {value: s3cret-value}}\n"),
			want: "not value",
		},
		{
			name: "a handle that is no project ID",
			body: "projects:\n  platform:\n    providers: {}\n",
			want: "projects.platform",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			clearConfigEnv(t)
			writeConfigFile(t, tc.body)
			_, err := Load()
			if err == nil {
				t.Fatal("Load() accepted it")
			}
			if !strings.Contains(err.Error(), tc.want) || strings.Contains(err.Error(), "s3cret-value") {
				t.Fatalf("Load() error = %q, want it to name %q and not the value", err, tc.want)
			}
		})
	}
}

// A secret that cannot be read when the server starts stops it: an unset or
// empty variable, a missing or empty file (§2). Starting on the key sealed
// before would hide a rotation that failed.
func TestAProviderSecretThatCannotBeReadStopsTheServer(t *testing.T) {
	empty := filepath.Join(t.TempDir(), "empty")
	if err := os.WriteFile(empty, []byte("\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, from, want string
		env              map[string]string
	}{
		{name: "an unset variable", from: "{env: DISCOBOX_PROVIDER_SECRET_K}", want: "DISCOBOX_PROVIDER_SECRET_K is not set"},
		{name: "an empty variable", from: "{env: DISCOBOX_PROVIDER_SECRET_K}", env: map[string]string{"DISCOBOX_PROVIDER_SECRET_K": " "}, want: "DISCOBOX_PROVIDER_SECRET_K is empty"},
		{name: "a missing file", from: "{file: /nonexistent/key}", want: "read /nonexistent/key"},
		{name: "an empty file", from: "{file: " + empty + "}", want: empty + " is empty"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			clearConfigEnv(t)
			writeConfigFile(t, "projects:\n  default:\n    providers:\n      boxd:\n        type: boxd\n        secrets:\n          driver.apiKey: {valueFrom: "+tc.from+"}\n")
			cfg, err := Load()
			if err != nil {
				t.Fatalf("Load() error = %v", err)
			}
			lookup := func(name string) (string, bool) { value, ok := tc.env[name]; return value, ok }
			_, _, err = cfg.ConfiguredProviders(lookup, os.ReadFile)
			if err == nil || !strings.Contains(err.Error(), tc.want) || !strings.Contains(err.Error(), "projects.default.providers.boxd.secrets.driver.apiKey") {
				t.Fatalf("ConfiguredProviders() error = %v, want it to name the secret and %q", err, tc.want)
			}
			var pathErr *os.PathError
			if errors.As(err, &pathErr) {
				t.Fatalf("error %v repeats the path", err)
			}
		})
	}
}
