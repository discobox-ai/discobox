package upgrade

import (
	"encoding/json"
	"fmt"
	"os"
)

const loginFile = "~/.codex/auth.json"

var loginCheck = check{
	setupName:  "A fake Codex login written in the box can be read back",
	verifyName: "The Codex login written before the upgrade is unchanged",
	about:      "box",
	needsBox:   true,
	setup: func(b *box) error {
		// The logins that the harness migration test uses too.
		data, err := os.ReadFile("../../harness-migration/homes.json")
		if err != nil {
			return err
		}
		var homes map[string]struct {
			Login    string
			Document json.RawMessage
		}
		if err := json.Unmarshal(data, &homes); err != nil {
			return err
		}
		home := homes[harness]
		if "~/"+home.Login != loginFile {
			return fmt.Errorf("homes.json has Codex's login at %q, want %q", home.Login, loginFile)
		}
		return b.write(loginFile, string(home.Document))
	},
	verify: func(b *box) error { return b.unchanged(loginFile) },
}
