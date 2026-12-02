package poolagent

import (
	"fmt"

	"github.com/discobox-ai/discobox/pkg/poolhealth"
)

// lowDiskFloorBytes and lowDiskPercent set when a pool's disk is nearly full:
// free space under the smaller of the two. The floor alone would flag a small
// disk that is mostly free; the percentage alone would leave a large disk
// placing boxes until a few hundred megabytes remained.
const (
	lowDiskFloorBytes int64 = 5 << 30
	lowDiskPercent    int64 = 5
)

// lowDiskThresholdBytes is the free space under which a filesystem of total
// bytes is nearly full.
func lowDiskThresholdBytes(total int64) int64 {
	return min(lowDiskFloorBytes, total/100*lowDiskPercent)
}

// diskCondition reads the pool's disk as statfs found it (ADR 26-11-26-003
// §1): the `disk` health condition, low when the disk is nearly full and
// unknown when it could not be measured, and the figures behind it for the
// report's display conditions. A disk not measured does not hold the pool.
// Since is left to the reporter, which knows when the status last changed.
//
// boxesOnDisk is a pool whose boxes' trees are on this disk, a Docker pool's,
// where freeing space in its boxes frees it. A machine pool's boxes are on
// its driver, and this disk is the pool machine's own (ADR 26-11-26-003 §5).
func diskCondition(usage FilesystemUsage, measured, boxesOnDisk bool) (poolhealth.Condition, map[string]any) {
	if !measured {
		return poolhealth.Condition{Type: poolhealth.TypeDisk, Status: poolhealth.StatusUnknown}, nil
	}
	threshold := lowDiskThresholdBytes(usage.TotalBytes)
	figures := map[string]any{
		"freeBytes":      usage.FreeBytes,
		"totalBytes":     usage.TotalBytes,
		"thresholdBytes": threshold,
	}
	if usage.FreeBytes >= threshold {
		return poolhealth.Condition{Type: poolhealth.TypeDisk, Status: poolhealth.StatusOK}, figures
	}
	whose := "the pool's disk"
	if !boxesOnDisk {
		whose = "the pool machine's own disk (its Git cache, origins and box records)"
	}
	return poolhealth.Condition{
		Type:   poolhealth.TypeDisk,
		Status: poolhealth.StatusLow,
		Message: fmt.Sprintf("%s is nearly full: %s free of %s, under the %s threshold; it takes no new boxes until space is freed",
			whose, formatDiskBytes(usage.FreeBytes), formatDiskBytes(usage.TotalBytes), formatDiskBytes(threshold)),
	}, figures
}

// formatDiskBytes is a byte count in binary units, to one decimal place.
func formatDiskBytes(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	value, suffix := float64(n), ""
	for _, s := range []string{"KiB", "MiB", "GiB", "TiB", "PiB"} {
		value /= unit
		suffix = s
		if value < unit {
			break
		}
	}
	return fmt.Sprintf("%.1f %s", value, suffix)
}
