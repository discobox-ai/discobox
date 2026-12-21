package config

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"regexp"
	"sort"
	"strings"
	"unicode"
	"unicode/utf8"

	"gopkg.in/yaml.v3"
)

// ProviderSecretEnvPrefix starts the name of every variable a provider's
// secret may be read from (ADR 26-12-21-261 §2): a mistyped name then cannot
// send another of the server's variables, such as its database password, to a
// provider.
const ProviderSecretEnvPrefix = "DISCOBOX_PROVIDER_SECRET_"

var providerSecretEnvPattern = regexp.MustCompile(`^` + ProviderSecretEnvPrefix + `[A-Z0-9_]+$`)

// providerNameMaxLength is the API's limit on a provider's name.
const providerNameMaxLength = 200

// ProviderSettings is one provider the file keeps on a project, spelled as
// the API's create body is (ADR 26-12-21-261 §1). It is the whole provider:
// a field it leaves out is unset, a secret field included.
type ProviderSettings struct {
	Type                  string                    `yaml:"type" doc:"The provider's type, as discobox admin provider catalog lists it."`
	Config                ProviderConfig            `yaml:"config" doc:"The provider's configuration, as the API's config field takes it, without its secret fields. A field the provider does not read stops the server."`
	Secrets               map[string]ProviderSecret `yaml:"secrets" doc:"The provider's secret fields, by the key discobox admin provider create --secret takes, each read from a file or a variable when the server starts and sealed in the provider's row. A secret is never written in this file."`
	Disabled              bool                      `yaml:"disabled" doc:"Close the provider to new pools. Its existing pools keep working."`
	DefaultForNewProjects bool                      `yaml:"defaultForNewProjects" doc:"Copy the provider into every project a person creates. A copy is managed through the API, and a later change here does not reach it."`
}

// ProviderConfig is a provider's configuration. Its fields depend on the
// provider's type, so the schema can say only that it is an object; the
// server checks them when it starts.
type ProviderConfig map[string]any

// ConfigSchema is a provider configuration's schema: an object of any shape.
func (ProviderConfig) ConfigSchema() map[string]any {
	return map[string]any{"type": "object"}
}

// ProviderSecret is where one secret field's value is read from: exactly one
// of a file and a variable (ADR 26-12-21-261 §2).
type ProviderSecret struct {
	File string
	Env  string
}

// ConfigSchema is a provider secret's schema: valueFrom, with file or env.
func (ProviderSecret) ConfigSchema() map[string]any {
	return map[string]any{
		"type":                 "object",
		"additionalProperties": false,
		"required":             []any{"valueFrom"},
		"properties": map[string]any{
			"valueFrom": map[string]any{
				"description":          "Where the value is read from, once, when the server starts: exactly one of file and env.",
				"type":                 "object",
				"additionalProperties": false,
				"properties": map[string]any{
					"file": map[string]any{"type": "string", "description": "A file on the server's machine, its content trimmed of surrounding white space."},
					"env":  map[string]any{"type": "string", "description": "A variable of the server's environment, named " + ProviderSecretEnvPrefix + "<NAME>.", "pattern": providerSecretEnvPattern.String()},
				},
			},
		},
	}
}

// UnmarshalYAML reads a secret's valueFrom. It is written by hand because the
// YAML library's own error for a value written in place of valueFrom quotes
// the value, and the value is a credential: these errors name a key and a
// line, never what is there.
func (s *ProviderSecret) UnmarshalYAML(node *yaml.Node) error {
	if node.Kind != yaml.MappingNode {
		return fmt.Errorf("line %d: a secret is not written in this file; read it from a file or a variable with valueFrom", node.Line)
	}
	for i := 0; i+1 < len(node.Content); i += 2 {
		key, value := node.Content[i], node.Content[i+1]
		if key.Value != "valueFrom" {
			return fmt.Errorf("line %d: a secret has valueFrom alone, not %s", key.Line, key.Value)
		}
		if value.Kind != yaml.MappingNode {
			return fmt.Errorf("line %d: valueFrom has file or env", value.Line)
		}
		for j := 0; j+1 < len(value.Content); j += 2 {
			source, path := value.Content[j], value.Content[j+1]
			if path.Kind != yaml.ScalarNode {
				return fmt.Errorf("line %d: valueFrom.%s is text", path.Line, source.Value)
			}
			switch source.Value {
			case "file":
				s.File = path.Value
			case "env":
				s.Env = path.Value
			default:
				return fmt.Errorf("line %d: valueFrom has file or env, not %s", source.Line, source.Value)
			}
		}
	}
	return nil
}

// ConfiguredProvider is one provider the file keeps, its secrets read: what
// the providers service makes a provider match (ADR 26-12-21-261 §3).
type ConfiguredProvider struct {
	Name string
	Type string
	// Config is the entry's config as JSON, or nil when it sets none.
	Config json.RawMessage
	// Secrets are the secret fields' values, each a JSON string, by key.
	Secrets               map[string]json.RawMessage
	Disabled              bool
	DefaultForNewProjects bool
}

// checkProviders refuses what the file says of providers that is wrong
// whatever is stored and whatever the provider's type reads: a project handle
// that is neither default nor an ID, a name the API would refuse, no type, a
// secret that does not say exactly one place to read it from, or a variable
// outside ProviderSecretEnvPrefix. Load runs it; reading the secrets waits
// for ConfiguredProviders.
func (c *Config) checkProviders() error {
	for handle, project := range c.Projects {
		if err := checkProjectHandle(handle); err != nil {
			return err
		}
		for name, settings := range project.Providers {
			if err := settings.check(name); err != nil {
				return fmt.Errorf("projects.%s.providers.%s: %w", handle, name, err)
			}
		}
	}
	return nil
}

