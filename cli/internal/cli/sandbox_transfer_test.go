package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/spf13/cobra"

	apimodel "github.com/discobox-ai/discobox/api/model"
	idpkg "github.com/discobox-ai/x/id"
)

// transferSandboxJSON is one discobox as the API reports it, with the observed power
// state the caller wants to control.
func transferSandboxJSON(id, name, runtimeState string) string {
	runtime := `"state":"ready","desiredState":"present","generation":1,"observedGeneration":1`
	if runtimeState != "" {
		runtime += `,"runtimeState":"` + runtimeState + `"`
	}
	return `{"id":"` + id + `","projectId":"project-1","createdByUserId":"user-1","displayName":"` + name + `",` +
		`"config":{"name":"` + name + `","image":""},"runtime":{` + runtime + `},` +
		`"createdAt":"2026-01-01T00:00:00Z","updatedAt":"2026-01-01T00:00:00Z"}`
}

// withDisplayState is body, one discobox as transferSandboxJSON reports it,
// in the display state given.
func withDisplayState(body, state string) string {
	return strings.Replace(body, `"state":"ready"`, `"state":"ready","displayState":"`+state+`"`, 1)
}

// A running discobox is refused rather than copied while it writes: a tar of a
// live tree can catch a git index part way through, and the reader finds out
// only after the transfer (ADR 0123 §2).
func TestExportRefusesARunningDiscobox(t *testing.T) {
	var exported bool
	server := httptest.NewServer(ignoringPortProbe(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/export") {
			exported = true
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(transferSandboxJSON("sbx_1", "my-box", "running")))
	}))
	defer server.Close()

	app := &App{serverURL: server.URL, autoStart: autoStartServerFalse, projectID: "project-1"}
	client, err := app.apiClient()
	if err != nil {
		t.Fatal(err)
	}
	_, err = app.prepareSandboxForExport(context.Background(), client, "project-1", "sbx_1", false, io.Discard)
	if err == nil {
		t.Fatal("a running discobox was exported")
	}
	if !strings.Contains(err.Error(), "--stop") {
		t.Errorf("err = %q; it should say how to get past the refusal", err)
	}
	if exported {
		t.Error("the export was started before the refusal")
	}
}

// --stop stops it and leaves it stopped: an export is usually the first half of
// a move, and starting the source back up to archive it a moment later is work
// nobody wanted.
func TestExportWithStopStopsAndWaits(t *testing.T) {
	var stopped bool
	var started bool
	server := httptest.NewServer(ignoringPortProbe(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasSuffix(r.URL.Path, "/stop"):
			stopped = true
			w.WriteHeader(http.StatusAccepted)
		case strings.HasSuffix(r.URL.Path, "/start"):
			started = true
			w.WriteHeader(http.StatusAccepted)
		}
		state := "running"
		if stopped {
			state = "stopped"
		}
		_, _ = w.Write([]byte(transferSandboxJSON("sbx_1", "my-box", state)))
	}))
	defer server.Close()

	app := &App{serverURL: server.URL, autoStart: autoStartServerFalse, projectID: "project-1"}
	client, err := app.apiClient()
	if err != nil {
		t.Fatal(err)
	}
	sandbox, err := app.prepareSandboxForExport(context.Background(), client, "project-1", "sbx_1", true, io.Discard)
	if err != nil {
		t.Fatalf("prepare: %v", err)
	}
	if !stopped {
		t.Error("the discobox was not stopped")
	}
	if started {
		t.Error("the discobox was started again; --stop leaves it stopped")
	}
	if sandboxIsRunning(sandbox) {
		t.Error("the wait returned while the discobox was still running")
	}
}

