package cli

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

const peerTestID = "d1-aaaa-bbbb"

// peerServer answers the project lookup and the enrollment, and records what
// each enrollment asked for.
func peerServer(t *testing.T, enrolled *[]map[string]any) *httptest.Server {
	t.Helper()
	const project = `{"id":"project-web","name":"web","ownerUserId":"user-1","default":true,"harnessChangesExplained":true,"createdAt":"2026-01-01T00:00:00Z","updatedAt":"2026-01-01T00:00:00Z"}`
	return httptest.NewServer(ignoringPortProbe(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/projects":
			_, _ = io.WriteString(w, `{"projects":[`+project+`]}`)
		case r.Method == http.MethodGet && (r.URL.Path == "/projects/default" || r.URL.Path == "/projects/project-web"):
			_, _ = io.WriteString(w, project)
		case r.Method == http.MethodPost && r.URL.Path == "/peers":
			body := map[string]any{}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Errorf("decode enrollment: %v", err)
			}
			*enrolled = append(*enrolled, body)
			reply := map[string]any{"id": body["peerId"], "role": body["role"], "createdAt": "2026-01-01T00:00:00Z", "updatedAt": "2026-01-01T00:00:00Z"}
			for _, field := range []string{"user", "projectId"} {
				if v, ok := body[field]; ok {
					reply[field] = v
				}
			}
			_ = json.NewEncoder(w).Encode(reply)
		case r.Method == http.MethodGet && r.URL.Path == "/peers":
			_, _ = io.WriteString(w, `{"peers":[`+
				// No role: what a server from before roles sends, for a
				// peer that is an admin of the whole server.
				`{"id":"d1-operator","name":"laptop","createdAt":"2026-01-01T00:00:00Z","updatedAt":"2026-01-01T00:00:00Z"},`+
				`{"id":"d1-alice","user":"alice","projectId":"project-web","role":"member","createdAt":"2026-01-02T00:00:00Z","updatedAt":"2026-01-02T00:00:00Z"}]}`)
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
}

func runPeer(t *testing.T, server *httptest.Server, args ...string) (string, error) {
	t.Helper()
	cmd := NewRootCommand()
	out := new(strings.Builder)
	cmd.SetOut(out)
	cmd.SetErr(out)
	cmd.SetArgs(append([]string{"--server", server.URL}, args...))
	err := cmd.Execute()
	return out.String(), err
}

// `peer add` says what the peer may do: a role always, and a user and the
// project resolved to its ID (ADR 26-12-09-609 §5).
func TestPeerAddEnrollsAScopedPeer(t *testing.T) {
	var enrolled []map[string]any
	server := peerServer(t, &enrolled)
	defer server.Close()

	if _, err := runPeer(t, server, "admin", "peer", "add", peerTestID, "--role", "member", "--user", "alice", "--in-project", "web"); err != nil {
		t.Fatalf("add a member: %v", err)
	}
	if len(enrolled) != 1 || enrolled[0]["peerId"] != peerTestID || enrolled[0]["role"] != "member" || enrolled[0]["user"] != "alice" || enrolled[0]["projectId"] != "project-web" {
		t.Fatalf("enrolled %+v, want alice as a member of project-web", enrolled)
	}

	// The root's DISCOBOX_PROJECT does not narrow an enrollment that names
	// no project: an admin of the whole server is what was asked for.
	t.Setenv("DISCOBOX_PROJECT", "web")
	if _, err := runPeer(t, server, "admin", "peer", "add", peerTestID, "--role", "admin"); err != nil {
		t.Fatalf("add an admin: %v", err)
	}
	if len(enrolled) != 2 || enrolled[1]["role"] != "admin" || enrolled[1]["projectId"] != nil || enrolled[1]["user"] != nil {
		t.Fatalf("enrolled %+v, want an admin of the whole server", enrolled[1])
	}
}

// Full access is never what an omitted flag gives: no role, no enrollment.
func TestPeerAddRequiresARole(t *testing.T) {
	var enrolled []map[string]any
	server := peerServer(t, &enrolled)
	defer server.Close()

	for _, args := range [][]string{{"admin", "peer", "add", peerTestID}, {"admin", "peer", "add", peerTestID, "--role", "owner"}} {
		_, err := runPeer(t, server, args...)
		if err == nil || !strings.Contains(err.Error(), "viewer, member or admin") {
			t.Fatalf("%v: err %v, want the roles named", args, err)
		}
	}
	if len(enrolled) != 0 {
		t.Fatalf("enrolled without a role: %+v", enrolled)
	}
}

// `peer ls` shows each enrollment's user, project and role, and a peer on the
// whole server as the default user, in every project; one listed with no role,
// by a server from before roles, as the admin it is there.
func TestPeerListShowsUserProjectAndRole(t *testing.T) {
	server := peerServer(t, new([]map[string]any))
	defer server.Close()

	out, err := runPeer(t, server, "admin", "peer", "ls")
	if err != nil {
		t.Fatalf("ls: %v", err)
	}
	lines := strings.Split(strings.TrimSpace(out), "\n")
	if len(lines) != 3 {
		t.Fatalf("ls printed:\n%s", out)
	}
	for _, want := range [][]string{{"PEER ID", "USER", "PROJECT", "ROLE"}, {"d1-alice", "alice", "project-web", "member"}, {"d1-operator", "laptop", "(default user)", "(all)", "admin"}} {
		found := false
		for _, line := range lines {
			matched := true
			for _, word := range want {
				matched = matched && strings.Contains(line, word)
			}
			found = found || matched
		}
		if !found {
			t.Errorf("no line holds %v:\n%s", want, out)
		}
	}
}
