package config

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/discobox-ai/discobox/harness"
	"github.com/discobox-ai/discobox/pkg/harnesscred"
	"github.com/discobox-ai/discobox/pkg/platform"
	"github.com/discobox-ai/discobox/pkg/sandboxconfig"
	"github.com/discobox-ai/discobox/pkg/sandboxpath"
)

// sandboxPaths judges paths inside this sandbox. The agent runs inside it, so
// the sandbox's platform is the one the agent was built for (ADR 0145 §6).
var sandboxPaths = sandboxpath.For(platform.Current())

const (
	DefaultPath = "/etc/discobox/sandbox.json"
)

// Config is sandbox-agent's decode target for /etc/discobox/sandbox.json.
// Pool-agent has already computed the sandbox's one effective configuration
// via sandboxconfig.Effective before writing the file (ADR 0012 §8);
// sandbox-agent reads it once, statically, and never merges anything itself.
type Config struct {
	Identity              Identity `json:"identity"`
	ControlPlanePublicKey string   `json:"controlPlanePublicKey"`
	ListenAddress         string   `json:"listenAddress"`
	// TLS serves the agent's API over TLS alone, as its pool reaches it (ADR
	// 26-10-29-481 §3); unset serves plain HTTP alone.
	TLS          bool              `json:"tls,omitempty"`
	WorkingRoot  string            `json:"workingRoot"`
	ExecDefaults ExecDefaults      `json:"execDefaults,omitempty"`
	RuntimeDir   string            `json:"runtimeDir"`
	DatabasePath string            `json:"databasePath"`
	Env          map[string]string `json:"env,omitempty"`
	Prompt       []string          `json:"prompt,omitempty"`
	// Description, Tags and MetaName are the ones the sandbox was created
	// with, which seed its meta file when it has none (ADR 0136, ADR
	// 26-11-16-207 §4).
	Description string            `json:"description,omitempty"`
	Tags        map[string]string `json:"tags,omitempty"`
	MetaName    string            `json:"metaName,omitempty"`
	// Harness is the sandbox's one resolved harness. A zero-value Harness
	// (empty ID) means the sandbox has no harness configured.
	Harness Harness                `json:"harness"`
	Volumes []harness.Volume       `json:"volumes,omitempty"`
	Sources []sandboxconfig.Source `json:"sources,omitempty"`
	// Skills are the ones the sandbox was created with, installed on the
	// primary terminal's first launch (ADR 26-10-09-395 §3).
	Skills sandboxconfig.Skills `json:"skills,omitempty"`
	// SkillsSources are the skills sources' directories, linked in after
	// Skills on that same launch (ADR 26-10-14-294 §3).
	SkillsSources []sandboxconfig.SkillsSource `json:"skillsSources,omitempty"`
	// Features turns the box's features off by name (ADR 26-10-16-423 §4).
	Features  map[string]sandboxconfig.Feature `json:"features,omitempty"`
	Resources ResourceConfig                   `json:"resources"`
	// PoolPublicKey verifies the tokens the pool signs to deliver runtime-config
	// documents, and nothing else (ADR 26-10-08-127 §3). Empty for a sandbox no
	// pool delivers to.
	PoolPublicKey string `json:"poolPublicKey,omitempty"`
	// Pool is where the sandbox's pool serves it: the far end of each bridge
	// the runtime-config intake renders (ADR 26-10-08-127 §4).
	Pool *sandboxconfig.PoolEndpoints `json:"pool,omitempty"`
	// AwaitsRuntimeConfig holds the first harness launch and the declared
	// services until a runtime-config document grants readiness
	// (ADR 26-10-08-127 §6).
	AwaitsRuntimeConfig bool `json:"awaitsRuntimeConfig,omitempty"`
}

type Identity struct {
	ProjectID string `json:"projectId"`
	SandboxID string `json:"sandboxId"`
	PoolID    string `json:"poolId"`
}

