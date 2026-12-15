package cli

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	apimodel "github.com/discobox-ai/discobox/api/model"
	"github.com/discobox-ai/discobox/internal/hostid"
)

const (
	rmDocsID     = "sbx_9qk5n25t2hh2rv00"
	rmAPIID      = "sbx_2f7pn25t2hh2rv00"
	rmArchivedID = "sbx_4w8xn25t2hh2rv00"
)

// rmTestServer serves the project's listing -- a titled discobox, an
// untitled one, and an archived one -- and records what was archived.
func rmTestServer(t *testing.T, archived *[]string) *httptest.Server {
	t.Helper()
	return rmTestServerListing(t, archived,
		namedSandboxJSON(rmDocsID, "docs", "Fixing the flaky test", "present")+`,`+
			namedSandboxJSON(rmAPIID, "api", "api", "present")+`,`+
			namedSandboxJSON(rmArchivedID, "stale", "stale", "archived"))
}

// rmTestServerListing is rmTestServer over a listing the test chose.
func rmTestServerListing(t *testing.T, archived *[]string, sandboxes string) *httptest.Server {
	t.Helper()
	t.Setenv(hostid.EnvVar, "host_0123456789abcdef")
	t.Chdir(t.TempDir())
	server := httptest.NewServer(ignoringPortProbe(func(w http.ResponseWriter, r *http.Request) {
		const collection = "/projects/project-1/sandboxes"
		switch {
		case r.Method == http.MethodGet && r.URL.Path == collection:
			w.Header().Set("Content-Type", "application/json; charset=utf-8")
			_, _ = w.Write([]byte(`{"sandboxes":[` + sandboxes + `]}`))
		case r.Method == http.MethodDelete && strings.HasPrefix(r.URL.Path, collection+"/"):
			*archived = append(*archived, strings.TrimPrefix(r.URL.Path, collection+"/"))
			writeSandboxArchive(w)
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(server.Close)
	return server
}

// rmPurgeAt is when writeSandboxArchive says an archived discobox is purged.
var rmPurgeAt = time.Date(2026, 11, 26, 9, 30, 0, 0, time.UTC)

// writeSandboxArchive answers an archive the way the server does: with the
// project's archive retention and when the archived discobox is purged.
func writeSandboxArchive(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(http.StatusAccepted)
	_, _ = w.Write([]byte(`{"archiveRetentionSeconds":86400,"purgeAt":"` + rmPurgeAt.Format(time.RFC3339) + `"}`))
}

// namedSandboxJSON is one listing entry, wanted present or already archived.
// displayName is the NAME the table prints -- a terminal title, where the
// discobox has one -- and name is the configured name underneath it, the two
// being different for every discobox whose agent has titled its terminal.
func namedSandboxJSON(id, name, listedName, desiredState string) string {
	return `{"id":"` + id + `","projectId":"project-1","createdByUserId":"user-1","name":"` + listedName + `","displayName":"` + listedName +
		`","config":{"name":"` + name + `","image":""},"runtime":{"state":"ready","runtimeState":"running","displayState":"running","desiredState":"` + desiredState + `","generation":1,"observedGeneration":1},` +
		`"createdAt":"2026-01-01T00:00:00Z","updatedAt":"2026-01-01T00:00:00Z"}`
}

func runRM(t *testing.T, serverURL string, args ...string) (string, string, error) {
	t.Helper()
	cmd := NewRootCommand()
	var out, errOut bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&errOut)
	cmd.SetArgs(append([]string{"--server", serverURL, "--project", "project-1"}, args...))
	err := cmd.Execute()
	return out.String(), errOut.String(), err
}

// One invocation archives every discobox it was given, and an argument is the
// NAME the listing prints, a full ID, or a short one.
func TestRemoveCommandArchivesEveryArgument(t *testing.T) {
	var archived []string
	server := rmTestServer(t, &archived)

	out, _, err := runRM(t, server.URL, "rm", "Fixing the flaky test", "sbx_2f7p", rmArchivedID)
	if err != nil {
		t.Fatalf("execute rm: %v", err)
	}
	if got, want := strings.Join(archived, ","), strings.Join([]string{rmDocsID, rmAPIID, rmArchivedID}, ","); got != want {
		t.Fatalf("archived = %q, want %q", got, want)
	}
	if got, want := out, rmDocsID+" archived\n"+rmAPIID+" archived\n"+rmArchivedID+" archived\n"; got != want {
		t.Fatalf("stdout = %q, want %q", got, want)
	}
}

// An already-archived discobox answers to its name. rm resolves against the
// whole `discobox ls` listing rather than the runtime candidates the pickers
// use, so a name the listing still shows never comes back as no such discobox;
// resolving through listProjectSandboxCandidates instead would fail this.
func TestRemoveCommandResolvesArchivedByName(t *testing.T) {
	var archived []string
	server := rmTestServer(t, &archived)

	if _, _, err := runRM(t, server.URL, "rm", "stale"); err != nil {
		t.Fatalf("execute rm of an archived discobox: %v", err)
	}
	if got, want := strings.Join(archived, ","), rmArchivedID; got != want {
		t.Fatalf("archived = %q, want %q", got, want)
	}
}

// delete is the same command: the API's own verb reaches it for anyone who
// read it there first.
func TestRemoveCommandDeleteAlias(t *testing.T) {
	var archived []string
	server := rmTestServer(t, &archived)

	if _, _, err := runRM(t, server.URL, "delete", "docs"); err != nil {
		t.Fatalf("execute delete: %v", err)
	}
	if got, want := strings.Join(archived, ","), rmDocsID; got != want {
		t.Fatalf("archived = %q, want %q", got, want)
	}
}

// archive is the same command: it is what rm does to a discobox, and the word
// its help, its result and `admin box unarchive` all use.
func TestRemoveCommandArchiveAlias(t *testing.T) {
	var archived []string
	server := rmTestServer(t, &archived)

	if _, _, err := runRM(t, server.URL, "archive", "docs"); err != nil {
		t.Fatalf("execute archive: %v", err)
	}
	if got, want := strings.Join(archived, ","), rmDocsID; got != want {
		t.Fatalf("archived = %q, want %q", got, want)
	}
}

// An argument nothing in the directory answers to is reported the way it was
// written -- as a name, or, where its shape says it was meant as one, as an ID
// tried project-wide too -- and the arguments beside it still run.
func TestRemoveCommandReportsUnresolvedArgument(t *testing.T) {
	for _, tc := range []struct{ arg, want string }{
		{arg: "no-such-box", want: `no discobox named "no-such-box"`},
		// Shaped like a short ID, so it was tried as one as well.
		{arg: "nope", want: `no discobox for "nope"`},
	} {
		t.Run(tc.arg, func(t *testing.T) {
			var archived []string
			server := rmTestServer(t, &archived)

			_, errOut, err := runRM(t, server.URL, "rm", tc.arg, "docs")
			if err == nil {
				t.Fatal("execute rm error = nil, want the failed argument reported")
			}
			if got, want := err.Error(), "failed to archive 1 discobox"; got != want {
				t.Fatalf("error = %q, want %q", got, want)
			}
			if !strings.Contains(errOut, tc.want) {
				t.Fatalf("stderr = %q, want %q", errOut, tc.want)
			}
			// The rest of the arguments still ran.
			if got, want := strings.Join(archived, ","), rmDocsID; got != want {
				t.Fatalf("archived = %q, want %q", got, want)
			}
		})
	}
}

// The configured name still resolves for a discobox whose agent has titled its
// terminal, so a name learned before the title appeared does not stop working.
func TestRemoveCommandResolvesConfiguredNameBehindATitle(t *testing.T) {
	var archived []string
	server := rmTestServer(t, &archived)

	if _, _, err := runRM(t, server.URL, "rm", "docs"); err != nil {
		t.Fatalf("execute rm by configured name: %v", err)
	}
	if got, want := strings.Join(archived, ","), rmDocsID; got != want {
		t.Fatalf("archived = %q, want %q", got, want)
	}
}

// Two discoboxes under one window title is an everyday duplicate, and nothing
// is archived for an argument that cannot say which was meant.
func TestRemoveCommandRefusesAnAmbiguousName(t *testing.T) {
	var archived []string
	server := rmTestServerListing(t, &archived,
		namedSandboxJSON(rmDocsID, "docs", "Claude Code", "present")+`,`+
			namedSandboxJSON(rmAPIID, "api", "Claude Code", "present"))

	_, errOut, err := runRM(t, server.URL, "rm", "Claude Code")
	if err == nil {
		t.Fatal("execute rm error = nil, want the ambiguous argument refused")
	}
	if len(archived) != 0 {
		t.Fatalf("archived = %v, want nothing archived for an ambiguous name", archived)
	}
	for _, want := range []string{"names more than one discobox", rmDocsID, rmAPIID} {
		if !strings.Contains(errOut, want) {
			t.Fatalf("stderr = %q, want it to contain %q", errOut, want)
		}
	}
}

// Under -o json, rm writes one object with an entry per argument, in the order
// given: a failure is an entry carrying its error, the arguments beside it
// still run, and the command still fails.
func TestRemoveCommandWritesJSONUnderOutputJSON(t *testing.T) {
	var archived []string
	server := rmTestServer(t, &archived)

	out, errOut, err := runRM(t, server.URL, "-o", "json", "rm", "docs", "no-such-box", "sbx_2f7p")
	if err == nil {
		t.Fatal("execute rm error = nil, want the failed argument reported")
	}
	if got, want := err.Error(), "failed to archive 1 discobox"; got != want {
		t.Fatalf("error = %q, want %q", got, want)
	}
	if want := `failed to archive discobox "no-such-box"`; !strings.Contains(errOut, want) {
		t.Fatalf("stderr = %q, want %q", errOut, want)
	}
	var got struct {
		Results []map[string]string `json:"results"`
	}
	if err := json.Unmarshal([]byte(out), &got); err != nil {
		t.Fatalf("stdout under -o json is not JSON: %v\n%q", err, out)
	}
	// The failure's entry is the error stderr says, whatever its wording.
	if len(got.Results) == 3 && strings.HasPrefix(got.Results[1]["error"], `no discobox named "no-such-box"`) {
		got.Results[1]["error"] = "…"
	}
	want := []map[string]string{
		{"argument": "docs", "id": rmDocsID, "result": "archived"},
		{"argument": "no-such-box", "error": "…"},
		{"argument": "sbx_2f7p", "id": rmAPIID, "result": "archived"},
	}
	if !reflect.DeepEqual(got.Results, want) {
		t.Fatalf("results = %v, want %v", got.Results, want)
	}
	if got, want := strings.Join(archived, ","), rmDocsID+","+rmAPIID; got != want {
		t.Fatalf("archived = %q, want %q", got, want)
	}
}

// Archiving is reversible only until the retention runs out, and only by a
// command under admin: rm says which command restores what it archived, and
// until when, on stderr, leaving stdout the IDs scripts read (#1549).
func TestRemoveCommandSaysHowToUnarchive(t *testing.T) {
	var archived []string
	server := rmTestServer(t, &archived)

	out, errOut, err := runRM(t, server.URL, "rm", "docs")
	if err != nil {
		t.Fatalf("execute rm: %v", err)
	}
	if want := rmDocsID + " archived\n"; out != want {
		t.Fatalf("stdout = %q, want %q", out, want)
	}
	for _, want := range []string{
		"discobox admin box unarchive " + rmDocsID,
		rmPurgeAt.Local().Format("2006-01-02 15:04 MST"),
		"archive retention 24h",
	} {
		if !strings.Contains(errOut, want) {
			t.Fatalf("stderr = %q, want it to name %q", errOut, want)
		}
	}
}

// The raw admin spelling archives the same way, so it says the same.
func TestAdminBoxRemoveSaysHowToUnarchive(t *testing.T) {
	var archived []string
	server := rmTestServer(t, &archived)

	_, errOut, err := runRM(t, server.URL, "admin", "box", "rm", rmDocsID)
	if err != nil {
		t.Fatalf("execute admin box rm: %v", err)
	}
	if want := "discobox admin box unarchive " + rmDocsID; !strings.Contains(errOut, want) {
		t.Fatalf("stderr = %q, want it to name %q", errOut, want)
	}
}

// A discobox already being purged answers with no purge time: nothing
// restores it, and rm says so rather than offering a command that cannot.
func TestArchiveNoteForADiscoboxBeingPurged(t *testing.T) {
	note, restorable := archiveKept(apimodel.SandboxArchive{ArchiveRetentionSeconds: 86400})
	if restorable || !strings.Contains(note, "already being purged") {
		t.Fatalf("note = %q, want it to say the discobox is already being purged", note)
	}
}

// formatSeconds drops the zero units time.Duration.String adds, so a
// retention reads as it was set.
func TestFormatSecondsDropsZeroUnits(t *testing.T) {
	for in, want := range map[time.Duration]string{
		24 * time.Hour:             "24h",
		90 * time.Minute:           "1h30m",
		10 * time.Minute:           "10m",
		30 * time.Second:           "30s",
		time.Hour + 30*time.Second: "1h0m30s",
	} {
		if got := formatSeconds(int64(in / time.Second)); got != want {
			t.Errorf("formatSeconds(%s) = %q, want %q", in, got, want)
		}
	}
}
