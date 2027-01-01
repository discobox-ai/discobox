package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"runtime"
	"time"

	"github.com/discobox-ai/discobox/pkg/platform"
	"github.com/discobox-ai/discobox/pkg/pooloutbound"

	"gorm.io/gorm"

	"github.com/discobox-ai/discobox/pkg/endpoint"
	"github.com/discobox-ai/discobox/server/internal/model"
	"github.com/discobox-ai/discobox/server/internal/store"
	providerdocker "github.com/discobox-ai/discobox/server/providers/docker"
	"github.com/discobox-ai/discobox/server/providers/libkrun"
	"github.com/discobox-ai/x/id"
)

const defaultProviderInstalledStateKey = "defaults.default_sandbox_provider.installed"

type InitializeDefaultsOption func(*initializeDefaultsOptions)

type initializeDefaultsOptions struct {
	skipProvider bool
}

func WithoutDefaultProviderInstallation() InitializeDefaultsOption {
	return func(opts *initializeDefaultsOptions) {
		opts.skipProvider = true
	}
}

// InitializeDefaults creates the built-in local identity and the single default
// project used before user/project management APIs exist. It returns the
// default project, creating it with a generated ID on first boot and
// resolving the existing row (by user membership + the Default flag, not by a
// fixed ID) on subsequent boots.
func (s *Service) InitializeDefaults(ctx context.Context, userID string, options ...InitializeDefaultsOption) (*model.Project, error) {
	var opts initializeDefaultsOptions
	for _, option := range options {
		if option != nil {
			option(&opts)
		}
	}
	// Before the writes below. Only database.Migrate writes earlier, and it
	// allows for an older server itself (store.BackfillSandboxEvents and
	// store.MergeSandboxReports).
	if err := s.checkOlderServers(ctx); err != nil {
		return nil, err
	}
	now := time.Now().UTC()
	if err := s.store.UpsertUser(ctx, &model.User{
		ID:        userID,
		Email:     "local@example.com",
		Provider:  "default",
		Subject:   "default",
		CreatedAt: now,
		UpdatedAt: now,
	}); err != nil {
		return nil, err
	}
	project, err := s.store.GetDefaultProjectForUser(ctx, userID)
	if err != nil {
		if !errors.Is(err, store.ErrNotFound) {
			return nil, err
		}
		project, err = s.store.CreateProjectIfNotExists(ctx, &model.Project{
			ID:          id.NewString(id.PrefixProject),
			OwnerUserID: userID,
			Name:        "Default Project",
			Default:     true,
			CreatedAt:   now,
			UpdatedAt:   now,
		})
		if err != nil {
			return nil, err
		}
	}
	if _, err := s.store.CreateProjectMemberIfNotExists(ctx, &model.ProjectMember{
		ProjectID: project.ID,
		UserID:    userID,
		Role:      model.ProjectRoleAdmin,
		CreatedAt: now,
		UpdatedAt: now,
	}); err != nil {
		return nil, err
	}
	// Seed the included harnesses and keep their images current. They start
	// unconfigured, so they are visible but not selectable until configured.
	if err := s.harnessConfigs.SeedBuiltIns(ctx, project.ID); err != nil {
		return nil, err
	}
	// The server configuration file's gateways, now that the project its
	// default handle names exists (ADR 26-10-17-271 §4).
	if err := s.store.Transaction(ctx, func(txStore *store.Store, txDB *gorm.DB) error {
		return s.gateways.ApplyConfiguredGatewaysTx(ctx, txStore, txDB)
	}); err != nil {
		return nil, fmt.Errorf("apply the server configuration file's gateways: %w", err)
	}
	if opts.skipProvider {
		return project, nil
	}
	if err := s.ensureDefaultSandboxProviderInstalled(ctx, project.ID); err != nil {
		return nil, err
	}
	return project, nil
}

// EnsureHarnessAvailable fails when a project has no harness config at all,
// after one more seeding pass, naming what was wrong with each built-in bundle
// on that pass. The rule and its reasoning
// belong to resources/harnessconfigs; the server process calls it after
// InitializeDefaults and refuses to serve when it fails.
func (s *Service) EnsureHarnessAvailable(ctx context.Context, projectID string) error {
	return s.harnessConfigs.EnsureHarnessAvailable(ctx, projectID)
}

