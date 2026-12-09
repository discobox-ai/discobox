package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/discobox-ai/discobox/pkg/controlplane"
	"github.com/discobox-ai/discobox/pkg/endpoint"
	"github.com/discobox-ai/discobox/pkg/execstream/client"
	"github.com/discobox-ai/discobox/pkg/imagecache"
	"github.com/discobox-ai/discobox/pkg/releasemanifest"
	"github.com/discobox-ai/discobox/pkg/serverstage"
	"github.com/discobox-ai/discobox/pkg/version"
)

func (a *App) newServerCommand() *cobra.Command {
	var configFile string
	cmd := &cobra.Command{
		Use:   "server",
		Short: "Run the Discobox API server",
		Long: `Run the Discobox API server in the foreground.

The server is a separate program, and this is the command that gets one: it
stages the server this build was cut against if the machine does not have it
already, then runs it, passing through its output and its exit status.

A server binary sitting next to this one is used as it is, which is what a
development build runs. "discobox admin server stage" does the download half on
its own.

The server reads its configuration from <XDG config home>/discobox/server.yaml,
or the file --config-file or ` + ServerConfigFileEnv + ` names, and logs which
at startup. When there is no file it writes server.example.yaml beside where
the file belongs, listing every setting.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			progress := a.serverStartupLine()
			server, err := a.resolveServer(cmd.Context(), func(report serverstage.Progress) {
				progress.set(serverStageText(report))
			})
			progress.clear()
			if err != nil {
				return err
			}
			path, err := a.serverResolver(nil).runPath(server)
			if err != nil {
				return err
			}
			// Told where the image cache is, as an autolaunched server is: its
			// pools load whatever an autolaunch or a stage already put there
			// (ADR 0113). This command stages none itself; whoever runs it is
			// starting a server on purpose, and the rest are pulled.
			env := []string{ImageCacheEnv + "=" + stagedImagesRoot()}
			// Only when given, because the environment already carries
			// ServerConfigFileEnv through; and when given, even empty, which
			// is how the server is told to read no file at all.
			if cmd.Flags().Changed("config-file") {
				if configFile != "" {
					if configFile, err = filepath.Abs(configFile); err != nil {
						return fmt.Errorf("--config-file: %w", err)
					}
				}
				env = append(env, ServerConfigFileEnv+"="+configFile)
			}
			return runServerProcess(cmd, path, env)
		},
	}
	cmd.Flags().StringVar(&configFile, "config-file", "",
		"Configuration file for the server to read; empty reads none (also "+ServerConfigFileEnv+")")
	cmd.Flags().StringVar(&a.serverSource.binary, "binary", "",
		"Run this server binary instead of resolving one (also "+ServerBinaryEnv+")")
	cmd.Flags().StringVar(&a.serverSource.manifest, "manifest", "",
		"Stage from this manifest file instead of the one this build carries (also "+ServerManifestEnv+")")
	cmd.AddCommand(a.newServerStageCommand())
	cmd.AddCommand(a.newServerManifestCommand())
	cmd.AddCommand(a.newServerShutdownCommand())
	cmd.AddCommand(a.newServerMigrateDatabaseCommand())
	cmd.AddCommand(a.newServerLogsCommand())
	cmd.AddCommand(a.newStatusCommand())
	a.addPlatformServerCommands(cmd)
	return cmd
}

// serverStopGrace is how long a server is given to shut down once asked.
// Draining providers means stopping containers and VMs, which is slower than a
// process exit.
const serverStopGrace = 30 * time.Second

// runServerProcess runs the server in the foreground, as the thing this command
// stands in for, with args and with env added to this process's environment.
//
// No signal handling for the terminal's own interrupt: the child is in this
// process's group, so Ctrl-C reaches it directly, and forwarding one would
// deliver it twice. Nothing else ends it from here: no caller cancels a CLI
// command's context, so the kill CommandContext would make on one never
// happens.
func runServerProcess(cmd *cobra.Command, path string, env []string, args ...string) error {
	//nolint:gosec // The path is the resolved server binary; see serverResolver.
	server := exec.CommandContext(cmd.Context(), path, args...)
	server.Stdin = cmd.InOrStdin()
	server.Stdout = cmd.OutOrStdout()
	server.Stderr = cmd.ErrOrStderr()
	server.Env = append(os.Environ(), env...)
	if err := server.Run(); err != nil {
		var exit *exec.ExitError
		// The server's status is this command's status, silently: a server that
		// stopped has already said why, on the stderr passed through above, and
		// a second sentence about an exit code would be the CLI's own noise.
		if errors.As(err, &exit) && exit.ExitCode() >= 0 {
			return client.ExitError{Code: exit.ExitCode()}
		}
		return fmt.Errorf("run %s: %w", path, err)
	}
	return nil
}

func (a *App) newServerStageCommand() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "stage",
		Short: "Download the server this build runs and check it against the digests it was cut with",
		Long: `Download the Discobox server and verify it.

A release CLI carries a description of the server it was cut against — where
each of its files lives and what each one's SHA-256 is — and this turns that
description into files on this machine, under the state directory, one
directory per server version. An asset whose digest does not match is not kept.

The container images that server runs are staged too, into the image cache its
pools load them from instead of pulling them. Only the layers the cache does not
already hold are downloaded, each checked against its digest.

Nothing has to run this: a command that needs a server stages one on its own.
It is here so the download can be done deliberately — while there is a network,
while an image is being built, before a machine is handed to somebody — rather
than in front of the first command that wanted a server.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return a.stageServer(cmd)
		},
	}
	cmd.Flags().StringVar(&a.serverSource.manifest, "manifest", "",
		"Stage from this manifest file instead of the one this build carries (also "+ServerManifestEnv+")")
	cmd.Flags().BoolVar(&a.serverSource.force, "force", false,
		"Download and verify again even when this version is already staged")
	return cmd
}

