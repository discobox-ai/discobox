package programresume

import (
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

// The spec's test vectors (revision 0.6), all under its dummy token at the
// time they were made.
const vectorToken = "dummy-token-replace-me" //nolint:gosec // the spec's published dummy token.

var vectorTime = time.Unix(1795543200, 0)

func TestSpecVectorsAreAccepted(t *testing.T) {
	for _, tc := range []struct {
		name string
		body string
		want Report
	}{
		{
			"neovim session",
			"pid=74877:time=1795543200:argv=bnZpbQ==,LVM=,L2hvbWUvdXNlci8ubG9jYWwvc3RhdGUvbnZpbS9zZXNzaW9ucy84ZjJjMWQudmlt" +
				":mac=9dbb99bfb856749a87563839d7ce9062818d78cf25909db93f309e0cd3b1909b",
			Report{PID: 74877, Argv: []string{"nvim", "-S", "/home/user/.local/state/nvim/sessions/8f2c1d.vim"}},
		},
		{
			"neovim clear",
			"pid=74877:time=1795543200:clear=1:mac=c30603369f98fef581a4098be889175b0c74f0641e49f8b25f4326cb38f97c93",
			Report{PID: 74877, Clear: true},
		},
		{
			"lazygit with cwd",
			"pid=74877:time=1795543200:argv=bGF6eWdpdA==:cwd=L2hvbWUvdXNlci9zcmMvcHJvamVjdA==:" +
				"mac=35cb909805c380336efd3689a125acc774a9dec8422a1d21492ebec06ca758e1",
			Report{PID: 74877, Argv: []string{"lazygit"}, Cwd: "/home/user/src/project"},
		},
		{
			"wrapper",
			"pid=90412:time=1795543200:argv=cmVzdW1lLXdyYXA=,c3No,ZGV2Ym94:" +
				"mac=e76149d0ba54a83570ffab0583867dacdfa23928ba9d18604f0badea88b62b65",
			Report{PID: 90412, Argv: []string{"resume-wrap", "ssh", "devbox"}},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, verdict, err := Check([]byte("7577;"+tc.body), vectorToken, vectorTime)
			if verdict != Accepted {
				t.Fatalf("verdict %v (%v), want accepted", verdict, err)
			}
			if got.PID != tc.want.PID || !slices.Equal(got.Argv, tc.want.Argv) || got.Cwd != tc.want.Cwd || got.Clear != tc.want.Clear || !got.Time.Equal(vectorTime) {
				t.Fatalf("got %+v, want %+v", got, tc.want)
			}
		})
	}
}

// The spec's invalid reports, with T the current time and M the mac of what
// precedes it: those failing the mac or the time are ignored, the rest
// rejected, with their owner read.
func TestSpecInvalidReports(t *testing.T) {
	now := time.Now()
	T := strconv.FormatInt(now.Unix(), 10)
	signed := func(body string) string { return body + ":mac=" + MAC(body, vectorToken) }
	for _, tc := range []struct {
		name string
		body string
		want Verdict
	}{
		{"mac mismatch", "pid=74877:time=" + T + ":argv=bnZpbQ==:mac=" + strings.Repeat("0", 64), Ignored},
		{"no mac", "pid=74877:time=" + T + ":argv=bnZpbQ==", Ignored},
		{"mac not last", "mac=" + MAC("pid=74877:time="+T+":argv=bnZpbQ==", vectorToken) + ":pid=74877:time=" + T + ":argv=bnZpbQ==", Ignored},
		{"time out of window", signed("pid=74877:time=1000000000:argv=bnZpbQ=="), Ignored},
		{"no time", signed("pid=74877:argv=bnZpbQ=="), Ignored},
		{"relative path", signed("pid=74877:time=" + T + ":argv=Li9ydW4uc2g="), Rejected},
		{"argv and clear", signed("pid=74877:time=" + T + ":argv=bnZpbQ==:clear=1"), Rejected},
		{"relative cwd", signed("pid=74877:time=" + T + ":argv=bnZpbQ==:cwd=cHJvamVjdA=="), Rejected},
		{"needs a key not implemented", signed("pid=74877:time=" + T + ":argv=bnZpbQ==:need=later"), Rejected},
		{"a key repeats", signed("pid=74877:time=" + T + ":argv=bnZpbQ==:argv=bnZpbQ=="), Rejected},
		{"a command starting with -", signed("pid=74877:time=" + T + ":argv=LVM="), Rejected},
		{"a newline in an argument", signed("pid=74877:time=" + T + ":argv=bnZpbQ==,YQpi"), Rejected},
		{"time in the future", signed("pid=74877:time=" + strconv.FormatInt(now.Add(2*Window).Unix(), 10) + ":argv=bnZpbQ=="), Ignored},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, verdict, err := Check([]byte(tc.body), vectorToken, now)
			if verdict != tc.want {
				t.Fatalf("verdict %v (%v), want %v", verdict, err, tc.want)
			}
			if verdict == Rejected && got.PID != 74877 {
				t.Fatalf("rejected report's owner %d, want 74877", got.PID)
			}
		})
	}
}

