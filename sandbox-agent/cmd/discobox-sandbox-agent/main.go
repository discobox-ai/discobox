// Command discobox-sandbox-agent is the sandbox agent, and by the name it is
// invoked under it is also each command in personalities.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"syscall"
	"time"

	"github.com/coreos/go-systemd/v22/activation"
	"github.com/discobox-ai/discobox/pkg/agentlayer"
	"github.com/discobox-ai/discobox/pkg/provisionspec"
	"github.com/discobox-ai/discobox/proxy/bridge"
	"github.com/discobox-ai/discobox/sandbox-agent/agenttls"
	"github.com/discobox-ai/discobox/sandbox-agent/boot"
	"github.com/discobox-ai/discobox/sandbox-agent/config"
	"github.com/discobox-ai/discobox/sandbox-agent/consolepty"
	"github.com/discobox-ai/discobox/sandbox-agent/desktop"
	"github.com/discobox-ai/discobox/sandbox-agent/dnsstub"
	"github.com/discobox-ai/discobox/sandbox-agent/dockercache"
	"github.com/discobox-ai/discobox/sandbox-agent/execs"
	"github.com/discobox-ai/discobox/sandbox-agent/files"
	harnesshooks "github.com/discobox-ai/discobox/sandbox-agent/hooks"
	"github.com/discobox-ai/discobox/sandbox-agent/intake"
	"github.com/discobox-ai/discobox/sandbox-agent/monitors"
	"github.com/discobox-ai/discobox/sandbox-agent/monitors/builtin"
	"github.com/discobox-ai/discobox/sandbox-agent/nestedbridge"
	"github.com/discobox-ai/discobox/sandbox-agent/primaryrun"
	"github.com/discobox-ai/discobox/sandbox-agent/provision"
	"github.com/discobox-ai/discobox/sandbox-agent/proxyenv"
	"github.com/discobox-ai/discobox/sandbox-agent/rexexec"
	"github.com/discobox-ai/discobox/sandbox-agent/secretswatch"
	"github.com/discobox-ai/discobox/sandbox-agent/server"
	"github.com/discobox-ai/discobox/sandbox-agent/sourceconverge"
	"github.com/discobox-ai/discobox/sandbox-agent/sourcesready"
	agentstore "github.com/discobox-ai/discobox/sandbox-agent/store"
	"github.com/discobox-ai/discobox/sandbox-agent/terminal"
	"github.com/discobox-ai/discobox/sandbox-agent/workload"
)

// personalities are the commands this binary is when invoked by argv[0]
// under another name, through the links the image lays (ADR 26-10-16-423 §7).
// They always ship at the agent's version, so one Go runtime serves them all;
// each keeps the flags and behavior it had as a binary of its own.
// discobox-access is not one: it is a client of a portable protocol and stays
// its own binary (access/DESIGN.md).
var personalities = map[string]func(args []string) int{
	"discobox-hook-publish": runHookPublish,
	"discobox-ca-anchor":    runCAAnchor,
	"discobox-ssh-proxy":    runSSHProxy,
	"discobox-power":        runPower,
	"discobox-monitor":      runMonitor,
	// Waits for a feature, and is what a placeholder command runs.
	"discobox-provision": runProvisionCommand,
	// On a directory prepended to containerd's and dockerd's PATH.
	"runc": runRunc,
	// Ahead of the real CLI on PATH. See the dockercache package.
	"docker": dockercache.Run,
}

func main() {
	os.Exit(run(filepath.Base(os.Args[0]), os.Args[1:]))
}

