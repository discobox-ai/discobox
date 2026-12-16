package cli

import (
	"strconv"

	"github.com/discobox-ai/discobox/cli/internal/bytesize"
)

// byteSizeFlag is a flag holding a size in bytes, written the way
// `docker run --memory` takes one (bytesize.Parse). A bare number is bytes,
// which is what the flag took before it took units.
type byteSizeFlag struct {
	bytes int64
}

// Set reads the size the way the console's size fields do (bytesize.Parse).
func (f *byteSizeFlag) Set(text string) error {
	bytes, err := bytesize.Parse(text)
	if err != nil {
		return err
	}
	f.bytes = bytes
	return nil
}

// String is empty for zero, so help prints no default: what zero means is
// said in each flag's usage.
func (f *byteSizeFlag) String() string {
	if f.bytes == 0 {
		return ""
	}
	return strconv.FormatInt(f.bytes, 10)
}

func (f *byteSizeFlag) Type() string { return "size" }