func (a *App) stageServer(cmd *cobra.Command) error {
	resolver := a.serverResolver(nil)
	manifest, err := resolver.manifest(cmd.Context())
	if err != nil {
		return err
	}
	// Whether this call is what fetched it, asked before it happens, so the
	// report can say "already staged" rather than claiming a download that was
	// four stat calls.
	_, already := serverstage.Staged(resolver.stageRoot, manifest)
	progress := a.serverStartupLine()
	resolver.onProgress = func(report serverstage.Progress) {
		progress.set(serverStageText(report))
	}
	dir, err := resolver.stage(cmd.Context(), manifest)
	if err != nil {
		progress.clear()
		return err
	}
	// The images too: a stage is how a machine is provisioned ahead of time,
	// and whatever it leaves out a later autolaunch fetches in front of its
	// first command.
	resolver.onImageProgress = func(report imagecache.Progress) {
		progress.set(imagesStageText(report))
	}
	images, err := resolver.stageImages(cmd.Context(), filepath.Join(dir, manifest.Command))
	progress.clear()
	if err != nil {
		return fmt.Errorf("staged discobox server %s, but not the images it runs: %w", manifest.Version, err)
	}

	if a.output == "json" {
		assets := make([]map[string]any, 0, len(manifest.Assets))
		for _, asset := range manifest.Assets {
			assets = append(assets, map[string]any{
				"name":   asset.Name,
				"path":   filepath.Join(dir, asset.Name),
				"sha256": asset.SHA256,
				"urls":   asset.URLs,
			})
		}
		return writeJSON(cmd.OutOrStdout(), map[string]any{
			"version":    manifest.Version,
			"os":         manifest.OS,
			"arch":       manifest.Arch,
			"directory":  dir,
			"command":    filepath.Join(dir, manifest.Command),
			"assets":     assets,
			"staged":     !already || a.serverSource.force,
			"images":     stagedImagesJSON(images),
			"imageCache": resolver.imageRoot,
		})
	}
	out := cmd.OutOrStdout()
	if a.quiet {
		_, err := fmt.Fprintln(out, filepath.Join(dir, manifest.Command))
		return err
	}
	what := "staged"
	if already && !a.serverSource.force {
		what = "already staged"
	}
	fmt.Fprintf(out, "%s discobox server %s for %s\n", what, manifest.Version, manifest.Platform())
	for _, asset := range manifest.Assets {
		fmt.Fprintf(out, "  %s\n", filepath.Join(dir, asset.Name))
	}
	if !manifest.ForThisPlatform() {
		// Its images are named by running it, which cannot happen here.
		fmt.Fprintf(out, "no images staged: a server for %s cannot be asked which images it runs from here\n", manifest.Platform())
	}
	if len(images) > 0 {
		fmt.Fprintf(out, "images in %s\n", resolver.imageRoot)
		for _, image := range images {
			fmt.Fprintf(out, "  %s\n", image.Reference)
		}
	}
	return nil
}

