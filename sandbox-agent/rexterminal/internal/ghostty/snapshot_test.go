package ghostty

import (
	"bytes"
	"encoding/binary"
	"hash/crc32"
	"testing"
)

func TestSnapshotEncodesTerminalState(t *testing.T) {
	a, err := Snapshot(t.Context(), 91, 33, []byte("\x1b[31mRex snapshot\x1b[m"))
	if err != nil {
		t.Fatal(err)
	}
	b, err := Snapshot(t.Context(), 91, 33, nil)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Equal(a, b) || len(a) < 20 || string(a[:8]) != "GHOSTSNP" || binary.LittleEndian.Uint16(a[8:]) != 1 {
		t.Fatal("expected a GHOSTSNP v1 snapshot that includes the replay")
	}
	table := crc32.MakeTable(crc32.Castagnoli)
	var last uint16
	for records := a[10:]; len(records) != 0; {
		if len(records) < 10 {
			t.Fatal("truncated snapshot header")
		}
		size := int(binary.LittleEndian.Uint32(records[2:]))
		if size > len(records)-10 {
			t.Fatal("truncated snapshot record")
		}
		crc := crc32.Update(crc32.Checksum(records[:6], table), table, records[10:10+size])
		if crc != binary.LittleEndian.Uint32(records[6:]) {
			t.Fatal("invalid snapshot record checksum")
		}
		last = binary.LittleEndian.Uint16(records)
		records = records[10+size:]
	}
	if last != 6 {
		t.Fatalf("last record tag = %d, want FINISH (6)", last)
	}
}
