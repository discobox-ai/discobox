package refreshcmd

import (
	"context"
	"runtime"
	"slices"
	"strings"
	"testing"
)

func TestSplitAndJoinRoundTrip(t *testing.T) {
	for _, tc := range []struct {
		line string
		want []string
	}{
		{"gh auth token", []string{"gh", "auth", "token"}},
		{"  gcloud   auth print-access-token ", []string{"gcloud", "auth", "print-access-token"}},
		{`op read "op://Private/GitHub token/credential"`, []string{"op", "read", "op://Private/GitHub token/credential"}},
		{`printf '%s' 'it'\''s'`, []string{"printf", "%s", "it's"}},
		{`a\ b ''`, []string{"a b", ""}},
	} {
		got, err := Split(tc.line)
		if err != nil || !slices.Equal(got, tc.want) {
			t.Fatalf("Split(%q) = %q, %v; want %q", tc.line, got, err, tc.want)
		}
		again, err := Split(Join(got))
		if err != nil || !slices.Equal(again, got) {
			t.Fatalf("Split(Join(%q)) = %q, %v", got, again, err)
		}
	}
	if _, err := Split(`gh "auth`); err == nil {
		t.Fatal("an unterminated quote split without error")
	}
}

// A hidden character is refused as the command is typed, before it can run, and
// the refusal shows it. Space between words is only space.
func TestSplitRefusesHiddenCharacters(t *testing.T) {
	for _, line := range []string{"touch 'a\x1b[2K'", "sh -c 'a\nb'", "a\u202eb", "tool\ufe0f", "gh auth token\u200b"} {
		_, err := Split(line)
		if err == nil || !strings.Contains(err.Error(), "control or invisible") || strings.ContainsAny(err.Error(), "\x1b\n\u202e\ufe0f\u200b") {
			t.Errorf("Split(%q) err = %v, want a refusal with the character escaped", line, err)
		}
	}
	if _, err := Split("gh auth token\u200b"); err == nil || !strings.Contains(err.Error(), `holds \u200b,`) {
		t.Errorf("err = %v, want it to name the character", err)
	}
	if _, err := Split("gh a\x9bb"); err == nil || !strings.Contains(err.Error(), "not UTF-8") {
		t.Errorf("err = %v, want a refusal of the byte", err)
	}
	if got, err := Split("gh\tauth\ntoken"); err != nil || !slices.Equal(got, []string{"gh", "auth", "token"}) {
		t.Errorf("Split = %q, %v", got, err)
	}
}

func TestRun(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses POSIX utilities")
	}
	ctx := context.Background()
	value, err := Run(ctx, []string{"printf", "  gho_abc\n"})
	if err != nil || value != "gho_abc" {
		t.Fatalf("Run = %q, %v; want the trimmed output", value, err)
	}
	if _, err := Run(ctx, []string{"true"}); err == nil || !strings.Contains(err.Error(), "printed nothing") {
		t.Fatalf("empty output err = %v", err)
	}
	_, err = Run(ctx, []string{"sh", "-c", "echo not logged in >&2; echo second >&2; exit 1"})
	if err == nil || !strings.Contains(err.Error(), "not logged in") || strings.Contains(err.Error(), "second") {
		t.Fatalf("failure err = %v, want stderr's first line", err)
	}
	if _, err := Run(ctx, []string{"head", "-c", "70000", "/dev/zero"}); err == nil || !strings.Contains(err.Error(), "more than") {
		t.Fatalf("overflow err = %v", err)
	}
}

// Display shows what a terminal would act on. Join keeps it, since it is what
// an edit form holds and what commands are compared by.
func TestDisplayEscapesWhatJoinKeeps(t *testing.T) {
	command := []string{"touch", "a\x1b[2K\rb c", "d\u202e"}
	if got, want := Display(command), `touch 'a\x1b[2K\rb c' d\u202e`; got != want {
		t.Errorf("Display = %q, want %q", got, want)
	}
	if got, want := Join(command), "touch 'a\x1b[2K\rb c' d\u202e"; got != want {
		t.Errorf("Join = %q, want %q", got, want)
	}
}

// A failure names the program, which is another member's text.
func TestRunEscapesTheProgramInAFailure(t *testing.T) {
	_, err := Run(context.Background(), []string{"/no-such-dir/a\x1b[2K\rb"})
	if err == nil || strings.ContainsAny(err.Error(), "\x1b\r") || !strings.Contains(err.Error(), `a\x1b[2K\rb`) {
		t.Errorf("err = %v, want the program with its escapes visible", err)
	}
}
