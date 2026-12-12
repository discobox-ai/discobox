//go:build !darwin

package resources

import (
	"os"

	"github.com/discobox-ai/discobox/sandbox-agent/boxcgroup"
)

// NewSampler is Linux's: this container's cgroup, or this machine, and /proc. Windows has no
// sandbox of its own yet, and finding neither there reports nothing.
func NewSampler() Sampler {
	return Procfs{ProcRoot: "/proc", CgroupRoot: "/sys/fs/cgroup", ContainerFile: boxcgroup.SystemdContainerFile, PageSize: os.Getpagesize()}
}
