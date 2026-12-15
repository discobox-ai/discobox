// Package containertest verifies the shipped server image without a sandbox
// provider. Opt in with task test:server-container; ordinary Go tests skip it.
package containertest

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/discobox-ai/discobox/harness"
	"github.com/discobox-ai/discobox/harness/registry"
	"github.com/discobox-ai/discobox/pkg/endpoint"
	"github.com/discobox-ai/discobox/server/internal/database"
	"github.com/discobox-ai/discobox/server/internal/encryption"
	"github.com/discobox-ai/discobox/server/internal/harnessdefs"
	"github.com/discobox-ai/discobox/server/internal/irohd"
	"github.com/discobox-ai/discobox/server/internal/model"
	"github.com/discobox-ai/discobox/server/internal/store"
	"github.com/google/go-containerregistry/pkg/name"
	ociregistry "github.com/google/go-containerregistry/pkg/registry"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/empty"
	"github.com/google/go-containerregistry/pkg/v1/mutate"
	"github.com/google/go-containerregistry/pkg/v1/remote"
)

// postgresImage is the disposable database fixture: pinned by digest and
// pulled from a mirror, so neither a new 17.x release nor Docker Hub's
// anonymous rate limit changes or fails the test.
// scripts/test-postgres.sh reads this line for test:postgres: keep its form.
const postgresImage = "public.ecr.aws/docker/library/postgres:17.12@sha256:97fb53376be3e4fb1a8a61421daa69dcc3bf2fa39bda3259f5245f9a455af1a9"

// docker returns the command's stdout only: every value the test reads from
// it is a container ID, a port or an inspect field, and docker writes pull
// progress and warnings to stderr ahead of them. Stderr goes only into the
// failure message.
func docker(t *testing.T, args ...string) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	out, err := exec.CommandContext(ctx, "docker", args...).Output()
	if err != nil {
		var stderr []byte
		if exitErr, ok := errors.AsType[*exec.ExitError](err); ok {
			stderr = exitErr.Stderr
		}
		// Arguments can carry database credentials. Never print them.
		t.Fatalf("docker %s: %v\n%s", args[0], err, stderr)
	}
	return strings.TrimSpace(string(out))
}

// containerLogs returns a container's output, both streams: the server logs
// to stderr, which docker logs replays on its own stderr.
func containerLogs(t *testing.T, container string) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	out, err := exec.CommandContext(ctx, "docker", "logs", container).CombinedOutput()
	if err != nil {
		t.Fatalf("docker logs: %v\n%s", err, out)
	}
	return string(out)
}

func eventually(t *testing.T, check func() bool) {
	t.Helper()
	deadline := time.Now().Add(90 * time.Second)
	for time.Now().Before(deadline) {
		if check() {
			return
		}
		time.Sleep(time.Second)
	}
	t.Fatal("condition did not become true within 90 seconds")
}

