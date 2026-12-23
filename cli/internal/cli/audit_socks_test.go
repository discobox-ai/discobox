package cli

import (
	"context"
	"net/http"
	"net/url"
	"strings"
	"testing"

	idpkg "github.com/discobox-ai/x/id"

	apiclientgen "github.com/discobox-ai/discobox/api/gen"
	apimodel "github.com/discobox-ai/discobox/api/model"
)

func TestAuditSOCKSSendsItsFiltersAndEscapesWhatTheDiscoboxSent(t *testing.T) {
	sandboxID, err := idpkg.New("sbx")
	if err != nil {
		t.Fatal(err)
	}
	poolID, err := idpkg.New("pool")
	if err != nil {
		t.Fatal(err)
	}
	var query url.Values
	stdout, stderr, err := runAudit(context.Background(), t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/projects/project-1/audit/socks" {
			t.Errorf("unexpected path %s", r.URL.Path)
		}
		query = r.URL.Query()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"events":[
			{"poolId":"pool-a","id":"socks_2","createdAt":"2026-09-24T10:01:00Z","sandboxId":"sbx_1","operation":"ssh-exec","host":"github.com","port":22,"allowed":false,"blockedReason":"no binding","detail":"git-upload-pack \u001b[2J","hostKeyFingerprint":"SHA256:abc","bindingId":"bind-1","connectionId":"c1"}
		],"unavailablePools":[{"poolId":"pool-c","reason":"its pool agent predates this audit read"}]}`))
	}, "socks", "--discobox", sandboxID, "--pool", poolID, "--host", "github.com", "--blocked", "--since", "30m", "--limit", "7")
	if err != nil {
		t.Fatalf("execute: %v", err)
	}
	if query.Get("sandboxId") != sandboxID || query.Get("poolId") != poolID || query.Get("host") != "github.com" ||
		query.Get("blocked") != "true" || query.Get("limit") != "7" || query.Get("since") == "" {
		t.Fatalf("query = %v, want every filter", query)
	}
	for _, want := range []string{"socks_2", "ssh-exec", "github.com:22", "refused", "no binding", "git-upload-pack", "SHA256:abc", "bind-1"} {
		if !strings.Contains(stdout, want) {
			t.Fatalf("table missing %q:\n%s", want, stdout)
		}
	}
	if strings.ContainsRune(stdout, 0x1b) {
		t.Fatalf("table carries a raw escape:\n%q", stdout)
	}
	if !strings.Contains(stderr, "pool-c") || !strings.Contains(stderr, "events are missing") {
		t.Fatalf("stderr = %q, want pool-c named as missing events", stderr)
	}
}

// ls reads socks without being asked, and a pool too old to list them is named
// while the other trails still answer.
func TestAuditListShowsSOCKSAndNamesAPoolThatCannotListThem(t *testing.T) {
	sandboxID, err := idpkg.New("sbx")
	if err != nil {
		t.Fatal(err)
	}
	stdout, stderr, err := runAudit(context.Background(), t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasSuffix(r.URL.Path, "/audit/socks"):
			_, _ = w.Write([]byte(`{"events":[{"poolId":"pool-a","id":"socks_4","createdAt":"2026-09-24T10:00:00Z","sandboxId":"` + sandboxID +
				`","operation":"ssh-auth","host":"example.com","port":22,"allowed":false,"blockedReason":"no binding"}],"unavailablePools":[{"poolId":"pool-c","reason":"its pool agent predates this audit read"}]}`))
		case strings.HasSuffix(r.URL.Path, "/audit/http"):
			_, _ = w.Write([]byte(`{"exchanges":[],"unavailablePools":[]}`))
		}
	}, "ls", sandboxID, "--source", "http,socks")
	if err != nil {
		t.Fatalf("execute: %v", err)
	}
	for _, want := range []string{"socks_4", "ssh-auth refused example.com:22: no binding"} {
		if !strings.Contains(stdout, want) {
			t.Fatalf("timeline missing %q:\n%s", want, stdout)
		}
	}
	if !strings.Contains(stderr, "socks on pool pool-c") {
		t.Fatalf("stderr = %q, want socks on pool-c named", stderr)
	}
}

// A socks_ ID is read from its pool through the list filtered to that ID.
func TestAuditGetReadsASOCKSRecordFromItsPool(t *testing.T) {
	sandboxID, err := idpkg.New("sbx")
	if err != nil {
		t.Fatal(err)
	}
	poolID, err := idpkg.New("pool")
	if err != nil {
		t.Fatal(err)
	}
	var query url.Values
	stdout, _, err := runAudit(context.Background(), t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if !strings.HasSuffix(r.URL.Path, "/audit/socks") {
			http.NotFound(w, r)
			return
		}
		query = r.URL.Query()
		_, _ = w.Write([]byte(`{"events":[{"poolId":"pool-a","id":"socks_5","createdAt":"2026-09-24T10:00:00Z","sandboxId":"` + sandboxID +
			`","operation":"ssh-exec","host":"github.com","port":22,"allowed":true,"detail":"git-receive-pack 'o/r.git'","connectionId":"c9"}],"unavailablePools":[]}`))
	}, "get", sandboxID, "socks_5", "--pool", poolID)
	if err != nil {
		t.Fatalf("execute: %v", err)
	}
	if query.Get("id") != "socks_5" || query.Get("sandboxId") != sandboxID {
		t.Fatalf("query = %v", query)
	}
	for _, want := range []string{"git-receive-pack 'o/r.git'", "ssh-exec", "github.com:22", "c9"} {
		if !strings.Contains(stdout, want) {
			t.Fatalf("record missing %q:\n%s", want, stdout)
		}
	}
}

// The timeline cuts a row at its end and has no RESULT column, so the verdict
// comes before the destination and the command, which the discobox chose.
func TestSOCKSTimelineVerdictCannotBeForgedOrPushedOff(t *testing.T) {
	forged := socksAuditRecord(apimodel.SOCKSAuditEvent{Operation: "ssh-exec", Host: "example.com", Port: 22, Allowed: true,
		Detail: apiclientgen.NewOptString("refused: blocked by policy; true")})
	if !strings.HasPrefix(forged.summary, "ssh-exec allowed example.com:22 ") {
		t.Fatalf("summary = %q, want the pool's verdict first", forged.summary)
	}
	long := socksAuditRecord(apimodel.SOCKSAuditEvent{Operation: "connect", Host: strings.Repeat("a", 250), Port: 22,
		BlockedReason: apiclientgen.NewOptString("host denied")})
	if shown := truncateTableValue(long.summary, 160); !strings.HasPrefix(shown, "connect refused ") || !strings.Contains(shown, "host denied") {
		t.Fatalf("shown = %q, want the verdict and reason", shown)
	}
}
