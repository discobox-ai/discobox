package rexexec

import (
	"bytes"
	"slices"
	"strings"
)

// QueryFilter takes out of a terminal's output what an attached client's
// terminal must not act on, because rex has already acted on it. rex answers a
// program's terminal queries itself, whoever is attached, and its data stream
// carries the queries on (ADR 26-12-08-817 §7): a client's terminal that saw
// one would answer it too, and the program would read the second answer as
// typed input. The queries it takes out are the ones rex 1.0.1 was seen to
// answer. The ones rex leaves unanswered, such as the default colors (OSC 10
// and 11) and the clipboard (OSC 52), pass, for the client's terminal to
// answer.
//
// It also takes out in-band size reports (mode 2048), which rex sends itself,
// and asks a client's terminal not to answer a kitty graphics command.
//
// A sequence may be split anywhere between calls. One filter serves one
// stream, and only one goroutine.
type QueryFilter struct {
	state filterState
	// held is the sequence so far, while it is not yet known whether it is
	// one to take out.
	held []byte
	// str is the kind of control string being read: ']', 'P', or '_'.
	str byte
}

type filterState int

const (
	filterGround filterState = iota
	// filterEscape: an ESC is held.
	filterEscape
	// filterCSI: a CSI sequence is held up to its final byte.
	filterCSI
	// filterPrefix: a control string is held until its start says what it is.
	filterPrefix
	// filterWhole: a control string is held up to its end, which decides.
	filterWhole
	// filterWholeEscape: filterWhole, after an ESC.
	filterWholeEscape
	// filterPass: inside a control string that passes.
	filterPass
	// filterDrop: inside a control string being taken out.
	filterDrop
	// filterDropEscape: filterDrop, after an ESC.
	filterDropEscape
)

const (
	esc = 0x1b
	bel = 0x07
	can = 0x18
	sub = 0x1a
)

// Lengths past which a held sequence passes as it is: no query is this long,
// and no OSC it looks for has this long a number. Every buffer of the
// program's output is bounded by one of these.
const (
	maxOSCNumber  = 8
	maxHeldCSI    = 256
	maxHeldString = 4096
)

// Filter returns data without what the client must not see, holding back the
// end of a sequence data stops inside.
func (f *QueryFilter) Filter(data []byte) []byte {
	out := make([]byte, 0, len(data)+len(f.held))
	for _, b := range data {
		out = f.step(out, b)
	}
	return out
}

func (f *QueryFilter) step(out []byte, b byte) []byte {
	switch f.state {
	case filterGround:
		if b == esc {
			f.state, f.held = filterEscape, append(f.held[:0], b)
			return out
		}
		return append(out, b)
	case filterEscape:
		return f.escape(out, b)
	case filterCSI:
		switch {
		case b == esc:
			// The sequence is abandoned for a new one.
			out = append(out, f.held...)
			f.state, f.held = filterEscape, append(f.held[:0], b)
			return out
		case b == can || b == sub || len(f.held) >= maxHeldCSI:
			f.state = filterGround
			return append(append(out, f.held...), b)
		}
		f.held = append(f.held, b)
		if b >= 0x40 && b <= 0x7e {
			f.state = filterGround
			return append(out, filterSequence(f.held)...)
		}
		return out
	case filterPrefix:
		return f.prefix(out, b)
	case filterWhole:
		switch {
		case b == esc:
			f.state = filterWholeEscape
			return out
		case b == bel && f.str == ']':
			f.state = filterGround
			return append(out, filterOSC(f.held, []byte{bel})...)
		case b == can || b == sub || len(f.held) >= maxHeldString:
			f.state = filterPass
			out = append(out, f.held...)
			return f.step(out, b)
		}
		f.held = append(f.held, b)
		return out
	case filterWholeEscape:
		if b == '\\' {
			f.state = filterGround
			return append(out, filterOSC(f.held, []byte{esc, '\\'})...)
		}
		out = append(out, f.held...)
		f.state, f.held = filterEscape, append(f.held[:0], esc)
		return f.escape(out, b)
	case filterPass:
		switch {
		case b == esc:
			f.state, f.held = filterEscape, append(f.held[:0], b)
			return out
		case b == can || b == sub || (b == bel && f.str == ']'):
			f.state = filterGround
		}
		return append(out, b)
	case filterDrop:
		switch {
		case b == esc:
			f.state = filterDropEscape
		case b == can || b == sub || (b == bel && f.str == ']'):
			f.state = filterGround
		}
		return out
	case filterDropEscape:
		if b == '\\' {
			f.state = filterGround
			return out
		}
		f.state, f.held = filterEscape, append(f.held[:0], esc)
		return f.escape(out, b)
	}
	return out
}

// escape takes the byte after a held ESC.
func (f *QueryFilter) escape(out []byte, b byte) []byte {
	switch b {
	case '[':
		f.state, f.held = filterCSI, append(f.held, b)
	case ']', 'P', '_':
		f.state, f.str, f.held = filterPrefix, b, append(f.held, b)
	case 'Z':
		// DECID, which rex answers as it does DA1.
		f.state = filterGround
	case esc:
		out = append(out, esc)
	default:
		f.state = filterGround
		out = append(out, esc, b)
	}
	return out
}

