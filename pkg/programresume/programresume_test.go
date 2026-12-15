package programresume

import (
	"strings"
	"testing"
	"time"
)

// The spec's test vectors (revision 0.6), under its dummy token at the time
// they were made: Sequence must make each byte for byte.
const vectorToken = "dummy-token-replace-me" //nolint:gosec // the spec's published dummy token.

var vectorTime = time.Unix(1795543200, 0)

func TestSequenceMakesTheSpecVectors(t *testing.T) {
	for _, tc := range []struct {
		name   string
		report Report
		body   string
	}{
		{
			"neovim session",
			Report{PID: 74877, Time: vectorTime, Argv: []string{"nvim", "-S", "/home/user/.local/state/nvim/sessions/8f2c1d.vim"}},
			"pid=74877:time=1795543200:argv=bnZpbQ==,LVM=,L2hvbWUvdXNlci8ubG9jYWwvc3RhdGUvbnZpbS9zZXNzaW9ucy84ZjJjMWQudmlt" +
				":mac=9dbb99bfb856749a87563839d7ce9062818d78cf25909db93f309e0cd3b1909b",
		},
		{
			"neovim clear",
			Report{PID: 74877, Time: vectorTime, Clear: true},
			"pid=74877:time=1795543200:clear=1:mac=c30603369f98fef581a4098be889175b0c74f0641e49f8b25f4326cb38f97c93",
		},
		{
			"lazygit with cwd",
			Report{PID: 74877, Time: vectorTime, Argv: []string{"lazygit"}, Cwd: "/home/user/src/project"},
			"pid=74877:time=1795543200:argv=bGF6eWdpdA==:cwd=L2hvbWUvdXNlci9zcmMvcHJvamVjdA==" +
				":mac=35cb909805c380336efd3689a125acc774a9dec8422a1d21492ebec06ca758e1",
		},
		{
			"wrapper",
			Report{PID: 90412, Time: vectorTime, Argv: []string{"resume-wrap", "ssh", "devbox"}},
			"pid=90412:time=1795543200:argv=cmVzdW1lLXdyYXA=,c3No,ZGV2Ym94" +
				":mac=e76149d0ba54a83570ffab0583867dacdfa23928ba9d18604f0badea88b62b65",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := Sequence(vectorToken, tc.report)
			if want := "\x1b]7577;" + tc.body + "\x1b\\"; !ok || got != want {
				t.Fatalf("Sequence = %q, %t; want %q", got, ok, want)
			}
		})
	}
}

// The token signs a report and is never in it.
func TestSequenceNeverCarriesTheToken(t *testing.T) {
	token := "0123456789abcdef0123456789abcdef"
	seq, _ := Sequence(token, Report{PID: 7, Time: vectorTime, Argv: []string{"discobox", "attach", "sbx_x"}})
	if strings.Contains(seq, token) {
		t.Fatalf("sequence %q carries the token", seq)
	}
}

func TestSequenceRefusesWhatSomeTerminalWouldDrop(t *testing.T) {
	if _, ok := Sequence(vectorToken, Report{PID: 7, Time: vectorTime, Argv: []string{"x", strings.Repeat("a", MaxSequence)}}); ok {
		t.Fatal("a sequence longer than MaxSequence was offered")
	}
}