type ExecDefaults struct {
	// Workdir is where an exec that names none starts; SourceRoot is the
	// primary source's own directory, which differs from it only when the
	// create named a directory inside the source to start in.
	Workdir       string `json:"workdir,omitempty"`
	SourceRoot    string `json:"sourceRoot,omitempty"`
	Username      string `json:"username,omitempty"`
	UID           *int64 `json:"uid,omitempty"`
	GID           *int64 `json:"gid,omitempty"`
	HomeDirectory string `json:"homeDirectory,omitempty"`
	// GroupName is the primary group by name, mutually exclusive with GID and
	// resolved inside the sandbox.
	GroupName string `json:"groupName,omitempty"`
	// AdditionalGroups are the manifest's supplementary groups for this user.
	// The manifest is the source of truth for membership; the OS group file is
	// consulted only to resolve an entry to a GID.
	AdditionalGroups []string `json:"additionalGroups,omitempty"`
}

// Harness is the sandbox's one effective, fully-resolved harness.
type Harness struct {
	// Declaration is which of Files are credential documents, whose
	// {"$secret": NAME} leaves resolve to the box's sentinels.
	harnesscred.Declaration
	ID              string        `json:"id"`
	Name            string        `json:"name"`
	Command         []string      `json:"command"`
	RelaunchCommand []string      `json:"relaunchCommand,omitempty"`
	Files           []HarnessFile `json:"files,omitempty"`
	// FileSecrets names the declared credentials the harness reads from an
	// installed file, whose sentinel is therefore withheld from the harness's
	// environment (harness.SecretDeliveryFile).
	//
	// It names what to withhold rather than what to export, so a secret nobody
	// declared -- one bound to this sandbox by hand -- keeps reaching the
	// environment as it always has. Only an explicit declaration takes a
	// variable away.
	FileSecrets []string `json:"fileSecrets,omitempty"`
}

// HarnessFile is a file to write into the harness's home directory when the harness
// is installed.
type HarnessFile struct {
	Path       string `json:"path"`
	Content    string `json:"content"`
	CreateOnly bool   `json:"createOnly,omitempty"`
}

type ResourceConfig struct {
	SampleInterval time.Duration `json:"sampleInterval"`
	RetentionCount int           `json:"retentionCount"`
}

func Load(path string) (Config, error) {
	if strings.TrimSpace(path) == "" {
		path = DefaultPath
	}
	var cfg Config
	data, err := os.ReadFile(path)
	if err != nil {
		if !os.IsNotExist(err) {
			return Config{}, fmt.Errorf("read sandbox config %s: %w", path, err)
		}
	} else {
		if err := unmarshalConfig(data, &cfg); err != nil {
			return Config{}, fmt.Errorf("parse sandbox config %s: %w", path, err)
		}
	}
	applyDefaults(&cfg)
	if err := cfg.Validate(); err != nil {
		return Config{}, err
	}
	return cfg, nil
}

func unmarshalConfig(data []byte, cfg *Config) error {
	var err error
	data, err = harnesscred.UpgradeLegacyJSON(data)
	if err != nil {
		return err
	}
	var effective sandboxconfig.Config
	if err := json.Unmarshal(data, &effective); err != nil {
		return err
	}
	// What this agent's bundle declares it reads, which its pool writes from
	// (sandboxconfig.AgentReadsLabel).
	if !slices.Contains(sandboxconfig.ReadAPIVersions, strings.TrimSpace(effective.APIVersion)) {
		return fmt.Errorf("apiVersion = %q, want %q", effective.APIVersion, sandboxconfig.APIVersion)
	}
	declaration, err := effective.Harness.CredentialDeclaration()
	if err != nil {
		return err
	}
	*cfg = configFromEffective(effective)
	if cfg.Harness.ID != "" {
		cfg.Harness.Declaration = declaration
	}
	return nil
}