func stagedImagesJSON(images []imagecache.Staged) []map[string]any {
	out := make([]map[string]any, 0, len(images))
	for _, image := range images {
		out = append(out, map[string]any{
			"reference":  image.Reference,
			"digest":     image.Digest,
			"downloaded": image.Downloaded,
		})
	}
	return out
}

func (a *App) newServerManifestCommand() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "manifest",
		Short: "Print the description of the server this build would download",
		Long: `Print the server manifest this build carries.

It says which files the server is made of, where each one is published, and
what each one's SHA-256 has to be. A build with no manifest — every build that
is not a release — says so and exits non-zero.

When DISCOBOX_RELEASE_MANIFEST is set, prints that complete release metadata,
including CLI binaries, server binaries, and runtime images.

This is the answer to "what would this binary download, and from where", which
is otherwise only visible as a directory of files after the fact.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			resolver := a.serverResolver(nil)
			if resolver.source.releaseManifest != "" {
				manifest, err := releasemanifest.Read(resolver.source.releaseManifest)
				if err != nil {
					return err
				}
				return writeJSON(cmd.OutOrStdout(), manifest)
			}
			manifest, err := resolver.manifest(cmd.Context())
			if err != nil {
				return err
			}
			return writeJSON(cmd.OutOrStdout(), manifest)
		},
	}
	cmd.Flags().StringVar(&a.serverSource.manifest, "manifest", "",
		"Read this manifest file instead of the one this build carries (also "+ServerManifestEnv+")")
	return cmd
}

// serverStageText says what a download is doing, in the words the rest of
// first-run setup uses.
//
// The grammar is stageLine's, which narrates image staging on this same line
// minutes later: a sentence-case label, the count of things leading when there
// is more than one, the one being fetched after a colon, and bytesSuffix's
// "— 12.0 MiB of 89.6 MiB" tail — reused rather than restated, since a second
// way to write a byte ratio is a second way for it to drift. Two downloads in
// one wait that describe themselves differently read as two unrelated programs.
//
// A one-asset manifest names no asset. The server is what is being downloaded
// and the file is called discobox-server, so naming it says it twice.
func serverStageText(report serverstage.Progress) string {
	if report.Done {
		return "Server downloaded"
	}
	line := "Downloading server"
	if report.Assets > 1 {
		line += fmt.Sprintf(" (%d of %d)", report.Index, report.Assets)
		if report.Asset != "" {
			line += ": " + report.Asset
		}
	}
	return line + bytesSuffix(report.Current, report.Total, 0, 0)
}

// imagesStageText says what staging the server's images is doing, in stageLine's
// words — the same sentence a pool's own staging draws minutes later, when it
// loads these very images instead of downloading them.
//
// Unlike a pool's, the total is fixed from the first report: the manifests say
// how much is missing before a byte is fetched.
func imagesStageText(report imagecache.Progress) string {
	if report.Done {
		return "Images downloaded"
	}
	line := "Downloading images (one-time setup per image version)"
	if report.Images > 0 {
		line += fmt.Sprintf(" (%d of %d)", report.Index, report.Images)
	}
	if report.Image == "" {
		return line
	}
	line += ": " + shortImage(report.Image) + bytesSuffix(report.Current, report.Total, 0, 0)
	if retry := report.Retry; retry != nil {
		// Said for as long as the layer is being fetched again, so a count that
		// slows or steps back reads as the retry it is.
		line += fmt.Sprintf(", retrying layer %d of %d", retry.Layer, report.Layers)
		if retry.Kept > 0 {
			line += " after its transfer ended at " + humanBytes(retry.Kept)
		}
	}
	return line
}

func (a *App) newServerShutdownCommand() *cobra.Command {
	var wait bool
	cmd := &cobra.Command{
		Use:   "shutdown",
		Short: "Ask the Discobox API server to stop",
		RunE: func(cmd *cobra.Command, _ []string) error {
			baseURL, httpClient, err := a.httpClientWithAutoStart(false)
			if err != nil {
				return err
			}
			resp, err := requestServerShutdown(cmd.Context(), baseURL, httpClient)
			if err != nil && a.serverEndpoint().AutoLaunchable() {
				baseURL, httpClient = defaultHTTPShutdownClient()
				resp, err = requestServerShutdown(cmd.Context(), baseURL, httpClient)
			}
			if err != nil {
				return fmt.Errorf("shutdown server: %w", err)
			}
			defer resp.Body.Close()
			if resp.StatusCode < 200 || resp.StatusCode >= 300 {
				body, _ := io.ReadAll(resp.Body)
				return fmt.Errorf("shutdown server: %s: %s", resp.Status, strings.TrimSpace(string(body)))
			}
			if wait {
				if err := waitForServerShutdown(cmd.Context(), baseURL, httpClient, 10*time.Second); err != nil {
					return err
				}
			}
			if a.output == "json" {
				return writeJSON(cmd.OutOrStdout(), map[string]any{"shutdown": true, "wait": wait})
			}
			message := "shutdown requested"
			if wait {
				message = "shutdown complete"
			}
			_, err = fmt.Fprintln(cmd.OutOrStdout(), message)
			return err
		},
	}
	cmd.Flags().BoolVar(&wait, "wait", false, "Wait until the server stops accepting requests")
	return cmd
}

func requestServerShutdown(ctx context.Context, baseURL string, httpClient *http.Client) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, baseURL+"/shutdown", nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set(endpoint.ShutdownReasonHeader, fmt.Sprintf("discobox admin server shutdown, from CLI %s (process %d)", version.String(), os.Getpid()))
	return httpClient.Do(req)
}

func defaultHTTPShutdownClient() (string, *http.Client) {
	port := strings.TrimSpace(os.Getenv("PORT"))
	if port == "" {
		port = fmt.Sprint(controlplane.DefaultPort)
	}
	return "http://127.0.0.1:" + port, http.DefaultClient
}

func waitForServerShutdown(ctx context.Context, baseURL string, httpClient *http.Client, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for {
		probeCtx, cancel := context.WithTimeout(ctx, 500*time.Millisecond)
		req, err := http.NewRequestWithContext(probeCtx, http.MethodGet, baseURL+"/healthz", nil)
		if err != nil {
			cancel()
			return err
		}
		resp := doShutdownProbe(httpClient, req)
		cancel()
		if resp == nil {
			return nil
		}
		_ = resp.Body.Close()
		if time.Now().After(deadline) {
			return fmt.Errorf("shutdown server: still accepting requests after %s", timeout)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(100 * time.Millisecond):
		}
	}
}

func doShutdownProbe(httpClient *http.Client, req *http.Request) *http.Response {
	resp, err := httpClient.Do(req)
	if err != nil {
		return nil
	}
	return resp
}