// ensureDefaultSandboxProviderInstalled seeds the default sandbox provider and
// its pool exactly once, gated on a server_state row rather than on the records
// themselves. After seeding they are ordinary user-owned records: editing or
// deleting either is a normal, permanent action the server never undoes.
func (s *Service) ensureDefaultSandboxProviderInstalled(ctx context.Context, projectID string) error {
	if _, err := s.store.GetServerState(ctx, defaultProviderInstalledStateKey); err == nil {
		return nil
	} else if !errors.Is(err, store.ErrNotFound) {
		return err
	}

	defaultProvider, warning, err := defaultSandboxProviderForOS(ctx, projectID, id.NewString(id.PrefixSandboxProvider), s.options.ListenEndpoints)
	if err != nil {
		return err
	}
	installed := false
	err = s.store.Transaction(ctx, func(txStore *store.Store, _ *gorm.DB) error {
		if _, err := txStore.GetServerState(ctx, defaultProviderInstalledStateKey); err == nil {
			return nil
		} else if !errors.Is(err, store.ErrNotFound) {
			return err
		}

		if _, err := txStore.GetProject(ctx, projectID); err != nil {
			return err
		}
		// A server started with the install off can have a provider of the
		// same name that the configuration file keeps, and that name is the
		// file's (ADR 26-12-21-261 §6): the install takes the next free one,
		// as its pool does, rather than failing every start.
		if err := txStore.LockProject(ctx, projectID); err != nil {
			return err
		}
		name, err := freeDefaultProviderName(ctx, txStore, projectID, defaultProvider.Name)
		if err != nil {
			return err
		}
		defaultProvider.Name = name
		if err := txStore.CreateSandboxProviderInstance(ctx, defaultProvider); err != nil {
			return err
		}
		if err := s.ensureDefaultPool(ctx, txStore, defaultProvider); err != nil {
			return err
		}

		value, err := json.Marshal(map[string]any{
			"installed":          true,
			"os":                 runtime.GOOS,
			"providerInstanceId": defaultProvider.ID,
			"providerType":       defaultProvider.Type,
		})
		if err != nil {
			return err
		}
		if err := txStore.CreateServerState(ctx, &model.ServerState{
			Key:   defaultProviderInstalledStateKey,
			Value: value,
		}); err != nil {
			return err
		}
		installed = true
		return nil
	})
	if err == nil && installed && warning != "" {
		slog.WarnContext(ctx, warning)
		if s.options.StartupWarning != nil {
			s.options.StartupWarning(warning)
		}
	}
	return err
}

// ensureDefaultPool seeds a pool against the built-in provider instance and,
// if the project has no default pool, points its DefaultPoolID at it, so
// `discobox run` works with zero configuration. It runs exactly once, in the
// same transaction that installs the default provider — if the user later
// deletes the pool (or the provider), it is not recreated.
//
// On a first boot the project has no pools, so the pool is "Default" and
// becomes the default. A server that ran with installDefaultProvider off can
// install later, into a project its users have already set up: the pool then
// takes the first free name after "Default", rather than failing every start
// on the unique name, and a default pool they chose stays their default.
func (s *Service) ensureDefaultPool(ctx context.Context, appStore *store.Store, defaultProvider *model.SandboxProviderInstance) error {
	name, err := freeDefaultPoolName(ctx, appStore, defaultProvider.ProjectID)
	if err != nil {
		return err
	}
	pool := &model.Pool{
		ID:        id.NewString(id.PrefixPool),
		ProjectID: defaultProvider.ProjectID,
		PoolManifest: model.PoolManifest{
			Name:               name,
			ProviderInstanceID: defaultProvider.ID,
			// Every built-in provider's sandboxes run linux, and a pool made
			// now names the OS its agent is held to (ADR 26-11-11-963 §1).
			SandboxOS: platform.Linux,
			// The dev loop's pool can be profiled from its first start.
			Profiling: s.options.DefaultPoolProfiling,
		},
	}
	if s.poolControlPlane != nil {
		defaults := s.poolControlPlane.OutboundDefaults
		_, specific := defaults.ByPool[pool.ID]
		if !defaults.Configured && !specific {
			intent, err := pooloutbound.NestedBootstrap("/etc/discobox/sandbox.json")
			if err != nil {
				return fmt.Errorf("nested pool outbound bootstrap: %w", err)
			}
			if intent != nil {
				if err := appStore.SetPoolProxy(ctx, pool, intent); err != nil {
					return err
				}
				pool.ProxyBootstrap = true
			}
		}
	}
	if err := appStore.CreatePool(ctx, pool); err != nil {
		return err
	}
	project, err := appStore.GetProject(ctx, defaultProvider.ProjectID)
	if err != nil {
		return err
	}
	if project.DefaultPoolID != "" {
		return nil
	}
	project.DefaultPoolID = pool.ID
	return appStore.UpsertProject(ctx, project)
}