func run(name string, args []string) int {
	if personality, ok := personalities[name]; ok {
		return personality(args)
	}
	// discobox-provision by subcommand, for a maker that execs the agent by
	// its own path: a container's or machine's exec names no argv[0] apart
	// from the program it runs (ADR 26-10-24-953 §2).
	if len(args) > 0 && args[0] == "provision" {
		return runProvisionCommand(args[1:])
	}
	// What the harness terminals' runner and the restore hook run.
	if len(args) > 0 && args[0] == primaryrun.Command {
		return primaryrun.Run(args[1:])
	}
	if len(args) > 0 && args[0] == "hook-publish" {
		return runHookPublish(args[1:])
	}
	// What an enabled monitor instance's exec runs (ADR 26-10-31-073 §4).
	if len(args) > 0 && args[0] == monitors.RunnerCommand {
		return runMonitorRunner(args[1:])
	}
	// What a built-in monitor's declared script execs (monitors/builtin).
	if len(args) > 0 && args[0] == builtin.Command {
		return runMonitorBuiltin(args[1:])
	}
	// The pool console's terminal, made here because the exec that runs it
	// has none (ADR 26-12-11-469 §1).
	if len(args) > 0 && args[0] == agentlayer.ConsolePTYCommand {
		return consolepty.Run(args[1:], os.Stdin, os.Stdout, os.Stderr)
	}
	// A program held until the agent has put it in the workload (ADR
	// 26-12-12-200 §2).
	if len(args) > 0 && args[0] == workload.HoldCommand {
		return workload.RunHold(args[1:])
	}
	if len(args) > 0 && args[0] == "exec-shim" {
		return runExecShim(args[1:])
	}
	// A rex block's program for one exec run (ADR 26-12-08-817 §4), and what
	// keeps that run from outside it (ADR 26-12-12-338 §2).
	if len(args) == 3 && args[0] == rexexec.LauncherCommand {
		return execs.RunRexLauncher(args[1], args[2])
	}
	if len(args) == 2 && args[0] == execs.KeeperCommand {
		return execs.RunRexKeeper(args[1], func(ctx context.Context, path string) (execs.RexKeeperStore, error) {
			return agentstore.Open(ctx, path)
		})
	}
	// One files API operation, as the user the agent started it as (ADR
	// 26-10-22-499 §2).
	if len(args) > 0 && args[0] == files.HelperCommand {
		return files.RunHelper(os.Stdin, os.Stdout)
	}
	if len(args) == 2 && args[0] == execs.UnixDialCommand {
		if err := execs.RunUnixDialHelper(args[1]); err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
		return 0
	}
	if len(args) > 0 && args[0] == "proxy-bridge" {
		return runProxyBridge(args[1:])
	}
	if len(args) > 0 && args[0] == "render-proxy-env" {
		return runRenderProxyEnv(args[1:])
	}
	if len(args) > 0 && args[0] == "desktop" {
		return runDesktop(args[1:])
	}
	// git's credential helper for the sandbox's source origins, which git
	// runs as the user fetching (ADR 0126 §4).
	if len(args) > 0 && args[0] == "git-credential" {
		if err := sourceconverge.RunHelper(args[1:], os.Stdin, os.Stdout); err != nil {
			slog.Error("git credential helper", "error", err)
			return 1
		}
		return 0
	}
	// discobox-wire.service: a sandbox's boot, a pool container's (ADR
	// 26-10-10-767) or a machine's (ADR 26-11-02-023).
	if len(args) > 0 && args[0] == "wire" {
		// The machine drop-in's ExecCondition: this agent mounts a machine's
		// volumes (ADR 26-11-02-023). An agent from before ignores the flag.
		if len(args) > 1 && args[1] == "--can-mount-machine" {
			return 0
		}
		// discobox-wire-in-place.service: a machine wired on the running
		// machine, which apply starts (ADR 26-11-23-458 §2).
		if len(args) > 1 && args[1] == "--in-place" {
			if err := boot.WireInPlace(slog.Default()); err != nil {
				slog.Error("wire sandbox in place", "error", err)
				return 1
			}
			return 0
		}
		if err := boot.Wire(slog.Default()); err != nil {
			slog.Error("wire sandbox", "error", err)
			return 1
		}
		return 0
	}
	// The taker's exec: provisions a snapshot (ADR 26-11-03-986 §1).
	if len(args) > 0 && args[0] == agentlayer.SnapshotCommand {
		return runSnapshot(args[1:])
	}
	if len(args) > 0 && args[0] == "export" {
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer stop()
		return boot.Export(ctx, slog.Default(), args[1:], os.Stdout)
	}
	var configPath string
	var dropToAccountOnLoad bool
	flags := flag.NewFlagSet("discobox-sandbox-agent", flag.ContinueOnError)
	flags.StringVar(&configPath, "config", config.DefaultPath, "path to sandbox manifest")
	flags.BoolVar(&dropToAccountOnLoad, dropToAccountFlag, false, "once the manifest names the sandbox's account, give it the agent's state and run as it")
	if err := flags.Parse(args); err != nil {
		return 2
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	// Before anything the agent starts: the agent is protected from a global
	// out-of-memory kill, the box's workload is capped below its memory, so
	// the agent keeps a reserve the workload cannot reach, and what the agent
	// starts does not keep its protection (ADR 26-12-12-200 §§1, 2).
	workload.Protect(slog.Default())
	workloadLimits := workload.Apply(ctx, slog.Default())
	go workload.Unprotect(ctx)
	// The agent is a service of the guest's own init, not necessarily started
	// after the bootstrap is in place: a VM's backend places sandbox.json
	// through the running guest, so the agent may start first, and it waits
	// rather than exiting (ADR 26-10-09-143 §1). The backend places the file
	// whole, as a rename, so what appears is what is read. In a container
	// discobox-wire.service bound it in place before local-fs.target, and this
	// returns at once.
	if err := sourcesready.Wait(ctx, configPath, slog.Default()); err != nil {
		if errors.Is(err, context.Canceled) {
			return 0
		}
		slog.Error("wait for the sandbox bootstrap", "path", configPath, "error", err)
		return 1
	}
	// A box made from a snapshot takes an identity of its own before anything
	// else reads one (ADR 26-11-03-986 §3).
	if err := takeIdentity(ctx); err != nil {
		slog.Error("give the box an identity of its own", "error", err)
		return 1
	}
	// Where nothing was wired, the provisioning happens here, before anything
	// can launch a process as the sandbox user.
	if err := boot.Provision(slog.Default(), configPath); err != nil {
		slog.Error("provision sandbox", "error", err)
		return 1
	}
	cfg, err := config.Load(configPath)
	if err != nil {
		slog.Error("load config", "error", err)
		return 1
	}
	// Before anything is written or served: what the agent makes from here on
	// is the account's (see dropToAccountFlag).
	if dropToAccountOnLoad {
		acct, dropped, err := dropToAccount(cfg, configPath)
		if err != nil {
			slog.Error("drop to the sandbox's account", "error", err)
			return 1
		}
		if dropped {
			slog.Info("running as the sandbox's account", "account", acct.Name, "uid", acct.UID)
		}
	}
	// The pool's proxy is a box's only way out (ADR 0126 §6), and what the
	// agent provisions reaches the network through it: apt, a download, a
	// feature's script. systemd hands the agent none of the container's
	// environment, so it takes the bootstrap's proxy-trust env itself.
	if runtime.GOOS == "linux" {
		if err := exportProxyEnv(configPath); err != nil {
			slog.Warn("take the sandbox's proxy environment", "error", err)
		}
	}
	// Before anything is served: the intake puts back the files its kept
	// document implies, which a restart may have lost (/run is a tmpfs), so
	// nothing reads a file the pool already replaced (ADR 0126 §3). It is
	// opened after sandbox.json because sandbox.json — the static bootstrap —
	// names whose sandbox this is, which decides whether the kept document is
	// this sandbox's to restore, and where its pool is, which the bridges are
	// rendered from (ADR 26-10-08-127). A restore that fails is not fatal: the
	// pool's next delivery repairs it.
	layout := intake.DefaultLayout()
	// The box's SOCKS credential is its user's alone, as its raw secrets
	// are (ADR 26-12-12-398 §5).
	var sshUser *intake.FileOwner
	if uid, gid := cfg.ExecDefaults.UID, cfg.ExecDefaults.GID; uid != nil && gid != nil {
		sshUser = &intake.FileOwner{UID: int(*uid), GID: int(*gid)}
	}
	// The delivered secrets are served from memory, and the intake has them
	// re-read before it publishes readiness, so that nothing waiting on the
	// gate starts without them.
	secrets := secretswatch.Watch(ctx, layout.SecretsPath, layout.SecretMetadataPath, func(err error) {
		slog.Warn("sandbox agent secrets watch", "error", err)
	})
	runtimeConfig, err := intake.Open(ctx, intake.Config{
		Layout: layout,
		Owner: intake.Owner{
			ProjectID: cfg.Identity.ProjectID,
			SandboxID: cfg.Identity.SandboxID,
			PoolID:    cfg.Identity.PoolID,
		},
		Pool:          cfg.Pool,
		Activate:      intake.UnitActivator(layout.ProxyDir, slog.Default()),
		ReloadSecrets: secrets.Reload,
		Sources:       cfg.Sources,
		User:          sshUser,
	})
	if err != nil {
		slog.Warn("restore runtime config", "error", err)
	}
	// The box provisions in the background while the agent serves (ADR
	// 26-10-16-423 §5): the primary terminal and the declared services wait
	// for its readiness, never the agent. Only a Linux box provisions, and
	// only it keeps provision.json.
	statusPath := ""
	if runtime.GOOS == "linux" {
		statusPath = provisionspec.StatusPath
	}
	tracker := provision.NewTracker(statusPath)
	// Save-back is gone (ADR 26-12-18-506 §1): what an older agent kept for
	// it is removed, and nothing here reads it again. The sentinels it
	// recorded join the history first, so a file still holding one is
	// repaired (§5); a failed import keeps the state for the next start to
	// try again.
	imported := true
	if cfg.DatabasePath != "" {
		if err := terminal.ImportCaptureSentinels(config.SentinelHistoryPath(cfg.DatabasePath), filepath.Join(config.CaptureRecoveryDir(cfg.DatabasePath), "checkpoint.json")); err != nil {
			slog.Warn("import an older agent's delivered sentinels; keeping its capture state", "error", err)
			imported = false
		}
	}
	if imported {
		if err := terminal.RemoveCaptureState(terminal.CaptureStateDirectory, config.CaptureRecoveryDir(cfg.DatabasePath)); err != nil {
			slog.Warn("remove an older agent's harness capture state", "error", err)
		}
	}
	serverConfig := server.ConfigFromHarnessConfig(cfg)
	serverConfig.RuntimeConfig = runtimeConfig
	serverConfig.SecretEnv = secrets.Env
	serverConfig.SecretMetadata = secrets.Metadata
	serverConfig.Provision = tracker
	// Provisioning commands run the box's code, so each is put in a scope of
	// its own in the workload (ADR 26-12-12-200 §2), by a unit manager of
	// provisioning's own: the execs' managers each hold a connection that
	// watches their units, which takes one subscriber. Only a Linux box
	// provisions.
	var containProvision func(context.Context, int) error
	if runtime.GOOS == "linux" {
		units := execs.NewUnitManager(serverConfig.RuntimeDir)
		containProvision = func(ctx context.Context, pid int) error {
			return units.Contain(ctx, execs.ContainRequest{PID: pid, Name: "provision"})
		}
	}
	serverConfig.WorkloadCap = workloadLimits.Cap
	serverConfig.ClearCaches = func() ([]string, error) { return boot.ClearCaches(configPath) }
	// What failed to provision can be run again in place, from the API or
	// from inside the box (ADR 26-11-11-560 §5). Only a Linux box provisions.
	if runtime.GOOS == "linux" {
		reprovision := &reprovisioner{ctx: ctx, tracker: tracker, runtimeConfig: runtimeConfig, configPath: configPath, features: cfg.Features, contain: containProvision}
		tracker.EnableAutomaticRetry(ctx, func(status provisionspec.Status) {
			reprovision.run(!hasPending(status))
		})
		serverConfig.Reprovision = reprovision.Reprovision
		go func() {
			if err := provision.WatchRetries(ctx, provision.RetryDir, func() { reprovision.Reprovision() }); err != nil {
				slog.Warn("reprovision requests from inside the box are unavailable", "dir", provision.RetryDir, "error", err)
			}
		}()
	}
	go func() {
		if err := provisionBox(ctx, tracker, runtimeConfig, configPath, cfg.Features, false, containProvision); err != nil && !errors.Is(err, context.Canceled) {
			slog.Error("provision", "error", err)
		}
	}()
	// Its pool serves its sandboxes' agents over TLS, with the keypair it
	// placed and renews in the runtime-config document, or plain HTTP, as the
	// bootstrap says (ADR 26-10-29-481 §3).
	if cfg.TLS {
		serverConfig.TLS = agenttls.NewKeypair(layout.AgentTLSDir)
	}
	if err := server.Serve(ctx, slog.Default(), serverConfig); err != nil && !errors.Is(err, context.Canceled) {
		slog.Error("serve sandbox agent", "error", err)
		return 1
	}
	return 0
}

func runHookPublish(args []string) int {
	var provider, event string
	flags := flag.NewFlagSet("discobox-hook-publish", flag.ContinueOnError)
	flags.StringVar(&provider, "provider", "", "harness hook provider")
	flags.StringVar(&event, "event", "", "harness hook event")
	if err := flags.Parse(args); err != nil {
		return 2
	}
	payload, err := io.ReadAll(os.Stdin)
	if err != nil {
		slog.Error("read hook payload", "error", err)
		return 1
	}
	if len(payload) == 0 {
		payload = []byte(`{}`)
	}
	if !json.Valid(payload) {
		wrapped, err := json.Marshal(map[string]string{"raw": string(payload)})
		if err != nil {
			slog.Error("wrap hook payload", "error", err)
			return 1
		}
		payload = wrapped
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := harnesshooks.Publish(ctx, os.Getenv(harnesshooks.SocketEnv), harnesshooks.Message{
		TerminalID: os.Getenv(harnesshooks.TerminalIDEnv),
		Provider:   provider,
		Event:      event,
		Payload:    payload,
	}); err != nil {
		slog.Error("publish hook", "error", err)
		return 0
	}
	return 0
}

// runProxyBridge runs the sandbox-local forwarder that routes sandbox proxy
// traffic to the pool proxy over mTLS.
func runProxyBridge(args []string) int {
	var configPath, bridgeInterface, publishPath string
	var bridgeTimeout time.Duration
	var dns bool
	flags := flag.NewFlagSet("discobox-sandbox-agent proxy-bridge", flag.ContinueOnError)
	flags.StringVar(&configPath, "config", "/etc/discobox/proxy/bridge.json", "path to proxy bridge config")
	flags.StringVar(&bridgeInterface, "bridge-interface", "", "discover the listen address from this interface instead of the config (e.g. docker0)")
	flags.StringVar(&publishPath, "publish", nestedbridge.DefaultPublishPath, "where to publish the discovered listen address")
	flags.DurationVar(&bridgeTimeout, "bridge-timeout", 2*time.Minute, "how long to wait for the bridge interface to get an address")
	flags.BoolVar(&dns, "dns", false, "also run the sandbox's DNS stub, at the dnsListenAddress the config names")
	if err := flags.Parse(args); err != nil {
		return 2
	}
	cfg, err := bridge.LoadFile(configPath)
	if err != nil {
		slog.Error("read proxy bridge config", "error", err)
		return 1
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	if dns && !cfg.DNSSystemResolver {
		if err := dnsstub.RestoreSystemResolver(); err != nil {
			slog.Warn("restore provider resolver", "error", err)
		}
	}

	// The sandbox's DNS stub rides the sandbox's own instance (--dns), not the
	// nested-Docker one, since both reach the pool with this keypair. Its
	// failing is logged, never fatal: a sandbox that cannot resolve external
	// names can still reach everything through here.
	switch dnsConfig, err := dnsstub.LoadConfig(configPath); {
	case !dns:
	case errors.Is(err, dnsstub.ErrNoDNS):
		// A pool from before sandbox DNS set no DNS server on this container
		// either, so there is nothing to answer for.
		slog.Info("sandbox dns stub not started", "reason", err)
	case err != nil:
		slog.Error("load sandbox dns config", "error", err)
	default:
		go runDNSStub(ctx, dnsConfig)
	}

	// The bridge-facing instance binds whatever subnet dockerd chose for its
	// default bridge, rather than a pinned address: daemon.json sets no "bip",
	// so the address is not knowable until docker0 exists. This unit is pulled
	// up alongside dockerd (docker.service.d/proxy-bridge.conf), so the bridge
	// may still be moments away when we start. See the nestedbridge package.
	if bridgeInterface != "" {
		discovered, err := nestedbridge.WaitForAddress(ctx, bridgeInterface, bridgeTimeout)
		if err != nil {
			slog.Error("wait for nested docker bridge", "interface", bridgeInterface, "error", err)
			return 1
		}
		cfg.ListenAddress = discovered
		// Publish before serving: the runc wrapper reads this to tell nested
		// containers which address to use, and an unpublished address is
		// better than a stale one.
		if err := nestedbridge.Publish(publishPath, discovered); err != nil {
			slog.Error("publish nested bridge address", "error", err)
			return 1
		}
		slog.Info("discovered nested docker bridge", "interface", bridgeInterface, "addr", discovered)
	}

	forwarder, err := bridge.New(ctx, bridge.Config{
		ListenAddress: cfg.ListenAddress,
		Pool:          cfg.Dial(cfg.UpstreamURL),
		LocalSubnets:  nestedbridge.LocalSubnets,
	})
	if err != nil {
		slog.Error("create proxy bridge", "error", err)
		return 1
	}
	// The loopback instance may still arrive as a systemd-passed listener; the
	// bridge-facing one binds the address it just discovered.
	activationListeners, err := activation.Listeners()
	if err != nil {
		slog.Error("read systemd activation listeners", "error", err)
		return 1
	}
	errCh := make(chan error, 2)
	// The egress bridge also serves discobox-ssh-proxy on a socket only the
	// box's user reaches, the one way the SOCKS credential reaches it (ADR
	// 26-12-12-398 §5). Without it the box's SSH still reaches the pool,
	// only unproven, so a failure is logged and the bridge serves on.
	if cfg.SSHSocket != nil {
		if listener, err := cfg.SSHSocket.Listen(ctx); err != nil {
			slog.Error("listen for discobox-ssh-proxy", "socket", cfg.SSHSocket.Path, "error", err)
		} else {
			slog.Info("sandbox proxy bridge serving discobox-ssh-proxy", "socket", cfg.SSHSocket.Path)
			go func() { errCh <- forwarder.Serve(listener) }()
		}
	}
	go func() {
		if len(activationListeners) > 0 {
			slog.Info("sandbox proxy bridge serving on activation socket", "addr", activationListeners[0].Addr(), "worker", cfg.UpstreamURL)
			errCh <- forwarder.Serve(activationListeners[0])
			return
		}
		slog.Info("sandbox proxy bridge serving", "addr", cfg.ListenAddress, "worker", cfg.UpstreamURL)
		errCh <- forwarder.ListenAndServe()
	}()
	select {
	case <-ctx.Done():
		_ = forwarder.Close()
		return 0
	case err := <-errCh:
		_ = forwarder.Close()
		if err != nil {
			slog.Error("proxy bridge failed", "error", err)
			return 1
		}
		return 0
	}
}

// runDNSStub keeps the sandbox's DNS stub running until ctx ends. A failed
// start is retried with backoff, as systemd would restart a unit of its own:
// nothing else notices a sandbox without DNS, since its egress still works.
func runDNSStub(ctx context.Context, cfg dnsstub.Config) {
	delay := time.Second
	for {
		err := dnsstub.Run(ctx, slog.Default(), cfg)
		if ctx.Err() != nil {
			return
		}
		slog.Error("sandbox dns stub failed; retrying", "error", err, "in", delay)
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
		delay = min(2*delay, 30*time.Second)
	}
}

// runRenderProxyEnv regenerates the systemd EnvironmentFile docker.service
// reads its proxy-trust env from. It runs as discobox-render-proxy-env.service,
// ordered before docker.service, since dockerd is started by docker.socket
// activation rather than spawned by sandbox-agent and so inherits none of the
// sandbox's proxy env any other way. See the proxyenv package.
func runRenderProxyEnv(args []string) int {
	var sandboxJSON, out string
	flags := flag.NewFlagSet("discobox-sandbox-agent render-proxy-env", flag.ContinueOnError)
	flags.StringVar(&sandboxJSON, "sandbox-json", proxyenv.DefaultSandboxJSON, "path to sandbox manifest")
	flags.StringVar(&out, "out", proxyenv.DefaultOutputPath, "path to write the rendered EnvironmentFile")
	if err := flags.Parse(args); err != nil {
		return 2
	}
	if err := proxyenv.WriteFile(sandboxJSON, out); err != nil {
		slog.Error("render proxy env", "error", err)
		return 1
	}
	return 0
}

// runDesktop runs the desktop viewer: the branded page on 6900 that embeds
// noVNC, sizes the X screen to the browser window, and writes what a person
// draws on the desktop somewhere the agent working in this sandbox can read it.
// See the desktop package.
func runDesktop(args []string) int {
	if len(args) > 0 && args[0] == "prepare-session" {
		return runDesktopPrepareSession(args[1:])
	}
	var cfg desktop.Config
	flags := flag.NewFlagSet("discobox-sandbox-agent desktop", flag.ContinueOnError)
	flags.StringVar(&cfg.Addr, "addr", desktop.DefaultAddr, "address to serve on when systemd passes no socket")
	flags.StringVar(&cfg.Display, "display", ":0", "X display to serve and size")
	flags.StringVar(&cfg.FeedbackDir, "feedback-dir", desktop.DefaultFeedbackDir, "directory holding the annotation record")
	flags.StringVar(&cfg.WebsockifyURL, "websockify", desktop.DefaultWebsockify, "VNC websocket proxy to front")
	flags.StringVar(&cfg.NoVNCDir, "novnc-dir", desktop.DefaultNoVNCDir, "directory holding the noVNC client")
	flags.StringVar(&cfg.BrandDir, "brand-dir", desktop.DefaultBrandDir, "directory holding the brand assets")
	flags.StringVar(&cfg.TokenPath, "token-file", desktop.TokenPath, "file holding the access token every request must carry")
	if err := flags.Parse(args); err != nil {
		return 2
	}
	// Socket-activated in the image, so the port is listening from boot and
	// nothing runs until a browser asks for the page.
	listeners, err := activation.Listeners()
	if err != nil {
		slog.Error("read systemd activation listeners", "error", err)
		return 1
	}
	var listener net.Listener
	if len(listeners) > 0 {
		listener = listeners[0]
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := desktop.Serve(ctx, slog.Default(), cfg, listener); err != nil {
		slog.Error("serve desktop viewer", "error", err)
		return 1
	}
	return 0
}

// runDesktopPrepareSession is the desktop session's ExecStartPre: it brings the
// X server to the scale the session is about to start at.
func runDesktopPrepareSession(args []string) int {
	var cfg desktop.Config
	flags := flag.NewFlagSet("discobox-sandbox-agent desktop prepare-session", flag.ContinueOnError)
	flags.StringVar(&cfg.Display, "display", ":0", "X display to prepare")
	if err := flags.Parse(args); err != nil {
		return 2
	}
	scale, err := desktop.PrepareSession(context.Background(), cfg)
	if err != nil {
		slog.Error("prepare the desktop session", "scale", scale, "error", err)
		return 1
	}
	slog.Info("desktop session prepared", "scale", scale)
	return 0
}

// shimGCPercent and shimMemoryLimit are the exec-shim's garbage collector
// settings. A shim lives as long as its command, idle most of that time, and
// keeps the heap a burst of output (a build, a test run) grew it to, up to
// twice its live heap at Go's default GOGC=100. Measured, a TTY shim flooded
// with output holds ~11 MB live and settles at ~25 MB; at GOGC=50 it settles
// at ~20 MB, for ~7% more CPU while the burst lasts.
//
// GOGC scales with the live heap. A fixed limit near it does not: a shim
// whose live heap neared a 16 MiB limit spent ~23 times the CPU collecting.
// So the limit is only a soft backstop for an outlier, several times the
// steady state, never the setting an ordinary shim collects by. What can
// reach it is a heap that really is that large: the transcript's queue has no
// cap (execs.AsyncLogger), and output streaming while a flush waits out a busy
// sqlite (up to its flushTimeout) piles up there. The collector then runs back
// to back, capped by the runtime at half the shim's CPU, until the flush
// drains the queue; without the limit the same shim would keep that heap.
const (
	shimGCPercent   = 50
	shimMemoryLimit = 64 << 20
)

// tuneShimGC sets shimGCPercent and shimMemoryLimit, each unless GOGC or
// GOMEMLIMIT already set it. They are set in the process, not as the unit's
// environment: the shim hands its own environment to the command it runs,
// and a user's Go program must not inherit the shim's settings.
func tuneShimGC() {
	if _, set := os.LookupEnv("GOGC"); !set {
		debug.SetGCPercent(shimGCPercent)
	}
	if _, set := os.LookupEnv("GOMEMLIMIT"); !set {
		debug.SetMemoryLimit(shimMemoryLimit)
	}
}

func runExecShim(args []string) int {
	tuneShimGC()
	parsed, err := execs.ParseShimArgs(args)
	if err != nil {
		slog.Error("parse exec shim arguments", "error", err)
		return 2
	}
	cfg := parsed.Config
	// Taken before anything else this process starts, so the command never
	// inherits the descriptor whose release tells the supervisor this shim is
	// gone (execs.Supervisor).
	if parsed.Lifetime != nil {
		if err := execs.HoldLifetime(*parsed.Lifetime); err != nil {
			slog.Error("hold exec shim lifetime", "execID", cfg.ExecID, "error", err)
			return 1
		}
	}
	databasePath := parsed.DatabasePath
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	// The exec-shim is its own OS process (a unit the execs.UnitManager starts),
	// separate from the main sandbox-agent server that owns the long-lived
	// store — it opens its own connection to the same sqlite file to write
	// this exec's transcript (execs.LogSink, see docs/adr/0028). Fail hard on
	// error rather than falling back to an unlogged exec: silently degrading
	// here would defeat the durability this exists for.
	logStore, err := agentstore.Open(ctx, databasePath)
	if err != nil {
		slog.Error("open exec shim log store", "execID", cfg.ExecID, "error", err)
		return 1
	}
	defer logStore.Close()
	cfg.Logs = logStore
	cfg.Events = logStore
	// A flush failure (e.g. sqlite's busy_timeout exceeded under multi-process
	// write contention) otherwise drops a bucket's transcript data with no
	// signal at all; log it so it's at least observable.
	cfg.OnLogFlushError = func(err error) {
		slog.Error("flush exec log chunk", "execID", cfg.ExecID, "error", err)
	}
	if err := execs.RunShim(ctx, cfg); err != nil && !errors.Is(err, context.Canceled) {
		slog.Error("run exec shim", "execID", cfg.ExecID, "error", err)
		return 1
	}
	return 0
}
