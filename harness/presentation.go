package harness

import (
	"errors"
	"fmt"
	"regexp"

	"github.com/discobox-ai/discobox/pkg/harnesscapture"
)

// Presentation is how a harness is shown to a person choosing one: what a
// client draws a harness picker from, with nothing else to look it up in
// (ADR 26-11-19-641 §1). The bundle declares it beside the harness's name, a
// config snapshots it with the rest of the manifest, and the API returns it
// on the config. Every field is optional; a client falls back to the config's
// name and a generic mark.
//
// It is data from whoever wrote the bundle, so it is validated as data: text
// is plain and bounded, the icon is path data alone (ValidateIconPath), the
// color a hex triplet and the homepage an HTTPS link. A client still treats
// all of it as untrusted text.
type Presentation struct {
	// Description says what the harness is, worded for a person picking one.
	Description string `json:"description,omitempty"`
	// Vendor is who makes the CLI.
	Vendor string `json:"vendor,omitempty"`
	// Icon is the harness's mark as SVG path data in a 24×24 view box, filled
	// with the client's currentColor. Path data only: no markup, no URL.
	Icon string `json:"icon,omitempty"`
	// AccentColor is the mark's brand color, "#RRGGBB". None means the
	// client's text color.
	AccentColor string `json:"accentColor,omitempty"`
	// Homepage is where to read about the harness, an absolute HTTPS link.
	Homepage string `json:"homepage,omitempty"`
}

const (
	// MaxDescriptionLength and MaxVendorLength bound the plain-text fields, in
	// characters.
	MaxDescriptionLength = 300
	MaxVendorLength      = 100
	// MaxIconBytes and MaxIconNumbers bound an icon's path data: its size, and
	// its complexity as the coordinates and parameters it carries. A brand
	// mark drawn for 20–40px fits well inside both.
	MaxIconBytes   = 16 << 10
	MaxIconNumbers = 4096
)

var accentColorPattern = regexp.MustCompile(`^#[0-9A-Fa-f]{6}$`)

// ValidatePresentation reports whether every declared field is within its
// format. Named for what it validates: it is promoted onto every type that
// embeds a Presentation, and is no validation of the rest of it.
func (p Presentation) ValidatePresentation() error {
	if err := harnesscapture.ValidatePlainText(p.Description, MaxDescriptionLength); err != nil {
		return fmt.Errorf("description: %w", err)
	}
	if err := harnesscapture.ValidatePlainText(p.Vendor, MaxVendorLength); err != nil {
		return fmt.Errorf("vendor: %w", err)
	}
	if p.Icon != "" {
		if err := ValidateIconPath(p.Icon); err != nil {
			return fmt.Errorf("icon: %w", err)
		}
	}
	if p.AccentColor != "" && !accentColorPattern.MatchString(p.AccentColor) {
		return fmt.Errorf("accentColor %q must be a six-digit hex color such as #D97757", p.AccentColor)
	}
	if p.Homepage != "" {
		if err := harnesscapture.ValidatePublicURL(p.Homepage); err != nil {
			return fmt.Errorf("homepage: %w", err)
		}
	}
	return nil
}

// ValidateIconPath reports whether d is SVG path data and nothing else
// (SVG 1.1 §8.3.9's grammar), within MaxIconBytes and MaxIconNumbers. A
// client sets it as a path's d attribute in an SVG of its own, so nothing
// here can be markup, a style, a URL or script: the only characters the
// grammar has are command letters, numbers, signs, points, exponents,
// commas and whitespace.
func ValidateIconPath(d string) error {
	if len(d) > MaxIconBytes {
		return fmt.Errorf("path data is %d bytes, more than %d", len(d), MaxIconBytes)
	}
	p := pathParser{s: d}
	return p.parse()
}

// pathParser walks SVG path data: a moveto, then any sequence of commands,
// each followed by its parameter groups. An implicit repeat of a command's
// parameters is allowed, as SVG allows it (after a moveto, as a lineto).
type pathParser struct {
	s       string
	i       int
	numbers int
}

