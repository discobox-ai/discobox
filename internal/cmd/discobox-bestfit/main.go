// Command discobox-bestfit writes pkg/secretroute's best-fit table: every
// character outside ASCII that a Windows code page's best-fit conversion
// (WideCharToMultiByte without WC_NO_BEST_FIT_CHARS) turns into an ASCII
// character that can move a path, read from the WCTABLE sections of the
// tables Microsoft publishes at unicode.org.
//
// It fetches the tables, so it is not a go:generate step: `task generate`
// and its check run offline. Run it with `go tool task generate:bestfit`
// when Microsoft publishes a new table; -tables reads them from a directory
// instead.
package main

import (
	"bufio"
	"context"
	"flag"
	"fmt"
	"go/format"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"unicode"
)

const source = "https://www.unicode.org/Public/MAPPINGS/VENDORS/MICSFT/WindowsBestFit/"

// codePages are every table published there: the ANSI code pages Windows
// converts a path to.
var codePages = []string{"874", "932", "936", "949", "950", "1250", "1251", "1252", "1253", "1254", "1255", "1256", "1257", "1258", "1361"}

// moves are the characters that move a path wherever they are: separators, a
// dot, a ";" that starts parameters, a "%" that starts an escape, and a space
// Windows trims from a segment.
const moves = `\/.;% `

// escapes are the characters that move a path only where they finish an
// escape: hex digits and IIS's "u".
const escapes = "0123456789abcdefABCDEFuU"

func main() {
	tables := flag.String("tables", "", "read bestfit<codepage>.txt from this directory instead of fetching them")
	out := flag.String("o", "pkg/secretroute/bestfit.go", "the Go file to write")
	flag.Parse()
	if err := run(*tables, *out); err != nil {
		fmt.Fprintf(os.Stderr, "discobox-bestfit: %v\n", err)
		os.Exit(1)
	}
}

func run(tables, out string) error {
	// Each character with every ASCII character some code page makes of it,
	// and the code pages that do.
	made := map[rune]map[byte][]string{}
	for _, cp := range codePages {
		body, err := table(tables, cp)
		if err != nil {
			return err
		}
		if err := read(body, cp, made); err != nil {
			return fmt.Errorf("bestfit%s.txt: %w", cp, err)
		}
	}
	var moving, escaping []entry
	for r, targets := range made {
		// The fullwidth forms are read in code, all of them.
		if 0xFF01 <= r && r <= 0xFF5E {
			continue
		}
		var move, esc []byte
		for c := range targets {
			if strings.IndexByte(moves, c) >= 0 {
				move = append(move, c)
			} else {
				esc = append(esc, c)
			}
		}
		if len(move) > 1 || len(move) == 1 && len(esc) > 0 {
			return fmt.Errorf("U+%04X becomes %q in different code pages; secretroute reads one", r, append(move, esc...))
		}
		if len(esc) > 2 {
			return fmt.Errorf("U+%04X becomes %q in different code pages; secretroute reads two at most", r, esc)
		}
		if len(move) == 1 {
			moving = append(moving, entry{r, move, targets})
		}
		if len(esc) > 0 {
			slices.Sort(esc)
			escaping = append(escaping, entry{r, esc, targets})
		}
	}
	if err := orderChoices(escaping); err != nil {
		return err
	}
	src, err := format.Source(render(moving, escaping))
	if err != nil {
		return err
	}
	return os.WriteFile(out, src, 0o600)
}

// orderChoices orders each character that code pages disagree on so that
// its first choice is made by one group of code pages and its second by the
// other, the same two groups for every such character. secretroute reads a
// path once with every first choice and once with every second, and an
// upstream converts a path with one code page, so each code page's reading
// is one of the two only while no code page takes the first choice of one
// character and the second of another. It fails when the tables cannot be
// split that way.
func orderChoices(escaping []entry) error {
	// Code pages are nodes; a character's two choices link the code pages
	// making the same one as alike and those making different ones as
	// opposite. Two groups exist when the links can be two-colored.
	type link struct {
		to       string
		opposite bool
	}
	links := map[string][]link{}
	var pages []string
	add := func(a, b string, opposite bool) {
		for _, cp := range []string{a, b} {
			if _, ok := links[cp]; !ok {
				links[cp] = nil
				pages = append(pages, cp)
			}
		}
		links[a] = append(links[a], link{b, opposite})
		links[b] = append(links[b], link{a, opposite})
	}
	for _, e := range escaping {
		if len(e.ascii) != 2 {
			continue
		}
		first, second := e.targets[e.ascii[0]], e.targets[e.ascii[1]]
		for _, cp := range first[1:] {
			add(first[0], cp, false)
		}
		for _, cp := range second[1:] {
			add(second[0], cp, false)
		}
		add(first[0], second[0], true)
	}
	slices.SortFunc(pages, byNumber)
	group := map[string]int{}
	for _, start := range pages {
		if _, ok := group[start]; ok {
			continue
		}
		group[start] = 0
		queue := []string{start}
		for len(queue) > 0 {
			cp := queue[0]
			queue = queue[1:]
			for _, l := range links[cp] {
				want := group[cp]
				if l.opposite {
					want = 1 - want
				}
				if g, ok := group[l.to]; !ok {
					group[l.to] = want
					queue = append(queue, l.to)
				} else if g != want {
					return fmt.Errorf("cp%s takes the first choice of one character and the second of another, and secretroute reads only two code page groups", l.to)
				}
			}
		}
	}
	for i, e := range escaping {
		if len(e.ascii) == 2 && group[e.targets[e.ascii[0]][0]] == 1 {
			escaping[i].ascii = []byte{e.ascii[1], e.ascii[0]}
		}
	}
	return nil
}

