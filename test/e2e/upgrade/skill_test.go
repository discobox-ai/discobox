package upgrade

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
)

const (
	skillName   = "upgrade-marker"
	skillScript = "#!/bin/sh\necho upgrade-marker-skill\n"
	skillPrints = "upgrade-marker-skill\n"
	skillText   = "---\nname: " + skillName + "\ndescription: The skill of the upgrade test.\n---\n\nRun print.sh.\n"
)

// skillFolders are where a box has its skills, for the agents that read them.
var skillFolders = []string{"~/.claude/skills/", "~/.agents/skills/"}

var skillCheck = check{
	setupName:  "The skill the box was made with is installed and its script runs",
	verifyName: "The skill installed before the upgrade is unchanged and its script still runs",
	about:      "box",
	needsBox:   true,
	setup: func(b *box) error {
		for _, folder := range skillFolders {
			b.files[folder+skillName+"/SKILL.md"] = skillText
			b.files[folder+skillName+"/print.sh"] = skillScript
		}
		return hasSkill(b)
	},
	verify: hasSkill,
}

func hasSkill(b *box) error {
	var problems []error
	for _, folder := range skillFolders {
		script := folder + skillName + "/print.sh"
		if err := errors.Join(b.unchanged(folder+skillName+"/SKILL.md"), b.unchanged(script)); err != nil {
			problems = append(problems, err)
			continue
		}
		got, err := b.exec("", inHome+`"$f"`, script)
		if err == nil && got != skillPrints {
			err = fmt.Errorf("%s printed %q, want %q", script, got, skillPrints)
		}
		problems = append(problems, err)
	}
	return errors.Join(problems...)
}

// writeSkill writes the skill in a directory for the box of that name and
// returns the directory, for `--skills`.
func writeSkill(box string) (string, error) {
	dir := filepath.Join(suite.dir, "skills", box)
	folder := filepath.Join(dir, skillName)
	if err := os.MkdirAll(folder, 0o750); err != nil {
		return "", err
	}
	return dir, errors.Join(
		os.WriteFile(filepath.Join(folder, "SKILL.md"), []byte(skillText), 0o600),
		os.WriteFile(filepath.Join(folder, "print.sh"), []byte(skillScript), 0o700), //nolint:gosec // The box runs it.
	)
}