func TestExportWritesTheArchiveToAFile(t *testing.T) {
	archive := []byte("pretend this is a tar")
	server := httptest.NewServer(ignoringPortProbe(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/export") {
			w.Header().Set("Content-Type", exportMediaType)
			_, _ = w.Write(archive)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(transferSandboxJSON("sbx_1", "my-box", "stopped")))
	}))
	defer server.Close()

	destination := filepath.Join(t.TempDir(), "my-box.dbox")
	app := &App{serverURL: server.URL, autoStart: autoStartServerFalse, projectID: "project-1"}
	var stderr bytes.Buffer
	if err := app.exportSandboxTo(context.Background(), "project-1", "sbx_1", destination, io.Discard, &stderr); err != nil {
		t.Fatalf("export: %v", err)
	}
	got, err := os.ReadFile(destination)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, archive) {
		t.Fatalf("file = %q, want the archive verbatim", got)
	}
	// Named before the copy starts, so whoever redirected stdout sees where
	// the bytes are going instead of an empty file and a silent wait.
	if !strings.Contains(stderr.String(), "Exporting to "+destination) {
		t.Fatalf("stderr = %q, want it to name the destination", stderr.String())
	}

	// A second run of the obvious command must not silently overwrite the first
	// one's archive.
	err = app.exportSandboxTo(context.Background(), "project-1", "sbx_1", destination, io.Discard, &stderr)
	if err == nil || !strings.Contains(err.Error(), "already exists") {
		t.Fatalf("err = %v, want a refusal to overwrite", err)
	}
}

// A server that aborts the export part way leaves nothing under the name the
// user asked for, and no leftover to block the retry.
func TestExportThatFailsPartWayLeavesNoFile(t *testing.T) {
	server := httptest.NewServer(ignoringPortProbe(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/export") {
			w.Header().Set("Content-Type", exportMediaType)
			_, _ = w.Write(make([]byte, 4096))
			w.(http.Flusher).Flush()
			panic(http.ErrAbortHandler)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(transferSandboxJSON("sbx_1", "my-box", "stopped")))
	}))
	defer server.Close()

	dir := t.TempDir()
	destination := filepath.Join(dir, "my-box.dbox")
	app := &App{serverURL: server.URL, autoStart: autoStartServerFalse, projectID: "project-1"}
	var stderr bytes.Buffer
	if err := app.exportSandboxTo(context.Background(), "project-1", "sbx_1", destination, io.Discard, &stderr); err == nil {
		t.Fatal("an export the server aborted was reported as written")
	}
	if strings.Contains(stderr.String(), "Exported") {
		t.Errorf("stderr = %q; a failed export must not say it succeeded", stderr.String())
	}
	left, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(left) != 0 {
		t.Fatalf("files left behind: %v", left)
	}
}

