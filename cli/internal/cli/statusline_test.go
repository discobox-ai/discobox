package cli

import (
	"bytes"
	"strings"
	"testing"

	"charm.land/lipgloss/v2"
)

// A pool host's failure is quoted verbatim into the status line, and those
// arrive with embedded newlines. On a line rewritten in place they are fatal:
// \r\x1b[K erases one row, so every row the text spilled onto stays on the
// screen under whatever the caller drew next.
func TestOneLineFoldsAMultiLineFailure(t *testing.T) {
	got := oneLine("the discobox failed: connect to guest port 3002:\n  Connection reset by peer\nUserInfo={\n}", 0)
	want := "the discobox failed: connect to guest port 3002: Connection reset by peer UserInfo={ }"
	if got != want {
		t.Fatalf("oneLine() = %q, want %q", got, want)
	}
}

// Too long is the same bug without the newlines: the text wraps onto rows the
// erase cannot reach.
func TestOneLineFitsTheTerminal(t *testing.T) {
	const width = 40
	got := oneLine("pulling discobox-harness-claude-code:v0.1.0-alpha.7 — 146.7 MiB of 1.8 GiB, 1/40 layers", width)
	if runeLen(got) > width-1 {
		t.Fatalf("oneLine() is %d runes wide, want at most %d: %q", runeLen(got), width-1, got)
	}
	if got[len(got)-len("…"):] != "…" {
		t.Fatalf("oneLine() = %q, want it to end in an ellipsis", got)
	}
}

func TestOneLineLeavesAFittingLineAlone(t *testing.T) {
	const text = "waiting for a pool to take it"
	if got := oneLine(text, 80); got != text {
		t.Fatalf("oneLine() = %q, want %q", got, text)
	}
}

// An unknown width is not a reason to wrap: off a terminal there is no cursor
// to confuse, and the whole line is the record worth keeping.
func TestOneLineKeepsEverythingWhenWidthIsUnknown(t *testing.T) {
	long := "pulling an image with a very long reference indeed, and rather a lot of layers to go with it"
	if got := oneLine(long, 0); got != long {
		t.Fatalf("oneLine() truncated with no width: %q", got)
	}
}

// Off a terminal each report is a line of its own, so a phase the server
// repeats while it lasts is printed once, and again only once it has ended or
// another has taken its place.
func TestAStatusLineOffATerminalPrintsARepeatedPhaseOnce(t *testing.T) {
	var out bytes.Buffer
	line := newStatusLine(&out, colorNever)
	for _, text := range []string{"rebuilding sb-1", "rebuilding sb-1", "rebuilding sb-1", "", "waiting for the pool", "waiting for the pool", "", "rebuilding sb-1"} {
		line.set(text)
	}
	line.clear()
	if got, want := out.String(), "rebuilding sb-1\nwaiting for the pool\nrebuilding sb-1\n"; got != want {
		t.Fatalf("printed %q, want %q", got, want)
	}
}

// A row is cut by the cells it takes, not its runes: wide runes are two
// cells, and a row cut by runes would wrap and be left behind by erase.
func TestOneLineCutsByCells(t *testing.T) {
	for _, width := range []int{4, 9, 20, 41} {
		for _, text := range []string{strings.Repeat("界", 40), strings.Repeat("ab🎉", 20), strings.Repeat("x", 80)} {
			got := oneLine(text, width)
			if cells := lipgloss.Width(got); cells > width-1 {
				t.Errorf("oneLine(%q, %d) = %q, %d cells", text[:6], width, got, cells)
			}
			if !strings.HasSuffix(got, "…") {
				t.Errorf("oneLine(%q, %d) = %q, want an ellipsis", text[:6], width, got)
			}
		}
	}
	for _, width := range []int{3, 8, 30} {
		if got := oneLineKeepingIndent("    "+strings.Repeat("界", 20), width); lipgloss.Width(got) > width-1 {
			t.Errorf("oneLineKeepingIndent(…, %d) = %q, %d cells", width, got, lipgloss.Width(got))
		}
	}
}

// Once the line is cleared, print writes nothing: a narration winding down
// must not write into what the caller draws next.
func TestStatusLinePrintAfterClearIsSilent(t *testing.T) {
	var out bytes.Buffer
	line := newStatusLine(&out, colorNever)
	line.print("before")
	line.clear()
	line.print("after")
	if got := out.String(); got != "before\n" {
		t.Errorf("wrote %q", got)
	}
}
