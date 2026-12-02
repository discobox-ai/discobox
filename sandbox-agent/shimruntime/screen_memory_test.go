package shimruntime

import (
	"fmt"
	"runtime"
	"strings"
	"testing"
)

// A full scrollback is memory a long-lived terminal keeps for its whole life,
// so it must cost about the text it holds: the emulator keeps each scrolled-off
// line as its rendered string, where cells would be over a hundred bytes each
// (#146). What is measured is the growth from an empty screen to a full
// scrollback; the screens themselves are a fixed cost of the emulator.
func TestScreenScrollbackMemoryIsBoundedByItsText(t *testing.T) {
	const rows, cols = 50, 200
	heap := func() uint64 {
		runtime.GC()
		runtime.GC()
		var m runtime.MemStats
		runtime.ReadMemStats(&m)
		return m.HeapAlloc
	}
	s := newScreenBuffer(rows, cols, DefaultScrollbackLines)
	empty := heap()
	line := strings.Repeat("x", cols-2)
	for i := 0; i < DefaultScrollbackLines+rows; i++ {
		s.write(fmt.Appendf(nil, "\x1b[3%dm%s\x1b[0m\r\n", i%8, line))
	}
	if got := s.emu.Scrollback().Len(); got != DefaultScrollbackLines {
		t.Fatalf("scrollback holds %d lines, want %d", got, DefaultScrollbackLines)
	}
	used := int64(heap()) - int64(empty)
	runtime.KeepAlive(s)
	text := int64(DefaultScrollbackLines * cols)
	t.Logf("a full scrollback adds %d KiB for %d KiB of text (%.1f bytes/cell)", used/1024, text/1024, float64(used)/float64(text))
	if used > 4*text {
		t.Fatalf("a full scrollback adds %d KiB for %d KiB of text; want at most 4x", used/1024, text/1024)
	}
}