// freeDefaultPoolName is "Default", or "Default 2", "Default 3" and so on when
// the project already has a pool by that name.
func freeDefaultPoolName(ctx context.Context, appStore *store.Store, projectID string) (string, error) {
	for n := 1; ; n++ {
		name := "Default"
		if n > 1 {
			name = fmt.Sprintf("Default %d", n)
		}
		_, err := appStore.GetPoolByName(ctx, projectID, name)
		if errors.Is(err, store.ErrNotFound) {
			return name, nil
		}
		if err != nil {
			return "", err
		}
	}
}

// freeDefaultProviderName is name, or the first of "name 2", "name 3", and
// so on that no provider the configuration file keeps in the project has.
func freeDefaultProviderName(ctx context.Context, appStore *store.Store, projectID, name string) (string, error) {
	for n := 1; ; n++ {
		candidate := name
		if n > 1 {
			candidate = fmt.Sprintf("%s %d", name, n)
		}
		taken, err := appStore.ConfigManagedProviderNamed(ctx, projectID, candidate, "")
		if err != nil {
			return "", err
		}
		if !taken {
			return candidate, nil
		}
	}
}

func defaultSandboxProviderForOS(ctx context.Context, projectID, providerID string, listenEndpoints []string) (*model.SandboxProviderInstance, string, error) {
	provider := &model.SandboxProviderInstance{
		ID:        providerID,
		ProjectID: projectID,
	}
	switch runtime.GOOS {
	case "linux":
		krunErr := libkrun.CheckHost(ctx, libkrun.Config{}, true)
		if krunErr == nil {
			provider.Type = libkrun.ProviderType
			provider.Name = "libkrun"
			for _, listen := range listenEndpoints {
				if parsed, err := endpoint.Parse(listen); err == nil && parsed.Scheme == "unix" {
					provider.Config, err = json.Marshal(map[string]string{"controlPlaneSocket": "unix://" + parsed.Value})
					if err != nil {
						return nil, "", fmt.Errorf("encode default libkrun config: %w", err)
					}
					break
				}
			}
			return provider, "", nil
		}
		probeCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		if dockerErr := providerdocker.CheckHost(probeCtx); dockerErr != nil {
			return nil, "", fmt.Errorf("no usable driver for the default pool: libkrun is unavailable (%w); Docker is unavailable (%w)", krunErr, dockerErr)
		}
		provider.Type = "docker"
		provider.Name = "Docker"
		provider.Config = defaultDockerProviderConfig()
		return provider, fmt.Sprintf("libkrun is unavailable (%v). Using Docker for the Default pool: sandboxes share the host kernel without a VM isolation boundary.", krunErr), nil
	case "darwin":
		// Every field of the vz config has a default (see its Definition), so the
		// built-in instance carries no configuration of its own, exactly as on
		// Windows. A Mac therefore gets a working default pool with nothing
		// installed and nothing configured, which is the whole point of ADR 0062:
		// the guest image is pulled from a registry and the pool builds its own
		// images inside the VM it boots.
		provider.Type = "vz"
		provider.Name = "macOS"
	case "windows":
		// Every field of the wslc config has a default (see its Definition), so
		// the built-in instance carries no configuration of its own.
		provider.Type = "wslc"
		provider.Name = "Windows"
	default:
		// Disabled so it takes no pools; nothing of it is ever built, since
		// no provider serves type `unsupported` (ADR 26-11-22-507 §2).
		provider.Type = "unsupported"
		provider.Name = runtime.GOOS
		provider.Disabled = true
	}
	return provider, "", nil
}

func defaultDockerProviderConfig() model.RawJSON {
	config := map[string]any{
		"bindDockerSocket": "/var/run/docker.sock",
		"agentPort":        providerdocker.DefaultAgentPort(),
	}
	if hostMounts := defaultDockerHostMounts(); len(hostMounts) > 0 {
		config["hostMounts"] = hostMounts
	}
	data, err := json.Marshal(config)
	if err != nil {
		return nil
	}
	return data
}

func defaultDockerHostMounts() []providerdocker.HostMount {
	candidates := []string{"/home", "/Users"}
	mounts := make([]providerdocker.HostMount, 0, len(candidates))
	for _, candidate := range candidates {
		info, err := os.Stat(candidate)
		if err != nil || !info.IsDir() {
			continue
		}
		mounts = append(mounts, providerdocker.HostMount{Source: candidate, ReadOnly: true})
	}
	return mounts
}