func TestExportDefaultFileNameUsesTheDiscoboxName(t *testing.T) {
	sandbox := decodeSandbox(t, transferSandboxJSON("sbx_1", "my-box", ""))
	if got := exportDefaultFileName(sandbox); got != "my-box.dbox" {
		t.Errorf("got %q, want my-box.dbox", got)
	}
	// A name is not a path: whatever it holds, the export lands beside the
	// working directory rather than somewhere a separator pointed it.
	slashed := decodeSandbox(t, transferSandboxJSON("sbx_2", "team/box", ""))
	if got := exportDefaultFileName(slashed); strings.ContainsAny(got, `/\`) {
		t.Errorf("got %q, which is not one path element", got)
	}
}

func TestImportPostsTheArchiveAndReportsWarnings(t *testing.T) {
	var gotBody []byte
	var gotQuery, gotContentType string
	server := httptest.NewServer(ignoringPortProbe(func(w http.ResponseWriter, r *http.Request) {
		gotQuery = r.URL.RawQuery
		gotContentType = r.Header.Get("Content-Type")
		gotBody, _ = io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"sandbox":` + transferSandboxJSON("sbx_new", "my-box", "") +
			`,"bound":["GH_TOKEN: github","EVIL: \u001b]0;pwned\u0007x"],"warnings":["OPENAI_API_KEY was bound to a secret named \"openai\", which this project does not have","\u001b]0;pwned\u0007 was handed a value"]}`))
	}))
	defer server.Close()

	app := &App{serverURL: server.URL, autoStart: autoStartServerFalse, projectID: "project-1"}
	result, err := app.importSandbox(context.Background(), "project-1",
		strings.NewReader("pretend this is a tar"),
		sandboxImportOptions{name: "my-box-2", poolID: "pool_9", harness: "codex"})
	if err != nil {
		t.Fatalf("import: %v", err)
	}
	if string(gotBody) != "pretend this is a tar" {
		t.Errorf("body = %q", gotBody)
	}
	if gotContentType != exportMediaType {
		t.Errorf("content type = %q, want %q", gotContentType, exportMediaType)
	}
	for _, want := range []string{"name=my-box-2", "pool=pool_9", "harness=codex"} {
		if !strings.Contains(gotQuery, want) {
			t.Errorf("query = %q, want it to carry %q", gotQuery, want)
		}
	}
	if result.Sandbox == nil || result.Sandbox.ID != "sbx_new" {
		t.Fatalf("sandbox = %+v", result.Sandbox)
	}
	var stderr bytes.Buffer
	reportImportWarnings(&stderr, result)
	if !strings.Contains(stderr.String(), "openai") {
		t.Errorf("stderr = %q, want the unmatched secret named", stderr.String())
	}
	// What the archive bound, and what it warned of, is said aloud, and
	// escaped: the archive named it.
	if !strings.Contains(stderr.String(), "bound GH_TOKEN: github") {
		t.Errorf("stderr = %q, want each bound secret named", stderr.String())
	}
	if strings.Contains(stderr.String(), "\x1b") {
		t.Errorf("stderr = %q, want the archive's escape sequence escaped", stderr.String())
	}
}

func TestImportSurfacesTheServersRefusal(t *testing.T) {
	server := httptest.NewServer(ignoringPortProbe(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusConflict)
		_, _ = w.Write([]byte(`{"error":"this project has no harness claude (Claude Code); configure it here first"}`))
	}))
	defer server.Close()

	app := &App{serverURL: server.URL, autoStart: autoStartServerFalse, projectID: "project-1"}
	_, err := app.importSandbox(context.Background(), "project-1", strings.NewReader("x"), sandboxImportOptions{})
	if err == nil {
		t.Fatal("import succeeded against a 409")
	}
	if !strings.Contains(err.Error(), "Claude Code") {
		t.Fatalf("err = %q, want the server's reason", err)
	}
}