func configFromEffective(effective sandboxconfig.Config) Config {
	harnessCommand := effective.Harness.RunCommand
	cfg := Config{
		Identity: Identity{
			SandboxID: effective.SandboxID,
			ProjectID: effective.Provider.ProjectID,
			PoolID:    effective.Provider.PoolID,
		},
		ControlPlanePublicKey: publicKey(effective.Provider.PublicKeys, sandboxconfig.ControlPlanePublicKeyName),
		PoolPublicKey:         publicKey(effective.Provider.PublicKeys, sandboxconfig.PoolPublicKeyName),
		Pool:                  effective.Provider.Pool,
		AwaitsRuntimeConfig:   effective.Provider.AwaitsRuntimeConfig(),
		ListenAddress:         effective.AgentRuntime.ListenAddress,
		TLS:                   effective.AgentRuntime.TLS,
		WorkingRoot:           effective.WorkingRoot(sandboxPaths),
		RuntimeDir:            effective.AgentRuntime.RuntimeDir,
		DatabasePath:          effective.AgentRuntime.DatabasePath,
		Env:                   effective.Env,
		Prompt:                cloneCommand(effective.Prompt),
		Description:           effective.Description,
		Tags:                  effective.Tags,
		MetaName:              effective.MetaName,
		Volumes:               effective.Volumes,
		Sources:               effective.Sources,
		Skills:                effective.Skills,
		SkillsSources:         effective.SkillsSources,
		Features:              effective.Features,
	}
	if sampleInterval := strings.TrimSpace(effective.AgentRuntime.ResourceSampleInterval); sampleInterval != "" {
		if parsed, err := time.ParseDuration(sampleInterval); err == nil {
			cfg.Resources.SampleInterval = parsed
		}
	}
	cfg.Resources.RetentionCount = effective.AgentRuntime.ResourceRetentionCount
	cfg.ExecDefaults = execDefaultsFromEffective(effective)
	if strings.TrimSpace(effective.Harness.ID) != "" {
		cfg.Harness = Harness{
			ID:              effective.Harness.ID,
			Name:            effective.Harness.Name,
			Command:         cloneCommand(harnessCommand),
			RelaunchCommand: cloneCommand(effective.Harness.RelaunchCommand),
			Files:           harnessFilesFromEffective(effective.Files),
			FileSecrets:     fileDeliveredSecretNames(effective.Secrets),
		}
	}
	return cfg
}

// execDefaultsFromEffective derives the default exec workdir and user from
// the effective config: the workdir is the directory the primary source was
// created to start in, else its target (falling back to the runtime working
// root), matching how pool-agent resolves the sandbox user for the same
// mount.
func execDefaultsFromEffective(effective sandboxconfig.Config) ExecDefaults {
	var out ExecDefaults
	for _, source := range effective.Sources {
		if source.Slug == "primary" {
			out.Workdir, out.SourceRoot = source.Target, source.Target
			if source.WorkingDirectory != "" {
				out.Workdir = source.WorkingDirectory
			}
			break
		}
	}
	out.Username = strings.TrimSpace(effective.User.Name)
	out.GroupName = strings.TrimSpace(effective.User.GroupName)
	out.HomeDirectory = strings.TrimSpace(effective.User.HomeDirectory)
	out.UID = effective.User.UID
	out.GID = effective.User.GID
	// Which of the two declaring layers wins is sandboxconfig's to say, so that
	// boot and the exec defaults cannot answer it differently (ADR 0025 §2).
	out.AdditionalGroups = effective.SandboxGroups()
	return out
}

func publicKey(values map[string]string, name string) string {
	return strings.TrimSpace(values[name])
}

