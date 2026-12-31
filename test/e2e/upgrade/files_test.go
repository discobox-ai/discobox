package upgrade

import "errors"

const (
	homeFile      = "~/upgrade-marker.txt"
	workspaceFile = "/workspace/upgrade-marker.txt"
)

var filesCheck = check{
	setupName:  "A file written in the box's home and workspace can be read back",
	verifyName: "A file written before the upgrade is still there with the same content",
	about:      "box",
	needsBox:   true,
	setup: func(b *box) error {
		return errors.Join(b.write(homeFile, "upgrade-marker-home"), b.write(workspaceFile, "upgrade-marker-workspace"))
	},
	verify: func(b *box) error {
		return errors.Join(b.unchanged(homeFile), b.unchanged(workspaceFile))
	},
}