// A transfer streams one server's export into the other's import, stops the
// source first, and archives it once the destination confirms.
func TestTransferStreamsBetweenServersAndArchivesTheSource(t *testing.T) {
	archive := []byte("pretend this is a whole workspace")
	var sourceStopped, sourceDeleted bool
	source := httptest.NewServer(ignoringPortProbe(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/export") {
			w.Header().Set("Content-Type", exportMediaType)
			_, _ = w.Write(archive)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasSuffix(r.URL.Path, "/stop"):
			sourceStopped = true
			w.WriteHeader(http.StatusAccepted)
		case r.Method == http.MethodDelete:
			sourceDeleted = true
			writeSandboxArchive(w)
			return
		case strings.HasSuffix(r.URL.Path, "/sandboxes"):
			_, _ = w.Write([]byte(`{"sandboxes":[` + transferSandboxJSON("sbx_1", "my-box", "running") + `]}`))
			return
		}
		state := "running"
		if sourceStopped {
			state = "stopped"
		}
		_, _ = w.Write([]byte(transferSandboxJSON("sbx_1", "my-box", state)))
	}))
	defer source.Close()

	var received []byte
	destination := httptest.NewServer(ignoringPortProbe(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/sandboxes/import") {
			received, _ = io.ReadAll(r.Body)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"sandbox":` + transferSandboxJSON("sbx_moved", "my-box", "") + `}`))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if strings.HasSuffix(r.URL.Path, "/sandboxes/sbx_moved") {
			if sourceDeleted {
				t.Error("the source was archived before the moved discobox was seen running")
			}
			_, _ = w.Write([]byte(withDisplayState(transferSandboxJSON("sbx_moved", "my-box", "running"), "running")))
			return
		}
		_, _ = w.Write([]byte(`{"projects":[]}`))
	}))
	defer destination.Close()

	app := &App{serverURL: source.URL, autoStart: autoStartServerFalse, projectID: "project-1", output: "table"}
	target := &server{name: "lab", address: destination.URL, app: app.forServer(destination.URL)}
	cmd := newTestCommand(t)
	if err := app.transferSandbox(cmd, "sbx_1", target, sandboxImportOptions{}, false); err != nil {
		t.Fatalf("transfer: %v", err)
	}
	if !sourceStopped {
		t.Error("the source was not stopped before it was read")
	}
	if !bytes.Equal(received, archive) {
		t.Errorf("the destination received %q, want the export verbatim", received)
	}
	if !sourceDeleted {
		t.Error("the source was not archived; a move moves")
	}
}

// A name the import refuses is refused before the source is stopped: a move
// that cannot land leaves a running discobox running.
func TestTransferRefusesAnUnprintableNameBeforeTheStop(t *testing.T) {
	for what, names := range map[string]struct{ stored, given string }{
		"stored": {stored: "Bad\\u001b[31mName"},
		"given":  {stored: "my-box", given: "Bad\x1b[31mName"},
	} {
		t.Run(what, func(t *testing.T) {
			source := httptest.NewServer(ignoringPortProbe(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodGet {
					t.Errorf("%s %s reached the source, want it left as it was", r.Method, r.URL.Path)
				}
				w.Header().Set("Content-Type", "application/json")
				sandbox := transferSandboxJSON("sbx_1", names.stored, "running")
				if strings.HasSuffix(r.URL.Path, "/sandboxes") {
					sandbox = `{"sandboxes":[` + sandbox + `]}`
				}
				_, _ = w.Write([]byte(sandbox))
			}))
			defer source.Close()
			destination := httptest.NewServer(ignoringPortProbe(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"projects":[]}`))
			}))
			defer destination.Close()

			app := &App{serverURL: source.URL, autoStart: autoStartServerFalse, projectID: "project-1", output: "table"}
			target := &server{name: "lab", address: destination.URL, app: app.forServer(destination.URL)}
			err := app.transferSandbox(newTestCommand(t), "sbx_1", target, sandboxImportOptions{name: names.given}, false)
			if err == nil || !strings.Contains(err.Error(), "--name") || strings.ContainsRune(err.Error(), '\x1b') {
				t.Fatalf("transfer = %v, want a printable refusal naming --name", err)
			}
		})
	}
}

