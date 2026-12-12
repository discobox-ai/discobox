package ghostsnp

import (
	"bytes"
	"encoding/binary"
	"errors"
	"hash/crc32"
	"io"
	"os"
	"slices"
	"strings"
	"testing"
)

// The fixture is the snapshot rex 1.0.1 gave of a 12 by 40 terminal whose
// program set a title and bracketed paste, printed fourteen numbered lines,
// and then styled, wide, linked and underlined text. Against a real rex the
// decoder is checked by rexexec's live snapshot tests; this holds it on every
// lane.
func fixture(t *testing.T) []byte {
	t.Helper()
	data, err := os.ReadFile("testdata/rex-1.0.1.ghostsnp")
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func text(rows []Row) []string {
	out := make([]string, len(rows))
	for i, row := range rows {
		var line strings.Builder
		for _, cell := range row.Cells {
			if cell.Rune != 0 {
				line.WriteRune(cell.Rune)
				line.WriteString(string(cell.Extra))
			}
		}
		out[i] = line.String()
	}
	return out
}

func TestDecode(t *testing.T) {
	src := bytes.NewReader(append(fixture(t), "after"...))
	snapshot, err := Decode(src, Options{MaxHistory: 1000})
	if err != nil {
		t.Fatal(err)
	}
	if rest, _ := io.ReadAll(src); string(rest) != "after" {
		t.Errorf("what follows the snapshot: %q", rest)
	}
	if snapshot.Rows != 12 || snapshot.Cols != 40 || snapshot.Title != "fixture" || !snapshot.Mode(ModeBracketedPaste) || snapshot.Alternate {
		t.Errorf("terminal: %dx%d %q paste %v alternate %v", snapshot.Cols, snapshot.Rows, snapshot.Title, snapshot.Mode(ModeBracketedPaste), snapshot.Alternate)
	}
	all := append(text(snapshot.Primary.History), text(snapshot.Primary.Active)...)
	for _, want := range []string{"line 1", "line 14", "bold red colours", //nolint:misspell // The fixture's own text.
		"wide 世界 é", "link", "curly"} {
		if !slices.Contains(all, want) {
			t.Errorf("no row %q in %q", want, all)
		}
	}
	if len(snapshot.Primary.History) == 0 || len(snapshot.Primary.Active) != 12 {
		t.Errorf("history %d rows, screen %d", len(snapshot.Primary.History), len(snapshot.Primary.Active))
	}
	vt := string(snapshot.VT())
	for _, want := range []string{"\x1b]2;fixture", "line 1\x1b[K\r\n", "世\x1b[8G界", "\x1b]8;id=a;https://example.com\x1b\\", "\x1b[?2004h"} {
		if !strings.Contains(vt, want) {
			t.Errorf("the repaint lacks %q: %q", want, vt)
		}
	}
}

// A terminal keeps one mouse tracking mode and one encoding, so turning any
// of them off turns off the one that is on. A repaint that says each mode is
// on or off has to say every off first.
func TestRepaintTurnsModesOffBeforeOn(t *testing.T) {
	snapshot, err := Decode(bytes.NewReader(fixture(t)), Options{})
	if err != nil {
		t.Fatal(err)
	}
	snapshot.Modes |= 1<<ModeMouseNormal | 1<<ModeMouseSGR
	vt := string(snapshot.VT())
	lastOff := strings.LastIndex(vt, "\x1b[?1016l")
	for _, on := range []string{"\x1b[?1000h", "\x1b[?1006h"} {
		if at := strings.Index(vt, on); at < 0 || lastOff < 0 || at < lastOff {
			t.Errorf("%q does not follow every off: %q", on, vt)
		}
	}
	// Off is said too: a client attaching again may hold what was on before.
	for _, want := range []string{"\x1b[=0;1u", "\x1b[>4;0m", "\x1b[?5l", "\x1b[20l"} {
		if !strings.Contains(vt, want) {
			t.Errorf("the repaint lacks %q: %q", want, vt)
		}
	}
}

func TestDecodeCapsHistory(t *testing.T) {
	snapshot, err := Decode(bytes.NewReader(fixture(t)), Options{MaxHistory: 2})
	if err != nil {
		t.Fatal(err)
	}
	if got := text(snapshot.Primary.History); len(got) != 2 {
		t.Errorf("history: %q", got)
	}
}

func TestDecodeRefuses(t *testing.T) {
	whole := fixture(t)

	// A version this does not read is still passed over, so the output after
	// it is where the caller expects it.
	later := slices.Clone(whole)
	binary.LittleEndian.PutUint16(later[len(Magic):], version+1)
	src := bytes.NewReader(append(later, "after"...))
	if _, err := Decode(src, Options{}); !errors.Is(err, ErrVersion) {
		t.Errorf("a later version: %v", err)
	}
	if rest, _ := io.ReadAll(src); string(rest) != "after" {
		t.Errorf("what follows a later version: %q", rest)
	}

	corrupt := slices.Clone(whole)
	corrupt[envelopeSize+recordHeaderSize] ^= 1
	if _, err := Decode(bytes.NewReader(corrupt), Options{}); err == nil || !strings.Contains(err.Error(), "checksum") {
		t.Errorf("a corrupt record: %v", err)
	}

	if _, err := Decode(strings.NewReader("not a snapshot"), Options{}); err == nil {
		t.Error("decoded what is not a snapshot")
	}
	// Every truncation is an error, never a panic or a clean end.
	for i := range len(whole) {
		if _, err := Decode(bytes.NewReader(whole[:i]), Options{MaxHistory: 1000}); err == nil {
			t.Fatalf("decoded the first %d bytes", i)
		}
		if err := Skip(bytes.NewReader(whole[:i])); err == nil {
			t.Fatalf("skipped the first %d bytes", i)
		}
	}
}

// The decoder reads what a program made rex write: no payload may panic it,
// checksum aside.
func FuzzDecodeRecords(f *testing.F) {
	data, err := os.ReadFile("testdata/rex-1.0.1.ghostsnp")
	if err != nil {
		f.Fatal(err)
	}
	r := reader{src: bytes.NewReader(data[envelopeSize:])}
	for {
		tag, payload, err := r.next()
		if err != nil {
			break
		}
		f.Add(tag, slices.Clone(payload))
	}
	f.Fuzz(func(_ *testing.T, tag uint16, payload []byte) {
		var out bytes.Buffer
		out.Write(data[:envelopeSize])
		// The fixture's records, with the first of this tag replaced.
		src := reader{src: bytes.NewReader(data[envelopeSize:])}
		replaced := false
		for {
			next, original, err := src.next()
			if err != nil {
				break
			}
			if next == tag && !replaced {
				original, replaced = payload, true
			}
			writeRecord(&out, next, original)
		}
		snapshot, err := Decode(&out, Options{MaxHistory: 100})
		if err == nil {
			_ = snapshot.VT()
		}
	})
}

func writeRecord(out *bytes.Buffer, tag uint16, payload []byte) {
	var header [recordHeaderSize]byte
	binary.LittleEndian.PutUint16(header[0:], tag)
	binary.LittleEndian.PutUint32(header[2:], uint32(len(payload)))
	sum := crc32.Update(crc32.Checksum(header[:6], castagnoli), castagnoli, payload)
	binary.LittleEndian.PutUint32(header[6:], sum)
	out.Write(header[:])
	out.Write(payload)
}