func TestServerContainer(t *testing.T) {
	image := os.Getenv("DISCOBOX_TEST_SERVER_IMAGE")
	if image == "" {
		t.Skip("run go tool task test:server-container")
	}
	if version := os.Getenv("DISCOBOX_TEST_SERVER_VERSION"); version != "" {
		if got := docker(t, "run", "--rm", "--network", "none", image, "--version"); !strings.Contains(got, version) {
			t.Fatalf("image version: %s, want %s", got, version)
		}
		manifest := docker(t, "run", "--rm", "--network", "none", image, "manifest")
		for _, reference := range []string{"discobox-sandbox-base:", "discobox-pool-agent-bundle:", "discobox-platform:", "discobox-agent:", "discobox-harness-shell:"} {
			if !strings.Contains(manifest, reference+version) {
				t.Fatalf("image's runtime manifest did not pin %s to %s", reference, version)
			}
		}
	}
	get := socketGet(t, docker(t, "image", "inspect", "--format", "{{.Architecture}}", image))
	network := fmt.Sprintf("discobox-server-test-%d", time.Now().UnixNano())
	docker(t, "network", "create", network)
	t.Cleanup(func() { docker(t, "network", "rm", network) })
	hostDSN := os.Getenv("DISCOBOX_TEST_POSTGRES_DSN")
	containerDSN := hostDSN
	var pg string
	if hostDSN == "" {
		docker(t, "pull", "--quiet", postgresImage)
		pg = docker(t, "run", "--detach", "--network", network, "--network-alias", "db", "--publish", "127.0.0.1::5432", "--env", "POSTGRES_PASSWORD=container-test", "--env", "POSTGRES_DB=discobox", postgresImage)
		t.Cleanup(func() { docker(t, "rm", "--force", "--volumes", pg) })
		eventually(t, func() bool {
			return exec.CommandContext(t.Context(), "docker", "exec", pg, "pg_isready", "-U", "postgres", "-d", "discobox").Run() == nil
		})
		port := docker(t, "port", pg, "5432/tcp")
		hostDSN = "postgres://postgres:container-test@" + port + "/discobox?sslmode=disable"
		//nolint:gosec // Disposable PostgreSQL fixture, never a real credential.
		containerDSN = "postgres://postgres:container-test@db:5432/discobox?sslmode=disable"
	}
	db, err := database.New(database.Config{DSN: hostDSN})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	tables, err := db.Write.Migrator().GetTables()
	if err != nil {
		t.Fatal(err)
	}
	if len(tables) != 0 {
		t.Fatal("smoke test requires a dedicated empty PostgreSQL schema")
	}
	states := store.New(db.Write, db.Write)

	// A TLS registry fixture supplies every harness; no daemon socket, local
	// hypervisor, sandbox, or published bundle is needed to become ready.
	registryArgs := bundleRegistry(t)
	_, operator, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	operatorID, err := irohd.EndpointID(operator)
	if err != nil {
		t.Fatal(err)
	}
	// Optionally exercise an installed CLI with its existing local identity.
	// Every remote request uses --server, leaving its configured primary alone.
	cli := os.Getenv("DISCOBOX_TEST_CLIENT")
	allowIDs := operatorID.String() + "\n"
	if cli != "" {
		id, err := endpoint.ParseIrohID(clientCommand(t, cli, "admin", "peer", "id"))
		if err != nil {
			t.Fatalf("local CLI identity: %v", err)
		}
		allowIDs += id.String() + "\n"
	}
	allow := filepath.Join(t.TempDir(), "authorized_ids")
	if err := os.WriteFile(allow, []byte(allowIDs), 0644); err != nil {
		t.Fatal(err)
	}
	localKey, err := encryption.GenerateLocalKey()
	if err != nil {
		t.Fatal(err)
	}
	encryptionArgs := []string{"--env", "DISCOBOX_ENCRYPTION_PROVIDER=local", "--env", "DISCOBOX_ENCRYPTION_LOCAL_KEY=" + localKey}
	if kms := os.Getenv("DISCOBOX_TEST_GCPKMS_KEY"); kms != "" {
		encryptionArgs = []string{"--env", "DISCOBOX_ENCRYPTION_PROVIDER=gcpkms", "--env", "DISCOBOX_ENCRYPTION_GCPKMS_KEY=" + kms}
		if adc := os.Getenv("DISCOBOX_TEST_ADC_FILE"); adc != "" {
			encryptionArgs = append(encryptionArgs, "--mount", "type=bind,source="+adc+",target=/run/google/adc.json,readonly", "--env", "GOOGLE_APPLICATION_CREDENTIALS=/run/google/adc.json")
		}
	}
	start := func(extra ...string) string {
		args := []string{"run", "--detach", "--network", network, "--publish", "127.0.0.1::18081/udp", "--cap-drop=ALL", "--security-opt=no-new-privileges",
			"--tmpfs", "/var/lib/discobox:uid=10001,gid=10001,mode=0700", "--tmpfs", "/var/cache/discobox:uid=10001,gid=10001,mode=0700", "--tmpfs", "/run/discobox:uid=10001,gid=10001,mode=0700",
			"--mount", "type=bind,source=" + allow + ",target=/var/lib/discobox/authorized_ids,readonly", "--env", "DATABASE_DSN=" + containerDSN}
		args = append(args, registryArgs...)
		args = append(args, encryptionArgs...)
		args = append(args, extra...)
		container := docker(t, append(args, image)...)
		t.Cleanup(func() {
			if t.Failed() {
				t.Log(containerLogs(t, container))
			}
			docker(t, "rm", "--force", "--volumes", container)
		})
		return container
	}
	ready := func(container string) {
		eventually(t, func() bool {
			return docker(t, "inspect", "--format", "{{.State.Health.Status}}", container) == "healthy"
		})
		if got := docker(t, "inspect", "--format", "{{.Config.User}}", container); got != "10001:10001" {
			t.Fatalf("container user: %s", got)
		}
		// Authentication is required on local IPC too, except health.
		docker(t, "cp", get, container+":/tmp/socketget")
		if got := docker(t, "exec", container, "/tmp/socketget", "/run/discobox/server.sock", "/server/peer"); got != "401" {
			t.Fatalf("unauthenticated IPC returned %s", got)
		}
	}
	identity := func() (endpoint.IrohID, []byte) {
		row, err := states.GetServerState(t.Context(), irohd.EndpointKeyStateKey)
		if err != nil {
			t.Fatal(err)
		}
		var state struct {
			PeerID              string `json:"peerId"`
			EncryptedPrivateKey []byte `json:"encryptedPrivateKey"`
		}
		if err := json.Unmarshal(row.Value, &state); err != nil {
			t.Fatal(err)
		}
		if !encryption.Sealed(state.EncryptedPrivateKey) {
			t.Fatal("database identity is unsealed")
		}
		id, err := endpoint.ParseIrohID(state.PeerID)
		if err != nil {
			t.Fatal(err)
		}
		return id, row.Value
	}
	stop := func(container string) {
		docker(t, "stop", "--time", "45", container)
		if code := docker(t, "inspect", "--format", "{{.State.ExitCode}}", container); code != "0" {
			t.Fatalf("SIGTERM exit code: %s", code)
		}
	}
	if pg != "" {
		docker(t, "pause", pg)
		t.Cleanup(func() {
			if docker(t, "inspect", "--format", "{{.State.Paused}}", pg) == "true" {
				docker(t, "unpause", pg)
			}
		})
	}
	first := start()
	if pg != "" {
		// Database initialization is deliberately blocked. The local health
		// socket must answer, starting, but no provisional iroh identity may
		// be served. The image's health check says which.
		eventually(t, func() bool {
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			out, err := exec.CommandContext(ctx, "docker", "exec", first, "discobox-server", "health").CombinedOutput()
			return err != nil && strings.Contains(string(out), "the server is starting")
		})
		if strings.Contains(containerLogs(t, first), "this server's peer ID") {
			t.Fatal("server announced an identity before opening its database")
		}
		docker(t, "unpause", pg)
	}
	ready(first)
	peer, row := identity()
	checkPeer(t, first, peer, operator, true)
	if cli != "" {
		checkClient(t, cli, first, peer)
	}
	_, stranger, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	checkPeer(t, first, peer, stranger, false)
	var count int64
	if err := db.Write.Model(&model.SandboxProviderInstance{}).Count(&count).Error; err != nil || count != 0 {
		t.Fatalf("control-plane container seeded providers: %d, %v", count, err)
	}
	if err := db.Write.Model(&model.Pool{}).Count(&count).Error; err != nil || count != 0 {
		t.Fatalf("control-plane container seeded pools: %d, %v", count, err)
	}
	stop(first)
	second := start() // All local storage is new. PostgreSQL and KMS are unchanged.
	ready(second)
	again, secondRow := identity()
	if again != peer || string(secondRow) != string(row) {
		t.Fatal("replacing local storage changed the database identity")
	}
	checkPeer(t, second, peer, operator, true)
	if cli != "" {
		checkClient(t, cli, second, peer)
	}
	stop(second)
	wrongKey, err := encryption.GenerateLocalKey()
	if err != nil {
		t.Fatal(err)
	}
	unreadable := start("--env", "DISCOBOX_ENCRYPTION_PROVIDER=local", "--env", "DISCOBOX_ENCRYPTION_LOCAL_KEY="+wrongKey)
	eventually(t, func() bool { return docker(t, "inspect", "--format", "{{.State.Running}}", unreadable) == "false" })
	if docker(t, "inspect", "--format", "{{.State.ExitCode}}", unreadable) == "0" {
		t.Fatal("server accepted an unavailable encryption key")
	}
	if logs := containerLogs(t, unreadable); !strings.Contains(logs, "encryption") || strings.Contains(logs, "this server's peer ID") {
		t.Fatalf("expected encryption failure before iroh, got: %s", logs)
	}
	if _, unchanged := identity(); string(unchanged) != string(row) {
		t.Fatal("failed encryption changed the stored identity")
	}
	// A configured address that cannot bind must fail instead of falling back
	// to the remembered or an ephemeral socket and leaving Docker's port idle.
	bad := start("--env", "DISCOBOX_IROH_BIND_ADDRS=192.0.2.1:18081")
	eventually(t, func() bool { return docker(t, "inspect", "--format", "{{.State.Running}}", bad) == "false" })
	if code := docker(t, "inspect", "--format", "{{.State.ExitCode}}", bad); code == "0" {
		t.Fatal("unavailable configured UDP address did not fail")
	}
	if logs := containerLogs(t, bad); !strings.Contains(logs, "bind") {
		t.Fatalf("expected bind failure, got: %s", logs)
	}
}