// --keep makes the same command a copy.
func TestTransferKeepLeavesTheSourceInPlace(t *testing.T) {
	var sourceDeleted bool
	source := httptest.NewServer(ignoringPortProbe(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/export") {
			w.Header().Set("Content-Type", exportMediaType)
			_, _ = w.Write([]byte("archive"))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodDelete {
			sourceDeleted = true
			writeSandboxArchive(w)
			return
		} else if strings.HasSuffix(r.URL.Path, "/sandboxes") {
			_, _ = w.Write([]byte(`{"sandboxes":[` + transferSandboxJSON("sbx_1", "my-box", "stopped") + `]}`))
			return
		}
		_, _ = w.Write([]byte(transferSandboxJSON("sbx_1", "my-box", "stopped")))
	}))
	defer source.Close()
	destination := httptest.NewServer(ignoringPortProbe(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if strings.HasSuffix(r.URL.Path, "/sandboxes/import") {
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"sandbox":` + transferSandboxJSON("sbx_copy", "my-box", "") + `}`))
			return
		}
		_, _ = w.Write([]byte(`{"projects":[]}`))
	}))
	defer destination.Close()

	app := &App{serverURL: source.URL, autoStart: autoStartServerFalse, projectID: "project-1", output: "table"}
	target := &server{name: "lab", address: destination.URL, app: app.forServer(destination.URL)}
	if err := app.transferSandbox(newTestCommand(t), "sbx_1", target, sandboxImportOptions{}, true); err != nil {
		t.Fatalf("transfer --keep: %v", err)
	}
	if sourceDeleted {
		t.Error("--keep archived the source anyway")
	}
}

// A moved discobox that fails to start leaves its source in place: the
// destination may refuse what it was given only once it places it (a machine
// pool's guest, its disk), and archiving the source then would leave the
// user a failed copy and no working box.
func TestTransferWhoseNewDiscoboxFailsToStartKeepsTheSource(t *testing.T) {
	var sourceStopped, sourceDeleted bool
	source := httptest.NewServer(ignoringPortProbe(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/export") {
			w.Header().Set("Content-Type", exportMediaType)
			_, _ = w.Write([]byte("archive"))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasSuffix(r.URL.Path, "/stop"):
			sourceStopped = true
			w.WriteHeader(http.StatusAccepted)
		case r.Method == http.MethodDelete:
			sourceDeleted = true
			writeSandboxArchive(w)
			return
		case strings.HasSuffix(r.URL.Path, "/sandboxes"):
			_, _ = w.Write([]byte(`{"sandboxes":[` + transferSandboxJSON("sbx_1", "my-box", "running") + `]}`))
			return
		}
		state := "running"
		if sourceStopped {
			state = "stopped"
		}
		_, _ = w.Write([]byte(transferSandboxJSON("sbx_1", "my-box", state)))
	}))
	defer source.Close()
	destination := httptest.NewServer(ignoringPortProbe(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasSuffix(r.URL.Path, "/sandboxes/import"):
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"sandbox":` + transferSandboxJSON("sbx_moved", "my-box", "") + `}`))
		case strings.HasSuffix(r.URL.Path, "/sandboxes/sbx_moved"):
			failed := withDisplayState(transferSandboxJSON("sbx_moved", "my-box", ""), "error")
			failed = strings.Replace(failed, `"displayState":"error"`, `"displayState":"error","errorMessage":"the tree states more than 64 owners other than root"`, 1)
			_, _ = w.Write([]byte(failed))
		default:
			_, _ = w.Write([]byte(`{"projects":[]}`))
		}
	}))
	defer destination.Close()

	app := &App{serverURL: source.URL, autoStart: autoStartServerFalse, projectID: "project-1", output: "table"}
	target := &server{name: "lab", address: destination.URL, app: app.forServer(destination.URL)}
	err := app.transferSandbox(newTestCommand(t), "sbx_1", target, sandboxImportOptions{}, false)
	if err == nil || !strings.Contains(err.Error(), "more than 64 owners") || !strings.Contains(err.Error(), "was not archived") {
		t.Fatalf("transfer = %v, want it failed with the new discobox's reason, and the source kept", err)
	}
	// Which box is where, and the way on from each.
	for _, want := range []string{"imported as sbx_moved on lab", `"discobox rm sbx_1"`, "remove sbx_moved from lab"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("transfer = %v, want it to say %q", err, want)
		}
	}
	if sourceDeleted {
		t.Error("the source was archived though the moved discobox did not start")
	}
}

