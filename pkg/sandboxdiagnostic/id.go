package sandboxdiagnostic

import (
	"crypto/rand"
	"time"
)

// crockford is the alphabet a ULID is written in.
const crockford = "0123456789ABCDEFGHJKMNPQRSTVWXYZ"

// idLength is a ULID's length: 48 bits of milliseconds and 80 random bits,
// five to a character.
const idLength = 26

// NewID is a ULID: IDs made later sort after ones made earlier, to the
// millisecond.
func NewID(at time.Time) string {
	var raw [16]byte
	ms := uint64(max(at.UnixMilli(), 0)) //nolint:gosec // not negative.
	for i := range 6 {
		raw[i] = byte(ms >> (40 - 8*i)) //nolint:gosec // one byte at a time.
	}
	_, _ = rand.Read(raw[6:]) // never fails
	var out [idLength]byte
	for i := range out {
		// 130 bits are written for 128: the first character holds three.
		var value byte
		for bit := range 5 {
			position := i*5 + bit - 2
			value <<= 1
			if position >= 0 {
				value |= raw[position/8] >> (7 - position%8) & 1
			}
		}
		out[i] = crockford[value]
	}
	return string(out[:])
}

// ValidID reports whether id is a ULID as NewID writes one. An ID is a file
// name in the pool's outbox and part of what seals the snapshot, so nothing
// else is taken for one.
func ValidID(id string) bool {
	if len(id) != idLength || id[0] > '7' {
		return false
	}
	for i := range len(id) {
		if !isCrockford(id[i]) {
			return false
		}
	}
	return true
}

func isCrockford(c byte) bool {
	return c >= '0' && c <= '9' || c >= 'A' && c <= 'Z' && c != 'I' && c != 'L' && c != 'O' && c != 'U'
}