// prefix takes a byte of a control string whose start does not yet say what
// is to become of it.
func (f *QueryFilter) prefix(out []byte, b byte) []byte {
	ends := b == esc || b == can || b == sub || (b == bel && f.str == ']')
	// The string's text so far, past its introducer.
	text := f.held[2:]
	pass := func() []byte {
		f.state = filterPass
		out = append(out, f.held...)
		return f.step(out, b)
	}
	switch f.str {
	case ']':
		if ends || len(text) > maxOSCNumber || (b != ';' && (b < '0' || b > '9')) {
			return pass()
		}
		f.held = append(f.held, b)
		if b != ';' {
			return out
		}
		switch string(text) {
		case "4", "21", "5522", "7501":
			f.state = filterWhole
		default:
			f.state = filterPass
			return append(out, f.held...)
		}
		return out
	case 'P':
		// DECRQSS (DCS $ q) and XTGETTCAP (DCS + q).
		if len(text) == 0 && (b == '$' || b == '+') {
			f.held = append(f.held, b)
			return out
		}
		if len(text) == 1 && b == 'q' {
			f.state = filterDrop
			return out
		}
		return pass()
	default:
		// A kitty graphics command, whose control data ends at the first ';'.
		if len(text) == 0 {
			if b != 'G' {
				return pass()
			}
			f.held = append(f.held, b)
			return out
		}
		if !ends && b != ';' {
			if len(f.held) >= maxHeldString {
				return pass()
			}
			f.held = append(f.held, b)
			return out
		}
		control, query := quietGraphics(string(text[1:]))
		if query {
			f.state = filterDrop
			return f.step(out, b)
		}
		f.state = filterPass
		out = append(append(out, f.held[:3]...), control...)
		return f.step(out, b)
	}
}

// quietGraphics is a kitty graphics command's control data with responses
// turned off, and whether the command is a query, which has nothing but its
// response.
func quietGraphics(control string) (string, bool) {
	keys := []string{}
	for _, key := range strings.Split(control, ",") {
		switch {
		case key == "a=q":
			return "", true
		case key == "" || strings.HasPrefix(key, "q="):
			continue
		}
		keys = append(keys, key)
	}
	return strings.Join(append(keys, "q=2"), ","), false
}

// filterSequence is a whole CSI sequence, ESC [ included, as a client is to
// see it: nothing for a query rex answered.
func filterSequence(sequence []byte) []byte {
	final := sequence[len(sequence)-1]
	// A terminal carries out a control byte inside a sequence and reads on.
	params := string(bytes.Map(func(r rune) rune {
		if r < 0x20 {
			return -1
		}
		return r
	}, sequence[2:len(sequence)-1]))
	drop := false
	switch final {
	case 'c': // DA1, DA2, DA3.
		drop = slices.Contains([]string{"", "0", ">", ">0", "=", "=0"}, params)
	case 'n': // Device status reports, and the color scheme.
		drop = slices.Contains([]string{"5", "6", "?6", "?996"}, params)
	case 'p': // DECRQM.
		drop = strings.HasSuffix(params, "$")
	case 'q': // XTVERSION.
		drop = params == ">" || params == ">0"
	case 'u': // The kitty keyboard flags.
		drop = params == "?"
	case 't': // The size in pixels, a cell's, and the size in cells.
		first, _, _ := strings.Cut(params, ";")
		drop = slices.Contains([]string{"14", "16", "18", "19"}, first)
	case 'h', 'l': // In-band size reports.
		modes, private := strings.CutPrefix(params, "?")
		if !private {
			return sequence
		}
		all := strings.Split(modes, ";")
		kept := slices.DeleteFunc(slices.Clone(all), func(mode string) bool { return mode == "2048" })
		switch len(kept) {
		case len(all):
			return sequence
		case 0:
			return nil
		}
		return []byte("\x1b[?" + strings.Join(kept, ";") + string(final))
	}
	if drop {
		return nil
	}
	return sequence
}

// filterOSC is a whole OSC sequence of a kind rex answers queries of, without
// the queries in it. held is the sequence without its terminator.
func filterOSC(held, terminator []byte) []byte {
	whole := append(append([]byte(nil), held...), terminator...)
	number, rest, found := strings.Cut(string(held[2:]), ";")
	if !found {
		return whole
	}
	var kept []string
	switch number {
	case "4": // Index and color pairs; a query has ? for its color.
		parts := strings.Split(rest, ";")
		for i := 0; i+1 < len(parts); i += 2 {
			if parts[i+1] != "?" {
				kept = append(kept, parts[i], parts[i+1])
			}
		}
		if len(kept) == len(parts) {
			return whole
		}
	case "21": // key=value pairs; a query has ? for its value.
		parts := strings.Split(rest, ";")
		for _, part := range parts {
			if !strings.HasSuffix(part, "=?") {
				kept = append(kept, part)
			}
		}
		if len(kept) == len(parts) {
			return whole
		}
	case "5522": // The clipboard, which rex refuses to read.
		if !strings.HasPrefix(rest, "type=read") {
			return whole
		}
	case "7501": // Program status; ? asks whether it is understood.
		if !strings.HasPrefix(rest, "?") {
			return whole
		}
	}
	if len(kept) == 0 {
		return nil
	}
	return append([]byte("\x1b]"+number+";"+strings.Join(kept, ";")), terminator...)
}