// A transfer to the server the discobox is on moves it to another of that
// server's pools, as a new discobox in its own project (ADR 26-12-08-382 §6):
// only with --pool naming a pool other than its own, and --name naming one
// its project does not hold, archived discoboxes included, since the archived
// source keeps its own. Each refusal comes before the discobox is stopped.
func TestTransferWithinOneServerMovesToAnotherPoolUnderANewName(t *testing.T) {
	ownPool, otherPool := idpkg.NewString(idpkg.PrefixPool), idpkg.NewString(idpkg.PrefixPool)
	withPool := func(body, pool string) string {
		return strings.Replace(body, `"projectId":"project-1"`, `"projectId":"project-1","poolId":"`+pool+`"`, 1)
	}
	for _, tc := range []struct {
		name    string
		opts    sandboxImportOptions
		refused string
	}{
		{name: "no pool", opts: sandboxImportOptions{name: "my-box-vm"}, refused: "pass --pool"},
		{name: "its own pool", opts: sandboxImportOptions{poolID: ownPool, name: "my-box-vm"}, refused: "already on that pool"},
		{name: "no name", opts: sandboxImportOptions{poolID: otherPool}, refused: "pass --name"},
		{name: "a name an archived box holds", opts: sandboxImportOptions{poolID: otherPool, name: "old-box"}, refused: `"old-box" already exists`},
		// A pool that is not there is refused before the discobox is stopped,
		// not by the import once it has been.
		{name: "a pool that is not there", opts: sandboxImportOptions{poolID: idpkg.NewString(idpkg.PrefixPool), name: "my-box-vm"}, refused: "pool not found"},
		{name: "another pool, a new name", opts: sandboxImportOptions{poolID: otherPool, name: "my-box-vm"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var stopped, archived bool
			var imported string
			api := httptest.NewServer(ignoringPortProbe(func(w http.ResponseWriter, r *http.Request) {
				switch {
				case strings.HasSuffix(r.URL.Path, "/export"):
					w.Header().Set("Content-Type", exportMediaType)
					_, _ = w.Write([]byte("archive"))
					return
				case strings.HasSuffix(r.URL.Path, "/sandboxes/import"):
					imported = r.URL.Path + "?" + r.URL.RawQuery
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(http.StatusCreated)
					_, _ = w.Write([]byte(`{"sandbox":` + withPool(transferSandboxJSON("sbx_moved", "my-box-vm", ""), otherPool) + `}`))
					return
				}
				if pool, ok := strings.CutPrefix(strings.TrimPrefix(r.URL.Path, "/api"), "/projects/project-1/pools/"); ok {
					if pool != ownPool && pool != otherPool {
						w.Header().Set("Content-Type", "application/problem+json")
						w.WriteHeader(http.StatusNotFound)
						_, _ = w.Write([]byte(`{"status":404,"title":"Not Found","detail":"pool not found"}`))
						return
					}
					w.Header().Set("Content-Type", "application/json")
					_, _ = w.Write([]byte(`{"id":"` + pool + `","projectId":"project-1","name":"a pool","providerInstanceId":"provider-1",` +
						`"cpuVcpus":0,"memoryBytes":0,"storageBytes":0,"health":"ready","ready":true,"schedulable":true,"degraded":false,` +
						`"availableCpuVcpus":0,"availableMemoryBytes":0,"availableStorageBytes":0,"desiredState":"present","state":"active",` +
						`"generation":1,"observedGeneration":1,"createdAt":"2026-08-27T12:00:00Z","updatedAt":"2026-08-27T12:00:00Z"}`))
					return
				}
				w.Header().Set("Content-Type", "application/json")
				switch {
				case strings.HasSuffix(r.URL.Path, "/stop"):
					stopped = true
					w.WriteHeader(http.StatusAccepted)
					_, _ = w.Write([]byte(withPool(transferSandboxJSON("sbx_1", "my-box", "stopped"), ownPool)))
				case r.Method == http.MethodDelete:
					archived = true
					writeSandboxArchive(w)
				case strings.HasSuffix(r.URL.Path, "/sandboxes/sbx_moved"):
					_, _ = w.Write([]byte(withDisplayState(withPool(transferSandboxJSON("sbx_moved", "my-box-vm", "running"), otherPool), "running")))
				case strings.HasSuffix(r.URL.Path, "/sandboxes"):
					_, _ = w.Write([]byte(`{"sandboxes":[` + withPool(transferSandboxJSON("sbx_1", "my-box", "running"), ownPool) + `,` +
						withPool(transferSandboxJSON("sbx_old", "old-box", ""), ownPool) + `]}`))
				default:
					state := "running"
					if stopped {
						state = "stopped"
					}
					_, _ = w.Write([]byte(withPool(transferSandboxJSON("sbx_1", "my-box", state), ownPool)))
				}
			}))
			defer api.Close()

			app := &App{serverURL: api.URL, autoStart: autoStartServerFalse, projectID: "project-1", output: "table"}
			target := &server{name: "local", address: api.URL, app: app.forServer(api.URL)}
			err := app.transferSandbox(newTestCommand(t), "sbx_1", target, tc.opts, false)
			if tc.refused != "" {
				if err == nil || !strings.Contains(err.Error(), tc.refused) {
					t.Fatalf("transfer = %v, want it refused saying %q", err, tc.refused)
				}
				if stopped || imported != "" || archived {
					t.Fatalf("refused, yet stopped %v, imported %q, archived %v", stopped, imported, archived)
				}
				return
			}
			if err != nil {
				t.Fatalf("transfer: %v", err)
			}
			if want := "/api/projects/project-1/sandboxes/import?name=my-box-vm&pool=" + otherPool; imported != want {
				t.Errorf("imported %q, want %q: into its own project, on the pool and under the name asked", imported, want)
			}
			if !stopped || !archived {
				t.Errorf("stopped %v, archived %v; want the source stopped and archived, as any move", stopped, archived)
			}
		})
	}
}