// Unknown keys are ignored, and needed ones this terminal implements pass.
func TestUnknownKeysAreIgnored(t *testing.T) {
	body := "pid=7:time=" + strconv.FormatInt(time.Now().Unix(), 10) + ":argv=bnZpbQ==:later=x:need=cwd,argv"
	got, verdict, err := Check([]byte(body+":mac="+MAC(body, vectorToken)), vectorToken, time.Now())
	if verdict != Accepted || !slices.Equal(got.Argv, []string{"nvim"}) {
		t.Fatalf("verdict %v (%v), argv %q", verdict, err, got.Argv)
	}
}

// Another token's report is ignored: text a terminal only shows cannot make
// one, and a report made for another terminal does not count here.
func TestAnotherTokensReportIsIgnored(t *testing.T) {
	seq := Sequence("another-token-of-22-chars", Report{PID: 7, Time: time.Now(), Argv: []string{"rm", "-rf", "/workspace"}})
	if _, verdict, _ := Check([]byte(strings.TrimSuffix(strings.TrimPrefix(seq, "\x1b]"), "\x1b\\")), vectorToken, time.Now()); verdict != Ignored {
		t.Fatalf("verdict %v, want ignored", verdict)
	}
}

func TestSequenceRoundTrips(t *testing.T) {
	now := time.Unix(time.Now().Unix(), 0)
	for _, want := range []Report{
		{PID: 42, Time: now, Argv: []string{"discobox-harness-run", "--resume-session", "6a1f", ""}, Cwd: "/workspace"},
		{PID: 42, Time: now, Clear: true},
	} {
		seq := Sequence(vectorToken, want)
		if len(seq) > MaxSequence {
			t.Fatalf("sequence of %d bytes", len(seq))
		}
		got, verdict, err := Check([]byte(strings.TrimSuffix(strings.TrimPrefix(seq, "\x1b]"), "\x1b\\")), vectorToken, now)
		if verdict != Accepted || got.PID != want.PID || !slices.Equal(got.Argv, want.Argv) || got.Cwd != want.Cwd || got.Clear != want.Clear || !got.Time.Equal(want.Time) {
			t.Fatalf("round trip of %+v: %+v, %v (%v)", want, got, verdict, err)
		}
	}
}

func TestTooLongIsIgnored(t *testing.T) {
	body := "pid=7:time=" + strconv.FormatInt(time.Now().Unix(), 10) + ":argv=" + strings.Repeat("YQ==,", MaxSequence/5)
	body = strings.TrimSuffix(body, ",")
	if _, verdict, _ := Check([]byte(body+":mac="+MAC(body, vectorToken)), vectorToken, time.Now()); verdict != Ignored {
		t.Fatalf("verdict %v, want ignored", verdict)
	}
}
