package visibletext

import "testing"

func TestFirstHidden(t *testing.T) {
	t.Parallel()
	for s, want := range map[string]int{
		"":                         -1,
		"gh auth token é 界 \ufffd": -1,
		"a\x1b[2K":                 1,
		"é\n":                      2,
		"a\u009b":                  1,
		"a\x9b":                    1,
		"a\u202e":                  1,
		"a\u00a0":                  1,
		"a\ufe0f":                  1,
		"a\U000e0100":              1,
		"a\u034f":                  1,
		"a\u3164":                  1,
	} {
		if got := FirstHidden(s); got != want {
			t.Errorf("FirstHidden(%q) = %d, want %d", s, got, want)
		}
	}
}