func byNumber(a, b string) int {
	x, _ := strconv.Atoi(a)
	y, _ := strconv.Atoi(b)
	return x - y
}

type entry struct {
	r       rune
	ascii   []byte
	targets map[byte][]string
}

func table(dir, cp string) ([]byte, error) {
	name := "bestfit" + cp + ".txt"
	if dir != "" {
		return os.ReadFile(filepath.Join(dir, name))
	}
	req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, source+name, nil)
	if err != nil {
		return nil, err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("%s: %s", name, resp.Status)
	}
	return io.ReadAll(resp.Body)
}

// read adds a table's WCTABLE entries whose character is outside ASCII and
// whose result is one ASCII byte in moves or escapes. A WCTABLE line is
// "<UTF-16 code unit> <code page bytes> ;comment".
func read(body []byte, cp string, made map[rune]map[byte][]string) error {
	inWC := false
	sc := bufio.NewScanner(strings.NewReader(string(body)))
	for sc.Scan() {
		line, _, _ := strings.Cut(sc.Text(), ";")
		fields := strings.Fields(line)
		if len(fields) == 0 {
			continue
		}
		switch strings.ToUpper(fields[0]) {
		case "WCTABLE":
			inWC = true
			continue
		case "MBTABLE", "DBCSRANGE", "DBCSTABLE", "ENDCODEPAGE", "CODEPAGE", "CPINFO":
			inWC = false
			continue
		}
		if !inWC || len(fields) < 2 {
			continue
		}
		u, err := strconv.ParseUint(fields[0], 0, 16)
		if err != nil {
			return fmt.Errorf("WCTABLE line %q: %w", sc.Text(), err)
		}
		b, err := strconv.ParseUint(fields[1], 0, 16)
		if err != nil {
			return fmt.Errorf("WCTABLE line %q: %w", sc.Text(), err)
		}
		c := byte(b)
		if u < 0x80 || b >= 0x80 || !strings.ContainsRune(moves+escapes, rune(c)) {
			continue
		}
		r := rune(u)
		if made[r] == nil {
			made[r] = map[byte][]string{}
		}
		made[r][c] = append(made[r][c], cp)
	}
	return sc.Err()
}

func render(moving, escaping []entry) []byte {
	byRune := func(a, b entry) int { return int(a.r - b.r) }
	slices.SortFunc(moving, byRune)
	slices.SortFunc(escaping, byRune)
	var b strings.Builder
	b.WriteString("// Code generated by internal/cmd/discobox-bestfit. DO NOT EDIT.\n")
	b.WriteString("// From Microsoft's best-fit tables at " + source + ";\n")
	b.WriteString("// run `go tool task generate:bestfit` to regenerate it.\n\n")
	b.WriteString("package secretroute\n\n")
	b.WriteString("// bestFitMoves are the characters outside ASCII and the fullwidth forms\n")
	b.WriteString("// that a Windows code page's best-fit conversion turns into a separator, a\n")
	b.WriteString("// dot, a \";\", a \"%\" or a space, with the ASCII each becomes.\n")
	b.WriteString("var bestFitMoves = map[rune]byte{\n")
	for _, e := range moving {
		fmt.Fprintf(&b, "\t%s: %s, // %s\n", runeLit(e.r), strconv.QuoteRune(rune(e.ascii[0])), pages(e))
	}
	b.WriteString("}\n\n")
	b.WriteString("// bestFitEscapes are the characters outside ASCII and the fullwidth forms\n")
	b.WriteString("// that a Windows code page's best-fit conversion turns into a hex digit or\n")
	b.WriteString("// a \"u\", with what each becomes: two characters where code pages disagree,\n")
	b.WriteString("// the first made by one group of code pages and the second by the other,\n")
	b.WriteString("// the same two groups for every such character (orderChoices).\n")
	b.WriteString("var bestFitEscapes = map[rune]string{\n")
	for _, e := range escaping {
		fmt.Fprintf(&b, "\t%s: %q, // %s\n", runeLit(e.r), string(e.ascii), pages(e))
	}
	b.WriteString("}\n")
	return []byte(b.String())
}

func runeLit(r rune) string {
	return fmt.Sprintf("'\\u%04X'", r)
}

// pages names the character and the code pages that make each of its results.
func pages(e entry) string {
	var parts []string
	for _, c := range e.ascii {
		cps := slices.Clone(e.targets[c])
		slices.SortFunc(cps, byNumber)
		parts = append(parts, fmt.Sprintf("%q: cp%s", c, strings.Join(cps, ", cp")))
	}
	name := fmt.Sprintf("U+%04X", e.r)
	if unicode.IsPrint(e.r) && !unicode.Is(unicode.Mn, e.r) {
		name = string(e.r)
	}
	return name + " " + strings.Join(parts, "; ")
}
