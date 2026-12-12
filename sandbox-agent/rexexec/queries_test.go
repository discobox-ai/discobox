package rexexec

import (
	"strings"
	"testing"
)

func TestQueryFilter(t *testing.T) {
	for _, test := range []struct{ name, in, want string }{
		{"text", "hello \x1b[31mred\x1b[m\r\n", "hello \x1b[31mred\x1b[m\r\n"},
		{"device attributes", "a\x1b[c\x1b[0c\x1b[>c\x1b[=c\x1bZb", "ab"},
		{"a device attributes answer", "\x1b[?62;22c", "\x1b[?62;22c"},
		{"status reports", "a\x1b[5n\x1b[6n\x1b[?6n\x1b[?996nb", "ab"},
		{"mode requests", "a\x1b[?2004$p\x1b[4$pb", "ab"},
		{"a soft reset", "\x1b[!p", "\x1b[!p"},
		{"version and keyboard", "a\x1b[>q\x1b[?ub", "ab"},
		{"cursor style and keyboard push", "\x1b[2 q\x1b[>1u\x1b[<u", "\x1b[2 q\x1b[>1u\x1b[<u"},
		{"size queries", "a\x1b[14t\x1b[16t\x1b[18t\x1b[19tb", "ab"},
		{"title stack", "\x1b[22;0t\x1b[23;0t", "\x1b[22;0t\x1b[23;0t"},
		{"in-band size reports", "a\x1b[?2048hb\x1b[?2048lc", "abc"},
		{"in-band size reports among modes", "\x1b[?2004;2048h", "\x1b[?2004h"},
		{"settings queries", "a\x1bP$qm\x1b\\\x1bP+q544e\x1b\\b", "ab"},
		{"another device control string", "\x1bPq#0;2;0;0;0\x1b\\", "\x1bPq#0;2;0;0;0\x1b\\"},
		{"palette queries", "a\x1b]4;1;?\x07\x1b]4;1;?;2;?\x1b\\b", "ab"},
		{"a palette change with a query", "\x1b]4;1;?;2;#ff0000\x07", "\x1b]4;2;#ff0000\x07"},
		{"a palette change", "\x1b]4;1;#ff0000\x1b\\", "\x1b]4;1;#ff0000\x1b\\"},
		{"kitty colors", "a\x1b]21;foreground=?\x07b\x1b]21;cursor=red\x07", "ab\x1b]21;cursor=red\x07"},
		{"clipboard read", "a\x1b]5522;type=read\x07b", "ab"},
		{"program status", "a\x1b]7501;?\x07\x1b]7501;state=working\x07", "a\x1b]7501;state=working\x07"},
		{"queries rex leaves", "\x1b]10;?\x07\x1b]11;?\x1b\\\x1b]52;c;?\x07", "\x1b]10;?\x07\x1b]11;?\x1b\\\x1b]52;c;?\x07"},
		{"titles", "\x1b]0;4;?\x07\x1b]2;title\x1b\\", "\x1b]0;4;?\x07\x1b]2;title\x1b\\"},
		{"graphics query", "a\x1b_Gi=31,s=1,v=1,a=q,t=d,f=24;AAAA\x1b\\b", "ab"},
		{"graphics", "\x1b_Ga=T,f=100,i=2;AAAA\x1b\\", "\x1b_Ga=T,f=100,i=2,q=2;AAAA\x1b\\"},
		{"graphics with no data", "\x1b_Ga=d,q=1\x1b\\", "\x1b_Ga=d,q=2\x1b\\"},
		{"another application program command", "\x1b_hello\x1b\\", "\x1b_hello\x1b\\"},
		{"an interrupted sequence", "\x1b[3\x1b[6nx\x1b]0;t\x1b[cy", "\x1b[3x\x1b]0;ty"},
		{"a canceled sequence", "\x1b[6\x18n", "\x1b[6\x18n"},
	} {
		t.Run(test.name, func(t *testing.T) {
			var whole QueryFilter
			if got := string(whole.Filter([]byte(test.in))); got != test.want {
				t.Errorf("whole: got %q, want %q", got, test.want)
			}
			var split QueryFilter
			var got []byte
			for i := range len(test.in) {
				got = append(got, split.Filter([]byte{test.in[i]})...)
			}
			if string(got) != test.want {
				t.Errorf("byte by byte: got %q, want %q", got, test.want)
			}
		})
	}
}

// A program that never ends a sequence must not make the filter hold what it
// prints.
func TestQueryFilterHoldsLittle(t *testing.T) {
	for name, start := range map[string]string{
		"an OSC number": "\x1b]", "an OSC string": "\x1b]4;", "a CSI": "\x1b[",
		"a graphics command": "\x1b_G", "a device control": "\x1bP",
	} {
		var f QueryFilter
		in := start + strings.Repeat("1", 1<<20)
		out := f.Filter([]byte(in))
		if held := len(in) - len(out); held > maxHeldString+len(start) {
			t.Errorf("%s: %d bytes held back", name, held)
		}
	}
}
