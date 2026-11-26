package poolagent

import "fmt"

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
// §1): why the pool takes no new boxes when the disk is nearly full, empty
// when it is not, and the `disk` condition the status report carries. A disk
// it could not measure is not called full: an unmeasured pool schedules, and
// its condition says the disk is unknown.
//
// boxesOnDisk is a pool whose boxes' trees are on this disk, a Docker pool's,
// where freeing space in its boxes frees it. A machine pool's boxes are on
// its driver, and this disk is the pool machine's own (ADR 26-11-26-003 §5).
func diskCondition(usage FilesystemUsage, measured, boxesOnDisk bool) (reason string, condition map[string]any) {
	if !measured {
		return "", map[string]any{"status": "unknown"}
	}
	threshold := lowDiskThresholdBytes(usage.TotalBytes)
	condition = map[string]any{
		"status":         "ok",
		"freeBytes":      usage.FreeBytes,
		"totalBytes":     usage.TotalBytes,
		"thresholdBytes": threshold,
	}
	if usage.FreeBytes >= threshold {
		return "", condition
	}
	whose := "the pool's disk"
	if !boxesOnDisk {
		whose = "the pool machine's own disk (its Git cache, origins and box records)"
	}
	reason = fmt.Sprintf("%s is nearly full: %s free of %s, under the %s threshold; it takes no new boxes until space is freed",
		whose, formatDiskBytes(usage.FreeBytes), formatDiskBytes(usage.TotalBytes), formatDiskBytes(threshold))
	condition["status"] = "low"
	condition["message"] = reason
	return reason, condition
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