func (p ProviderSettings) check(name string) error {
	switch {
	case strings.TrimSpace(name) == "":
		return fmt.Errorf("a provider's name is not blank")
	case utf8.RuneCountInString(name) > providerNameMaxLength:
		return fmt.Errorf("a provider's name is at most %d characters", providerNameMaxLength)
	case strings.IndexFunc(name, func(r rune) bool { return !unicode.IsPrint(r) }) >= 0:
		return fmt.Errorf("a provider's name holds no control or invisible character")
	case strings.TrimSpace(p.Type) == "":
		return fmt.Errorf("type is required")
	}
	if _, err := p.configJSON(); err != nil {
		return err
	}
	for key, secret := range p.Secrets {
		if strings.TrimSpace(key) == "" {
			return fmt.Errorf("secrets: a secret's key is not blank")
		}
		file, env := strings.TrimSpace(secret.File), strings.TrimSpace(secret.Env)
		if (file == "") == (env == "") {
			return fmt.Errorf("secrets.%s: valueFrom has exactly one of file and env", key)
		}
		if env != "" && !providerSecretEnvPattern.MatchString(env) {
			return fmt.Errorf("secrets.%s: valueFrom.env names a variable %s<NAME>, in capitals, digits and underscores", key, ProviderSecretEnvPrefix)
		}
	}
	return nil
}

// configJSON is the entry's config as JSON, or nil when it sets none.
func (p ProviderSettings) configJSON() (json.RawMessage, error) {
	if len(p.Config) == 0 {
		return nil, nil
	}
	data, err := json.Marshal(map[string]any(p.Config))
	if err != nil {
		return nil, fmt.Errorf("config: %w", err)
	}
	return data, nil
}

// ConfiguredProviders is the file's providers, each project's sorted by name,
// with their secrets read: those of the default entry, and those of each
// project named by ID (ADR 26-12-21-261 §§1, 2). Each secret is read here,
// once, through lookupEnv or readFile, and a variable that is unset, a file
// that cannot be read, or a value that is empty fails it, naming the entry,
// the key and where it looked, never the value: a server that started with
// the key it sealed before would hide a rotation that failed. A file's
// content is trimmed of surrounding white space, the newline an editor
// leaves included.
func (c *Config) ConfiguredProviders(lookupEnv func(string) (string, bool), readFile func(string) ([]byte, error)) (defaultProviders []ConfiguredProvider, byProject map[string][]ConfiguredProvider, err error) {
	if err := c.checkProviders(); err != nil {
		return nil, nil, err
	}
	byProject = map[string][]ConfiguredProvider{}
	for handle, project := range c.Projects {
		var providers []ConfiguredProvider
		for name, settings := range project.Providers {
			provider, err := settings.read(name, lookupEnv, readFile)
			if err != nil {
				// Each of read's errors starts at the entry's field.
				return nil, nil, fmt.Errorf("projects.%s.providers.%s.%w", handle, name, err)
			}
			providers = append(providers, provider)
		}
		if len(providers) == 0 {
			continue
		}
		sort.Slice(providers, func(i, j int) bool { return providers[i].Name < providers[j].Name })
		if handle == DefaultProjectHandle {
			defaultProviders = providers
		} else {
			byProject[handle] = providers
		}
	}
	return defaultProviders, byProject, nil
}

func (p ProviderSettings) read(name string, lookupEnv func(string) (string, bool), readFile func(string) ([]byte, error)) (ConfiguredProvider, error) {
	config, err := p.configJSON()
	if err != nil {
		return ConfiguredProvider{}, err
	}
	out := ConfiguredProvider{
		Name:                  name,
		Type:                  strings.TrimSpace(p.Type),
		Config:                config,
		Disabled:              p.Disabled,
		DefaultForNewProjects: p.DefaultForNewProjects,
	}
	for key, secret := range p.Secrets {
		var value string
		if file := strings.TrimSpace(secret.File); file != "" {
			data, err := readFile(file)
			if err != nil {
				// The path is the operator's own, and the error says what
				// went wrong with it; it holds nothing of the file.
				return ConfiguredProvider{}, fmt.Errorf("secrets.%s: read %s: %w", key, file, unwrapPathError(err))
			}
			value = string(bytes.TrimSpace(data))
			if value == "" {
				return ConfiguredProvider{}, fmt.Errorf("secrets.%s: %s is empty", key, file)
			}
		} else {
			env := strings.TrimSpace(secret.Env)
			raw, ok := lookupEnv(env)
			if !ok {
				return ConfiguredProvider{}, fmt.Errorf("secrets.%s: %s is not set", key, env)
			}
			value = strings.TrimSpace(raw)
			if value == "" {
				return ConfiguredProvider{}, fmt.Errorf("secrets.%s: %s is empty", key, env)
			}
		}
		encoded, err := json.Marshal(value)
		if err != nil {
			return ConfiguredProvider{}, fmt.Errorf("secrets.%s: %w", key, err)
		}
		if out.Secrets == nil {
			out.Secrets = map[string]json.RawMessage{}
		}
		out.Secrets[key] = encoded
	}
	return out, nil
}

// unwrapPathError is a read's error without the path an *os.PathError
// repeats, which the caller names already.
func unwrapPathError(err error) error {
	var pathErr *os.PathError
	if errors.As(err, &pathErr) {
		return pathErr.Err
	}
	return err
}
