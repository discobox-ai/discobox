package agentreport

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

const status = `{
  "observedAt": "2027-01-01T10:00:00Z",
  "resources": {"processes": [{"pid": 1, "command": "secret --token"}]},
  "ports": [{"port": 8080, "protocol": "http"}],
  "sourceStates": [{"slug": "primary", "state": "materialized"}],
  "runtimeConfigRevision": 7,
  "rawSecrets": true,
  "signIns": true,
  "meta": {"name": "box", "tags": {"b": "2", "a": "1"}},
  "managedSkillsRevision": 3,
  "installedSkillNames": ["commit"],
  "appliedSourceResets": {"primary": 2},
  "oomKills": {"count": 1, "last": {"at": "2027-01-01T09:00:00Z"}},
  "autostop": {"idleTimeoutSeconds": 900, "lastActivityAt": "2027-01-01T09:59:00Z", "idle": false, "wakeAt": "2027-01-02T00:00:00Z"},
  "sessions": [{"terminalId": "ex_1", "harnessId": "claude", "primary": true, "title": "work", "attacherCount": 1,
    "lastAccessedAt": "2027-01-01T09:58:00Z", "startedAt": "2027-01-01T08:00:00Z", "execStatus": "running",
    "programStatus": {"state": "working", "reportedAt": "2027-01-01T09:59:30Z"}}],
  "sources": [{"slug": "primary", "target": "/workspace/x", "clean": false, "branch": "main", "headCommit": "abc",
    "porcelain": "1 .M N... file", "observedAt": "2027-01-01T10:00:00Z", "diffBase": "def", "diffFiles": 1}],
  "provision": {"state": "provisioning", "ready": false, "run": 2, "runStartedAt": "2027-01-01T08:00:00Z", "updatedAt": "2027-01-01T08:01:00Z", "features": {
    "git": {"state": "ready", "how": "adopted", "version": "2.50", "startedAt": "2027-01-01T08:00:01Z"},
    "node": {"state": "provisioning", "how": "installed", "step": "install", "progress": {"percent": 40}},
    "rust": {"state": "failed", "error": "no network", "log": "/var/log/rust", "version": "1"}}}
}`

func TestReduceKeepsOnlyWhatIsReported(t *testing.T) {
	report, err := Reduce([]byte(status))
	if err != nil {
		t.Fatal(err)
	}
	want := `{"appliedSourceResets":{"primary":2},"autostop":{"idle":false,"wakeAt":"2027-01-02T00:00:00Z"},` +
		`"installedSkillNames":["commit"],"managedSkillsRevision":3,"meta":{"name":"box","tags":{"b":"2","a":"1"}},` +
		`"observedAt":"2027-01-01T10:00:00Z","oomKills":{"count":1,"last":{"at":"2027-01-01T09:00:00Z"}},` +
		`"provision":{"features":{"git":{"how":"adopted","startedAt":"2027-01-01T08:00:01Z","state":"ready"},"node":{"how":"installed","progress":{"percent":40},"state":"provisioning","step":"install"},` +
		`"rust":{"error":"no network","log":"/var/log/rust","state":"failed"}},"ready":false,"run":2,"runStartedAt":"2027-01-01T08:00:00Z","state":"provisioning","updatedAt":"2027-01-01T08:01:00Z"},` +
		`"sessions":[{"attacherCount":1,"execStatus":"running","lastAccessedAt":"2027-01-01T09:58:00Z","primary":true,` +
		`"programStatus":{"reportedAt":"2027-01-01T09:59:30Z","state":"working"},"startedAt":"2027-01-01T08:00:00Z","terminalId":"ex_1","title":"work"}],` +
		`"signIns":true,"sources":[{"branch":"main","clean":false,"diffBase":"def","diffFiles":1,"headCommit":"abc","slug":"primary"}]}`
	if string(report) != want {
		t.Fatalf("report =\n%s\nwant\n%s", report, want)
	}
	again, err := Reduce(report)
	if err != nil || string(again) != want {
		t.Fatalf("a report reduced again = %s, %v", again, err)
	}
}

// A member of a type this code does not expect does not cost the report the
// others, and a document that is no object is refused.
func TestReduceToleratesWhatItCannotRead(t *testing.T) {
	report, err := Reduce([]byte(`{"sessions": "none", "sources": [1, null], "provision": {"ready": true, "features": []}, "signIns": true}`))
	if err != nil || !json.Valid(report) || !strings.Contains(string(report), `"signIns":true`) {
		t.Fatalf("report = %s, %v", report, err)
	}
	for _, document := range []string{`[]`, `"x"`, `{`, ``} {
		if report, err := Reduce([]byte(document)); err == nil {
			t.Errorf("Reduce(%q) = %s, want an error", document, report)
		}
	}
}

