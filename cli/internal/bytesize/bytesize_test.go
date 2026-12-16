package bytesize

import "testing"

// A size takes the units docker's --memory takes, all binary, and a bare
// number stays bytes.
func TestParse(t *testing.T) {
	for text, want := range map[string]int64{
		"0":       0,
		"1048576": 1 << 20,
		"512m":    512 << 20,
		"8g":      8 << 30,
		"8G":      8 << 30,
		"8gb":     8 << 30,
		"8GiB":    8 << 30,
		"8 GiB":   8 << 30,
		"1.5g":    3 << 29,
		"2t":      2 << 40,
		"64k":     64 << 10,
		"100b":    100,
	} {
		if got, err := Parse(text); err != nil || got != want {
			t.Errorf("Parse(%q) = %d, %v; want %d", text, got, err, want)
		}
	}
	for _, text := range []string{"", "eight", "8x", "-1g", "1.5b", "8gig", "99999999t"} {
		if got, err := Parse(text); err == nil {
			t.Errorf("Parse(%q) = %d, want an error", text, got)
		}
	}
}
