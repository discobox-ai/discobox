// Package bytesize reads a size in bytes the way `docker run --memory` takes
// one, for the CLI's size flags and the console's size fields alike, so a
// size typed in either means the same thing.
package bytesize

import (
	"fmt"
	"math"
	"regexp"
	"strconv"
	"strings"
)

var pattern = regexp.MustCompile(`^(\d+(?:\.\d+)?)\s*([kmgt]?)(?:i?b)?$`)

var units = map[string]float64{"": 1, "k": 1 << 10, "m": 1 << 20, "g": 1 << 30, "t": 1 << 40}

// Parse reads a count with an optional unit: "512m", "8g", "8GiB", "1.5t".
// The units are binary whichever way they are spelled ("8g", "8gb" and
// "8gib" are all 8 GiB) because a memory size is, and a second meaning for
// "gb" would make the same field mean two sizes. A bare number is bytes.
func Parse(text string) (int64, error) {
	text = strings.TrimSpace(text)
	m := pattern.FindStringSubmatch(strings.ToLower(text))
	if m == nil {
		return 0, fmt.Errorf("%q is not a size: try 512m, 8g or 8GiB", text)
	}
	n, err := strconv.ParseFloat(m[1], 64)
	if err != nil {
		return 0, fmt.Errorf("%q is not a size: try 512m, 8g or 8GiB", text)
	}
	bytes := n * units[m[2]]
	if bytes != math.Trunc(bytes) {
		return 0, fmt.Errorf("%q is not a whole number of bytes", text)
	}
	if bytes >= math.MaxInt64 {
		return 0, fmt.Errorf("%q is too large", text)
	}
	return int64(bytes), nil
}