// pathArity is each command's parameter count; arcs are read apart, for
// their flags.
var pathArity = map[byte]int{
	'M': 2, 'L': 2, 'T': 2,
	'H': 1, 'V': 1,
	'C': 6, 'S': 4, 'Q': 4,
	'A': 7,
	'Z': 0,
}

func (p *pathParser) parse() error {
	p.skipSpace()
	if p.i == len(p.s) {
		return errors.New("path data is empty")
	}
	first := true
	for {
		p.skipSpace()
		if p.i == len(p.s) {
			return nil
		}
		c := p.s[p.i]
		upper := c &^ 0x20
		arity, ok := pathArity[upper]
		if !ok {
			return fmt.Errorf("unexpected %q at offset %d: path data holds only commands and numbers", rune(c), p.i)
		}
		if first && upper != 'M' {
			return errors.New("path data must start with a moveto (M or m)")
		}
		first = false
		p.i++
		if arity == 0 {
			continue
		}
		// At least one parameter group, then as many more as follow.
		for group := 0; ; group++ {
			p.skipSeparator()
			if group > 0 && !p.atNumber() {
				break
			}
			for k := 0; k < arity; k++ {
				if k > 0 {
					p.skipSeparator()
				}
				if upper == 'A' && (k == 3 || k == 4) {
					if err := p.flag(); err != nil {
						return err
					}
					continue
				}
				if err := p.number(); err != nil {
					return err
				}
			}
		}
	}
}

func (p *pathParser) skipSpace() {
	for p.i < len(p.s) && isPathSpace(p.s[p.i]) {
		p.i++
	}
}

func (p *pathParser) skipSeparator() {
	p.skipSpace()
	if p.i < len(p.s) && p.s[p.i] == ',' {
		p.i++
		p.skipSpace()
	}
}

func isPathSpace(c byte) bool { return c == ' ' || c == '\t' || c == '\n' || c == '\r' || c == '\f' }

func (p *pathParser) atNumber() bool {
	if p.i >= len(p.s) {
		return false
	}
	c := p.s[p.i]
	return c == '+' || c == '-' || c == '.' || (c >= '0' && c <= '9')
}

func (p *pathParser) count() error {
	p.numbers++
	if p.numbers > MaxIconNumbers {
		return fmt.Errorf("path data has more than %d numbers", MaxIconNumbers)
	}
	return nil
}

// flag reads an arc flag: a single 0 or 1, which may run straight into the
// next number ("a1 1 0 01.5.5").
func (p *pathParser) flag() error {
	if p.i < len(p.s) && (p.s[p.i] == '0' || p.s[p.i] == '1') {
		p.i++
		return p.count()
	}
	return fmt.Errorf("expected an arc flag (0 or 1) at offset %d", p.i)
}

// number reads one number: sign, digits with at most one point, and an
// optional exponent.
func (p *pathParser) number() error {
	start := p.i
	if p.i < len(p.s) && (p.s[p.i] == '+' || p.s[p.i] == '-') {
		p.i++
	}
	digits := 0
	for p.i < len(p.s) && p.s[p.i] >= '0' && p.s[p.i] <= '9' {
		p.i++
		digits++
	}
	if p.i < len(p.s) && p.s[p.i] == '.' {
		p.i++
		for p.i < len(p.s) && p.s[p.i] >= '0' && p.s[p.i] <= '9' {
			p.i++
			digits++
		}
	}
	if digits == 0 {
		return fmt.Errorf("expected a number at offset %d", start)
	}
	if p.i < len(p.s) && (p.s[p.i] == 'e' || p.s[p.i] == 'E') {
		p.i++
		if p.i < len(p.s) && (p.s[p.i] == '+' || p.s[p.i] == '-') {
			p.i++
		}
		exp := 0
		for p.i < len(p.s) && p.s[p.i] >= '0' && p.s[p.i] <= '9' {
			p.i++
			exp++
		}
		if exp == 0 {
			return fmt.Errorf("expected an exponent at offset %d", p.i)
		}
	}
	return p.count()
}