func TestTransferTargetRefusesAnUnknownServer(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	app := &App{serverURL: "http://127.0.0.1:1", autoStart: autoStartServerFalse}
	if _, err := app.transferTarget("nowhere"); err == nil {
		t.Fatal("an unregistered name was accepted")
	}
	// An address always has a scheme and a registered name never can, so which
	// one was written is never a guess.
	target, err := app.transferTarget("https://lab.example.com")
	if err != nil {
		t.Fatalf("an address was refused: %v", err)
	}
	if target.address != "https://lab.example.com" {
		t.Errorf("address = %q", target.address)
	}
}

// newTestCommand is a cobra command with its streams discarded, for the code
// paths that write a discobox to the command's output.
func newTestCommand(t *testing.T) *cobra.Command {
	t.Helper()
	cmd := &cobra.Command{}
	cmd.SetOut(io.Discard)
	cmd.SetErr(io.Discard)
	cmd.SetContext(t.Context())
	return cmd
}

func decodeSandbox(t *testing.T, body string) *apimodel.Sandbox {
	t.Helper()
	var sandbox apimodel.Sandbox
	if err := json.Unmarshal([]byte(body), &sandbox); err != nil {
		t.Fatal(err)
	}
	return &sandbox
}

// A transfer puts two servers on screen at once, and the two lines that say
// what became of somebody's data name them. addressLabel drops the port —
// it also feeds registered-name derivation, where a colon is invalid — so two
// servers on one host rendered identically, which is exactly the pair a
// transfer is most likely to be pointed at by mistake.
func TestEndpointLabelTellsTwoServersOnOneHostApart(t *testing.T) {
	source := endpointLabel("http://127.0.0.1:34101")
	target := endpointLabel("http://127.0.0.1:34102")
	if source == target {
		t.Fatalf("both servers render as %q; a transfer's progress lines cannot tell them apart", source)
	}
	if source != "127.0.0.1:34101" {
		t.Errorf("got %q, want the port kept", source)
	}
	// A name is still a name: nothing else about labeling changes.
	if got := endpointLabel("unix:///tmp/discobox/server.sock"); got != "local" {
		t.Errorf("unix socket label = %q, want local", got)
	}
	if got := endpointLabel("https://lab.example.com"); got != "lab.example.com" {
		t.Errorf("label with no port = %q, want the bare host", got)
	}
	// And addressLabel is left alone, because a registered name may hold no
	// colon (validServerName).
	if got := addressLabel("http://127.0.0.1:34101"); got != "127.0.0.1" {
		t.Errorf("addressLabel = %q; it still has to yield something nameable", got)
	}
}
