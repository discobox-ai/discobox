package upgrade

import (
	"errors"
	"fmt"
	"slices"
	"strings"
)

const (
	settingsFile = "~/.codex/config.toml"
	settingsLine = `upgrade_marker = "upgrade-marker-settings"`
)

var settingsCheck = check{
	setupName:  "A setting added to the box's Codex settings can be read back",
	verifyName: "The Codex setting added before the upgrade is still there",
	about:      "box",
	needsBox:   true,
	setup: func(b *box) error {
		old, err := b.read(settingsFile)
		if err != nil && !errors.Is(err, errMissing) {
			return err
		}
		// First in the file, since a line after a [table] would belong to it.
		if _, err := b.exec(settingsLine+"\n"+old, inHome+`mkdir -p "$(dirname "$f")" && cat > "$f"`, settingsFile); err != nil {
			return err
		}
		return hasSetting(b)
	},
	verify: hasSetting,
}

// hasSetting looks for the setting's line alone: Codex writes settings of its
// own to the same file.
func hasSetting(b *box) error {
	got, err := b.read(settingsFile)
	if errors.Is(err, errMissing) {
		return fmt.Errorf("%s is missing, want one with the line %q", settingsFile, settingsLine)
	}
	if err != nil {
		return err
	}
	if !slices.Contains(strings.Split(got, "\n"), settingsLine) {
		return fmt.Errorf("%s = %q, want the line %q in it", settingsFile, got, settingsLine)
	}
	return nil
}
