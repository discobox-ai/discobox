package main

import (
	"strings"
	"testing"
)

// The reading with every second choice is one code page's only while the
// code pages split into two groups; a table that crosses them is refused,
// not written as a pair of readings neither of which is a real code page's.
func TestOrderChoicesKeepsEachCodePageOnOneSide(t *testing.T) {
	escaping := []entry{
		// X is 0 under cp1254 and 1 under cp1252; Y is e under cp1252 and f
		// under cp1254, so sorted by value, cp1254 would read X's first
		// choice and Y's second.
		{'X', []byte("01"), map[byte][]string{'0': {"1254"}, '1': {"1252"}}},
		{'Y', []byte("ef"), map[byte][]string{'e': {"1252"}, 'f': {"1254"}}},
	}
	if err := orderChoices(escaping); err != nil {
		t.Fatal(err)
	}
	if got := string(escaping[0].ascii[:1]) + string(escaping[1].ascii[:1]); got != "1e" && got != "0f" {
		t.Fatalf("first choices %q are not one code page's", got)
	}

	crossed := []entry{
		{'X', []byte("01"), map[byte][]string{'0': {"1254"}, '1': {"1252"}}},
		{'Y', []byte("ef"), map[byte][]string{'e': {"1252"}, 'f': {"1250"}}},
		{'Z', []byte("23"), map[byte][]string{'2': {"1254"}, '3': {"1250"}}},
	}
	if err := orderChoices(crossed); err == nil || !strings.Contains(err.Error(), "two code page groups") {
		t.Fatalf("orderChoices(crossed) = %v, want a refusal", err)
	}

	// Two separate disagreements placed first, then one that links them:
	// still two groups, with one of them turned over.
	linked := []entry{
		{'A', []byte("01"), map[byte][]string{'0': {"932"}, '1': {"936"}}},
		{'B', []byte("23"), map[byte][]string{'2': {"1250"}, '3': {"1252"}}},
		{'C', []byte("45"), map[byte][]string{'4': {"932"}, '5': {"1250"}}},
	}
	if err := orderChoices(linked); err != nil {
		t.Fatal(err)
	}
	first := map[string]bool{}
	for _, e := range linked {
		for _, cp := range e.targets[e.ascii[0]] {
			first[cp] = true
		}
	}
	for _, e := range linked {
		for _, cp := range e.targets[e.ascii[1]] {
			if first[cp] {
				t.Fatalf("cp%s reads both a first and a second choice: %+v", cp, linked)
			}
		}
	}
}
