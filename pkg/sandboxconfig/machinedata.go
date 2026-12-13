package sandboxconfig

import (
	"net/url"
	"path"
	"strings"
)

// MachineDataWiredFile is where a machine's sandbox agent records, on the
// machine's own data volume, that it keeps the sandbox's data there this
// start: its declared volumes and its sources, wired from the volume. It holds
// one line, the sandbox's ID and the token of this start (MachineWiredFile),
// and whether the working root is durable too (MachineDataWiredLine).
// The agent reads it at a later boot (it says an older agent's unrecorded
// layouts may be there). A pool from before disco-vm dropped data volumes
// gave a machine a new root, which keeps the volume and nothing else, only
// when it read this naming the start the machine is on; a pool since gives
// none, and reads nothing of it. A Linux guest's path.
const MachineDataWiredFile = "/.discobox/data/.discobox-wired"

// MachineWorkingRootWired is the line's third field when the start also kept
// the sandbox's working root durable: on the volume, or under a source or a
// declared volume that is. Only a line with it says all of the sandbox's data
// is on the volume: an agent from before it left a working root with no
// source on the machine's root, which a new root replaces (ADR 26-11-14-302
// §4).
const MachineWorkingRootWired = "working-root"

// MachineDataWiredLine is MachineDataWiredFile's line for sandboxID and the
// token of a start, without its newline; workingRoot adds
// MachineWorkingRootWired. An older pool took the machine's data as kept on
// its volume only when the line it read was exactly this with workingRoot
// set.
func MachineDataWiredLine(sandboxID, token string, workingRoot bool) string {
	line := sandboxID + " " + token
	if workingRoot {
		line += " " + MachineWorkingRootWired
	}
	return line
}

// MachineWiredFile is where the agent keeps the token of this start, a
// random one it makes once its machine wiring has run, mounted or not: from
// its data and cache roots, whatever backs them, its driver's volumes or
// directories on its own disk -- or, at an agent's start on roots on the
// disk, nothing (only what keeps it from running twice in one start). /run
// is a new tmpfs at every start, of a container's guest as of a VM's, so a
// start whose wiring has not run has none.
// Only MachineDataWiredFile, written where the data root is a data volume,
// says the data is kept on a volume; roots on the disk write no line there,
// and a line on the volume naming another token names a start that is over.
// A Linux guest's path.
const MachineWiredFile = "/run/discobox/machine-wired"

// DataLayoutsDir, at a sandbox's data root, holds the records of how each
// path mounted from its data and cache roots was mounted, named by the path's
// escaped target. A container's data root and a machine's have it alike, so a
// container's tree restored onto a machine carries its records with it.
const DataLayoutsDir = ".layouts"

// LayoutBind is a layout record's content for a path bound from its
// directory on the root, as the agent writes it: the one layout a machine's
// source is ever mounted with.
const LayoutBind = "bind\n"

// MachineSourceDir is where a machine's data root keeps the source whose
// target is target, relative to the root: at the target's own path, as the
// root keeps a declared data path. The agent binds the target from it, and the
// pool places an imported source's tree there.
func MachineSourceDir(target string) string {
	return strings.TrimPrefix(path.Clean("/"+target), "/")
}

// MachineSourceRecord is the record, relative to a machine's data root, that
// says the source whose target is target was moved into its directory there
// (MachineSourceDir) and is bound from it. It sits beside the declared
// volumes' layouts and apart from them, since a source's target may be a
// declared path too. With it written, the agent's wiring moves nothing from
// the machine's target into the directory: the pool writes it for a source it
// places, so the placed tree is what the target shows.
func MachineSourceRecord(target string) string {
	return path.Join(DataLayoutsDir, url.PathEscape("source:"+path.Clean(target)))
}