// socketGet builds testdata/socketget for the image's architecture: the
// image has no HTTP client, and the test asks the server's Unix socket
// through one.
func socketGet(t *testing.T, arch string) string {
	t.Helper()
	out := filepath.Join(t.TempDir(), "socketget")
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	build := exec.CommandContext(ctx, "go", "build", "-o", out, "./testdata/socketget")
	build.Env = append(os.Environ(), "CGO_ENABLED=0", "GOOS=linux", "GOARCH="+arch)
	if output, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build socketget: %v\n%s", err, output)
	}
	return out
}

func clientCommand(t *testing.T, cli string, args ...string) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	out, err := exec.CommandContext(ctx, cli, args...).CombinedOutput()
	if err != nil {
		t.Fatalf("local CLI %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func checkClient(t *testing.T, cli, container string, peer endpoint.IrohID) {
	t.Helper()
	address := "discobox://" + peer.String() + "?addr=" + docker(t, "port", container, "18081/udp")
	status := clientCommand(t, cli, "--server", address, "--color", "never", "admin", "server", "status", "--timeout", "45s")
	t.Logf("installed CLI connection to %s:\n%s", address, status)
	if !strings.Contains(status, peer.String()) {
		t.Fatal("local CLI status did not identify the container's peer")
	}
	peers := clientCommand(t, cli, "--server", address, "--output", "json", "admin", "peer", "ls")
	if !json.Valid([]byte(peers)) {
		t.Fatalf("local CLI peer list did not return JSON: %s", peers)
	}
	t.Logf("installed CLI authenticated peer list: %s", peers)
}

func checkPeer(t *testing.T, container string, peer endpoint.IrohID, key ed25519.PrivateKey, allowed bool) {
	t.Helper()
	client, err := endpoint.NewIrohEndpoint(endpoint.IrohConfig{SecretKey: key, DisableRelay: true, DisableDiscovery: true, BindAddrs: []netip.AddrPort{netip.MustParseAddrPort("127.0.0.1:0")}})
	if err != nil {
		t.Fatal(err)
	}
	// Listen supplies the endpoint's cleanup; nil admission refuses inbound peers.
	_, _, closeEndpoint, err := client.Listen()
	if err != nil {
		t.Fatal(err)
	}
	defer closeEndpoint()
	transport, err := client.RoundTripper(peer, nil, docker(t, "port", container, "18081/udp"))
	if err != nil {
		t.Fatal(err)
	}
	httpClient := &http.Client{Transport: transport, Timeout: 15 * time.Second}
	defer httpClient.CloseIdleConnections()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, endpoint.LogicalHTTPBaseURL+"/server/peer", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := httpClient.Do(req)
	if err != nil {
		if allowed {
			t.Fatalf("direct UDP request: %v", err)
		}
		if !strings.Contains(err.Error(), "not authorized on this server") {
			t.Fatalf("expected enrollment rejection, got: %v", err)
		}
		return
	}
	defer resp.Body.Close()
	if !allowed {
		t.Fatalf("unenrolled peer reached HTTP: %s", resp.Status)
	}
	body, err := io.ReadAll(resp.Body)
	if err != nil || resp.StatusCode != http.StatusOK || !strings.Contains(string(body), peer.String()) {
		t.Fatalf("authenticated direct UDP request: %s %s, %v", resp.Status, body, err)
	}
}

func bundleRegistry(t *testing.T) []string {
	t.Helper()
	server := httptest.NewUnstartedServer(ociregistry.New(ociregistry.Logger(log.New(io.Discard, "", 0))))
	_ = server.Listener.Close()
	// The test registry must be reachable from the isolated Docker bridge.
	listener, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "0.0.0.0:0")
	if err != nil {
		t.Fatal(err)
	}
	server.Listener = listener
	server.StartTLS()
	t.Cleanup(server.Close)
	host := server.Certificate().DNSNames[0]
	_, port, err := net.SplitHostPort(listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	cert := filepath.Join(t.TempDir(), "registry-ca.pem")
	if err := os.WriteFile(cert, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw}), 0644); err != nil {
		t.Fatal(err)
	}
	args := []string{"--add-host", host + ":host-gateway", "--mount", "type=bind,source=" + cert + ",target=/run/registry-ca.pem,readonly", "--env", "SSL_CERT_FILE=/run/registry-ca.pem", "--env", "NO_PROXY=" + host}
	push := func(slug string, labels map[string]string) string {
		image, err := mutate.ConfigFile(empty.Image, &v1.ConfigFile{OS: "linux", Architecture: runtime.GOARCH, Config: v1.Config{Labels: labels}})
		if err != nil {
			t.Fatal(err)
		}
		tag, err := name.NewTag("127.0.0.1:" + port + "/" + slug + ":test")
		if err != nil {
			t.Fatal(err)
		}
		if err := remote.Write(tag, image, remote.WithTransport(server.Client().Transport)); err != nil {
			t.Fatal(err)
		}
		return host + ":" + port + "/" + slug + ":test"
	}
	args = append(args, "--env", "DISCOBOX_AGENT_BUNDLE="+push("agent", nil))
	args = append(args, "--env", "DISCOBOX_PLATFORM_BUNDLE="+push("platform", map[string]string{harness.ImageLayerLabelPrefix + harness.PlatformLayer: `{"apiVersion":"discobox.ai/image/v1","platformAPIVersion":"discobox.ai/platform/v1"}`}))
	for _, definition := range registry.Definitions() {
		label, err := json.Marshal(map[string]any{"apiVersion": "discobox.ai/image/v1", "platformAPIVersion": harness.PlatformAPIVersion, "harness": map[string]any{"id": definition.ID, "name": definition.Name, "runCommand": []string{"sh"}}})
		if err != nil {
			t.Fatal(err)
		}
		args = append(args, "--env", harnessdefs.BundleEnvVar(definition.ID)+"="+push(definition.ID, map[string]string{harness.ImageLabel: string(label)}))
	}
	return args
}