func TestKeyChangesWithWhatAReportSays(t *testing.T) {
	key := func(document string) string {
		t.Helper()
		report, err := Reduce([]byte(document))
		if err != nil {
			t.Fatal(err)
		}
		out, err := Key(report)
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	held := key(status)
	for name, edit := range map[string][2]string{
		"the observation time":      {`"observedAt": "2027-01-01T10:00:00Z",` + "\n  \"resources\"", `"observedAt": "2027-01-01T10:00:15Z",` + "\n  \"resources\""},
		"the last access":           {`T09:58:00Z`, `T09:59:59Z`},
		"who is attached":           {`"attacherCount": 1`, `"attacherCount": 0`},
		"a repeated program state":  {`T09:59:30Z`, `T10:00:00Z`},
		"a port":                    {`8080`, `8081`},
		"a process":                 {`"pid": 1`, `"pid": 2`},
		"the order of an object":    {`"b": "2", "a": "1"`, `"a": "1", "b": "2"`},
		"a changed file's name":     {`1 .M N... file`, `1 .M N... other`},
		"the last activity":         {`T09:59:00Z`, `T09:59:10Z`},
		"a ready feature's version": {`2.50`, `2.51`},
	} {
		if !strings.Contains(status, edit[0]) {
			t.Fatalf("%s: the status has no %q", name, edit[0])
		}
		if key(strings.Replace(status, edit[0], edit[1], 1)) != held {
			t.Errorf("%s changed the key", name)
		}
	}
	for name, edit := range map[string][2]string{
		"the title":          {`"title": "work"`, `"title": "rest"`},
		"the program":        {`"state": "working"`, `"state": "blocked"`},
		"the tags":           {`"a": "1"`, `"a": "3"`},
		"the branch":         {`"branch": "main"`, `"branch": "fix"`},
		"the diff":           {`"diffFiles": 1`, `"diffFiles": 2`},
		"idle":               {`"idle": false`, `"idle": true`},
		"the wake":           {`2027-01-02T00:00:00Z`, `2027-01-03T00:00:00Z`},
		"a feature":          {`"state": "ready"`, `"state": "failed"`},
		"the skill revision": {`"managedSkillsRevision": 3`, `"managedSkillsRevision": 4`},
	} {
		if key(strings.Replace(status, edit[0], edit[1], 1)) == held {
			t.Errorf("%s did not change the key", name)
		}
	}
}

func TestLastAccess(t *testing.T) {
	observed := time.Date(2027, 1, 1, 10, 0, 0, 0, time.UTC)
	for name, tc := range map[string]struct {
		report string
		want   time.Time
	}{
		"none":     {`{"sessions":[{"attacherCount":0}]}`, time.Time{}},
		"attached": {`{"sessions":[{"attacherCount":1,"lastAccessedAt":"2027-01-01T09:00:00Z"}]}`, observed},
		"newest":   {`{"sessions":[{"lastAccessedAt":"2027-01-01T08:00:00Z"},{"lastAccessedAt":"2027-01-01T09:00:00Z"}]}`, observed.Add(-time.Hour)},
		"unusable": {`{"sessions":[{"lastAccessedAt":"9999-12-31T23:59:59-10:00"},{"lastAccessedAt":"2027-01-01T09:00:00Z"}]}`, observed.Add(-time.Hour)},
		"unread":   {`{"sessions":3}`, time.Time{}},
	} {
		if got := LastAccess([]byte(tc.report), observed); !got.Equal(tc.want) {
			t.Errorf("%s: LastAccess = %v, want %v", name, got, tc.want)
		}
	}
}

func TestAsksForPowerDown(t *testing.T) {
	for report, want := range map[string]bool{
		`{}`:                                     false,
		`{"autostop":{"idle":false}}`:            false,
		`{"autostop":{"sleep":null}}`:            false,
		`{"autostop":{"idle":true}}`:             true,
		`{"autostop":{"sleep":{"request":"x"}}}`: true,
		`{"autostop":{"primaryExitedAt":"2027-01-01T09:00:00Z"}}`: true,
	} {
		if got := AsksForPowerDown([]byte(report)); got != want {
			t.Errorf("AsksForPowerDown(%s) = %t", report, got)
		}
	}
}
