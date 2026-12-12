// Package boxcgroup reads where a box is in the cgroup tree, and the memory
// where it runs: what resources, oomwatch and workload each need to know about
// the box itself, read the one way.
package boxcgroup

import (
	"errors"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
)

// SystemdContainerFile is where systemd, as PID 1, records the container
// manager it detected; it is absent outside a container.
const SystemdContainerFile = "/run/systemd/container"

// IsMachine reports whether the box is a whole machine: cgroupRoot is the
// root of a cgroup v2 hierarchy rather than a cgroup of its own — only a
// non-root cgroup has cgroup.type, whatever namespace it is seen from — and
// systemd saw no container. Both are the kernel's and init's to say, read
// rather than declared. A container sees the host's /proc/stat and
// /proc/meminfo as its own, so anything short of both is taken for one: a
// cgroup v1 mount, or none, has no cgroup.controllers, and a container
// sharing its host's cgroup namespace sees the root but has the file.
func IsMachine(cgroupRoot, containerFile string) bool {
	if _, err := os.Stat(filepath.Join(cgroupRoot, "cgroup.controllers")); err != nil {
		return false
	}
	if _, err := os.Stat(filepath.Join(cgroupRoot, "cgroup.type")); !errors.Is(err, fs.ErrNotExist) {
		return false
	}
	_, err := os.Stat(containerFile)
	return errors.Is(err, fs.ErrNotExist)
}

// BoxCgroupRoot is the box's root in the cgroup tree as mounted at
// cgroupRoot: the group of the box's init (PID 1), above its own init.scope.
// In a box with a cgroup namespace of its own that is the mount's root; one
// that shares its host's sees the host's whole tree, and its own groups are
// under its init's.
func BoxCgroupRoot(cgroupRoot, procRoot string) string {
	data, err := os.ReadFile(filepath.Join(procRoot, "1", "cgroup"))
	if err != nil {
		return cgroupRoot
	}
	for _, line := range strings.Split(string(data), "\n") {
		group, ok := strings.CutPrefix(line, "0::")
		if !ok {
			continue
		}
		group = path.Clean("/" + strings.TrimSpace(group))
		if path.Base(group) == "init.scope" {
			group = path.Dir(group)
		}
		return filepath.Join(cgroupRoot, filepath.FromSlash(group))
	}
	return cgroupRoot
}

// MemTotalBytes is the memory where the box runs, /proc/meminfo's MemTotal.
func MemTotalBytes(procRoot string) int64 {
	data, err := os.ReadFile(filepath.Join(procRoot, "meminfo"))
	if err != nil {
		return 0
	}
	for _, line := range strings.Split(string(data), "\n") {
		value, ok := strings.CutPrefix(line, "MemTotal:")
		if !ok {
			continue
		}
		fields := strings.Fields(value)
		if len(fields) == 0 {
			return 0
		}
		kib, err := strconv.ParseInt(fields[0], 10, 64)
		if err != nil {
			return 0
		}
		return kib * 1024
	}
	return 0
}
