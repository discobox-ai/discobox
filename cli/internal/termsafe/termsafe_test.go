package termsafe

import "testing"

func TestEscape(t *testing.T) {
	t.Parallel()
	newline := func(r rune) bool { return r == '\n' }
	for _, tc := range []struct {
		name, in, want string
		keep           func(rune) bool
	}{
		{name: "printable text is unchanged", in: "gh auth token é 界", want: "gh auth token é 界"},
		{name: "C0 controls", in: "a\x1b[2K\r\n\tb", want: `a\x1b[2K\r\n\tb`},
		{name: "C1 control", in: "a\u009bb", want: `a\u009bb`},
		{name: "bidirectional override", in: "a\u202eb", want: `a\u202eb`},
		{name: "invalid UTF-8", in: "a\xffb", want: `a\xffb`},
		{name: "a kept rune", in: "a\n\x1b", want: "a\n" + `\x1b`, keep: newline},
	} {
		if got := Escape(tc.in, tc.keep); got != tc.want {
			t.Errorf("%s: Escape(%q) = %q, want %q", tc.name, tc.in, got, tc.want)
		}
	}
}

func TestEscapeHidden(t *testing.T) {
	t.Parallel()
	//nolint:gosec // G101: a test fixture naming a command, not a credential.
	for in, want := range map[string]string{
		"gh auth token é":          "gh auth token é",
		"a\x1b\u202e\x9b":          `a\x1b\u202e\x9b`,
		"a\ufe0f\U000e0100\u3164b": `a\ufe0f\U000e0100\u3164b`,
	} {
		if got := EscapeHidden(in); got != want {
			t.Errorf("EscapeHidden(%q) = %q, want %q", in, got, want)
		}
	}
	if got := Escape("❤\ufe0f", nil); got != "❤\ufe0f" {
		t.Errorf("Escape changed an emoji to %q", got)
	}
}
