package randomname

import (
	"bytes"
	"errors"
	"regexp"
	"slices"
	"strings"
	"testing"
)

func TestGenerateJoinsFirstNameAndSurname(t *testing.T) {
	name, err := generate(bytes.NewReader([]byte{0, 0}))
	if err != nil {
		t.Fatalf("generate: %v", err)
	}
	if want := firstNames[0] + "_" + surnames[0]; name != want {
		t.Fatalf("generate = %q, want %q", name, want)
	}
}

// A draw that lands on a famous pair is drawn again.
func TestGenerateDrawsAgainOnAFamousName(t *testing.T) {
	first, last, _ := strings.Cut(famous[0], "_")
	draw := []byte{byte(slices.Index(firstNames[:], first)), byte(slices.Index(surnames[:], last)), 0, 0}
	name, err := generate(bytes.NewReader(draw))
	if err != nil {
		t.Fatalf("generate: %v", err)
	}
	if want := firstNames[0] + "_" + surnames[0]; name != want {
		t.Fatalf("generate = %q, want %q after skipping %q", name, want, famous[0])
	}
}

// Every famous pair is one the lists can draw, so none is dead weight, and
// the first pair Generate can give is not famous.
func TestFamousNamesAreDrawable(t *testing.T) {
	if slices.Contains(famous[:], firstNames[0]+"_"+surnames[0]) {
		t.Fatalf("%s_%s is famous; TestGenerateDrawsAgainOnAFamousName needs it not to be", firstNames[0], surnames[0])
	}
	for _, name := range famous {
		first, last, ok := strings.Cut(name, "_")
		if !ok || !slices.Contains(firstNames[:], first) || !slices.Contains(surnames[:], last) {
			t.Errorf("famous %q is not a first name and surname from the lists", name)
		}
	}
}

func TestVocabularyIsSafeAndUnique(t *testing.T) {
	wordPattern := regexp.MustCompile(`^[a-z]+$`)
	if len(firstNames) >= 256 || len(surnames) >= 256 {
		t.Errorf("lists have %d and %d entries; randomItem reads one byte, so each must stay under 256", len(firstNames), len(surnames))
	}
	for label, words := range map[string][]string{
		"first name": firstNames[:],
		"surname":    surnames[:],
	} {
		seen := make(map[string]struct{}, len(words))
		for _, word := range words {
			if !wordPattern.MatchString(word) {
				t.Errorf("%s %q contains characters outside a-z", label, word)
			}
			if _, ok := seen[word]; ok {
				t.Errorf("duplicate %s %q", label, word)
			}
			seen[word] = struct{}{}
		}
	}
}

// Count matches the handles Generate gives: every pair of the lists but the
// famous ones.
func TestCountIsEveryPairButTheFamous(t *testing.T) {
	pairs := 0
	for _, first := range firstNames {
		for _, last := range surnames {
			if !slices.Contains(famous[:], first+"_"+last) {
				pairs++
			}
		}
	}
	if Count() != pairs {
		t.Fatalf("Count = %d, want %d", Count(), pairs)
	}
}

func TestGeneratePropagatesRandomSourceError(t *testing.T) {
	want := errors.New("random source unavailable")
	_, err := generate(errorReader{err: want})
	if !errors.Is(err, want) {
		t.Fatalf("generate error = %v, want wrapped %v", err, want)
	}
}

type errorReader struct {
	err error
}

func (r errorReader) Read([]byte) (int, error) {
	return 0, r.err
}