// fileDeliveredSecretNames lists the declared secrets the harness reads from an
// installed file, so their sentinels can be kept out of its environment: a CLI
// that reads both prefers the variable and would silently ignore the file
// (harness.SecretDeliveryFile).
func fileDeliveredSecretNames(secrets []harness.Secret) []string {
	var out []string
	for _, secret := range secrets {
		if secret.Delivery != harness.SecretDeliveryFile {
			continue
		}
		if name := strings.TrimSpace(secret.Name); name != "" {
			out = append(out, name)
		}
	}
	return out
}

func harnessFilesFromEffective(in []sandboxconfig.File) []HarnessFile {
	if len(in) == 0 {
		return nil
	}
	out := make([]HarnessFile, 0, len(in))
	for _, file := range in {
		out = append(out, HarnessFile{
			Path:       file.Path,
			Content:    file.Content,
			CreateOnly: file.CreateOnly,
		})
	}
	return out
}

func cloneCommand(command []string) []string {
	if len(command) == 0 {
		return nil
	}
	return append([]string{}, command...)
}

func (c Config) Validate() error {
	if strings.TrimSpace(c.Identity.ProjectID) == "" {
		return fmt.Errorf("projectId is required")
	}
	if strings.TrimSpace(c.Identity.SandboxID) == "" {
		return fmt.Errorf("sandboxId is required")
	}
	if strings.TrimSpace(c.ControlPlanePublicKey) == "" {
		return fmt.Errorf("provider.publicKeys.%s is required", sandboxconfig.ControlPlanePublicKeyName)
	}
	// A harness with no command is legal and means the run user's login shell,
	// resolved here rather than named by the control plane, which cannot know
	// what that user's shell is. That is what the reserved `shell` harness
	// config is (ADR 0025 §2). A command whose first element is blank is still
	// malformed: that is a declared command that says nothing.
	if len(c.Harness.Command) > 0 && strings.TrimSpace(c.Harness.Command[0]) == "" {
		return fmt.Errorf("harness %q command is empty", c.Harness.ID)
	}
	return nil
}

func applyDefaults(cfg *Config) {
	if cfg.ListenAddress == "" {
		cfg.ListenAddress = ":3003"
	}
	// A manifest's working root is already normalized by
	// sandboxconfig.Config.WorkingRoot in configFromEffective, so this answers
	// only for the config Load builds when there is no manifest file at all --
	// with the same default, because there is one answer to where a sandbox
	// works.
	if cfg.WorkingRoot == "" {
		cfg.WorkingRoot = sandboxPaths.WorkingRoot()
	}
	if cfg.RuntimeDir == "" {
		cfg.RuntimeDir = "/run/discobox/harness-terminals"
	}
	if cfg.DatabasePath == "" {
		cfg.DatabasePath = "/var/lib/discobox/sandbox-agent.db"
	}
	if cfg.Resources.SampleInterval <= 0 {
		cfg.Resources.SampleInterval = time.Second
	}
	if cfg.Resources.RetentionCount <= 0 {
		cfg.Resources.RetentionCount = 300
	}
}

// CaptureRecoveryDir is where an agent from before ADR 26-12-18-506 kept
// save-back's checkpoints, beside its database. A new agent empties it when it
// starts, and boot still keeps it out of an export, for a box stopped before
// its agent was upgraded.
func CaptureRecoveryDir(databasePath string) string {
	if databasePath == "" {
		return "/var/lib/discobox/harness-capture"
	}
	return filepath.Join(filepath.Dir(databasePath), "harness-capture")
}

// SentinelHistoryPath is where the agent keeps the sentinels it delivered,
// beside its database: owned by root, so the run user cannot add a value the
// restore loop would then overwrite as one of its own.
func SentinelHistoryPath(databasePath string) string {
	return filepath.Join(filepath.Dir(databasePath), "harness-sentinels.json")
}

// InstalledFilesPath is where the agent keeps the digest of each harness file
// it last delivered, beside its database: owned by root, like the sentinel
// history.
func InstalledFilesPath(databasePath string) string {
	return filepath.Join(filepath.Dir(databasePath), "harness-files.json")
}
