package hostmemory

import (
	"bufio"
	"bytes"
	"fmt"
	"strconv"
	"strings"
)

// The judges are kept apart from the probes, and build on every OS, so each
// OS's rule is tested wherever the tests run. Each reads its OS by that OS's
// own measure (ADR 26-12-02-595 §1); swap in use is named in the reason but
// never makes a reading critical by itself, since a healthy machine keeps
// cold pages in swap.

const (
	// criticalAvailablePercent is the share of memory left at or under which
	// Linux and Windows are critical.
	criticalAvailablePercent = 5
	// criticalStallPercent is the share of the last 10 s in which every
	// task on Linux waited on memory (PSI's full avg10), at or over which it
	// is critical.
	criticalStallPercent = 10
	// darwinPressureCritical is kern.memorystatus_vm_pressure_level's
	// critical: Activity Monitor's red. 1 is normal and 2 a warning.
	darwinPressureCritical = 4
)

// judgeLinux reads /proc/meminfo and /proc/pressure/memory. psi is nil on a
// kernel without PSI, which is judged by available memory alone.
func judgeLinux(meminfo, psi []byte) (Verdict, bool) {
	fields := meminfoFields(meminfo)
	total, hasTotal := fields["MemTotal"]
	available, hasAvailable := fields["MemAvailable"]
	if !hasTotal || !hasAvailable || total == 0 {
		return Verdict{}, false
	}
	stall, stallKnown := psiFullAvg10(psi)
	verdict := Verdict{
		Critical: atMostPercent(available, total, criticalAvailablePercent) ||
			(stallKnown && stall >= criticalStallPercent),
	}
	reason := []string{fmt.Sprintf("%s of %s available", bytesText(available), bytesText(total))}
	if stallKnown && stall >= criticalStallPercent {
		reason = append(reason, fmt.Sprintf("tasks stalled on memory %.0f%% of the last 10 s", stall))
	}
	if swapTotal, swapFree := fields["SwapTotal"], fields["SwapFree"]; swapTotal > swapFree {
		reason = append(reason, "swap "+bytesText(swapTotal-swapFree)+" used")
	}
	verdict.Reason = strings.Join(reason, ReasonSeparator)
	return verdict, true
}

// meminfoFields is /proc/meminfo's figures in bytes, by name. Every figure
// it reads is in kB.
func meminfoFields(meminfo []byte) map[string]uint64 {
	fields := map[string]uint64{}
	scanner := bufio.NewScanner(bytes.NewReader(meminfo))
	for scanner.Scan() {
		name, rest, ok := strings.Cut(scanner.Text(), ":")
		if !ok {
			continue
		}
		value := strings.Fields(rest)
		if len(value) == 0 {
			continue
		}
		n, err := strconv.ParseUint(value[0], 10, 64)
		if err != nil {
			continue
		}
		if len(value) > 1 && value[1] == "kB" {
			n *= kib
		}
		fields[name] = n
	}
	return fields
}

// psiFullAvg10 is the full line's avg10 of /proc/pressure/memory:
//
//	some avg10=0.00 avg60=0.00 avg300=0.00 total=0
//	full avg10=0.00 avg60=0.00 avg300=0.00 total=0
func psiFullAvg10(psi []byte) (float64, bool) {
	scanner := bufio.NewScanner(bytes.NewReader(psi))
	for scanner.Scan() {
		fields := strings.Fields(scanner.Text())
		if len(fields) == 0 || fields[0] != "full" {
			continue
		}
		for _, field := range fields[1:] {
			if value, ok := strings.CutPrefix(field, "avg10="); ok {
				avg, err := strconv.ParseFloat(value, 64)
				return avg, err == nil
			}
		}
	}
	return 0, false
}

// judgeDarwin reads the kernel's memory pressure level. macOS has no figure
// that means "available" (its compressor and file cache are counted
// elsewhere), and its pressure level is what the OS itself acts on.
func judgeDarwin(level uint32, swapUsed uint64) Verdict {
	verdict := Verdict{Critical: level >= darwinPressureCritical}
	reason := []string{"macOS reports " + darwinPressureWord(level) + " memory pressure"}
	if swapUsed > 0 {
		reason = append(reason, "swap "+bytesText(swapUsed)+" used")
	}
	verdict.Reason = strings.Join(reason, ReasonSeparator)
	return verdict
}

func darwinPressureWord(level uint32) string {
	switch {
	case level >= darwinPressureCritical:
		return "critical"
	case level >= 2:
		return "elevated"
	}
	return "normal"
}

// judgeWindows reads GlobalMemoryStatusEx: physical memory available, and
// commit available against the commit limit (its page file figures). A
// machine out of commit fails allocations however much physical memory is
// free.
func judgeWindows(availablePhys, totalPhys, availableCommit, commitLimit uint64) (Verdict, bool) {
	if totalPhys == 0 {
		return Verdict{}, false
	}
	verdict := Verdict{
		Critical: atMostPercent(availablePhys, totalPhys, criticalAvailablePercent) ||
			(commitLimit > 0 && atMostPercent(availableCommit, commitLimit, criticalAvailablePercent)),
	}
	reason := []string{fmt.Sprintf("%s of %s available", bytesText(availablePhys), bytesText(totalPhys))}
	if commitLimit > availableCommit {
		reason = append(reason, fmt.Sprintf("commit %s of %s in use", bytesText(commitLimit-availableCommit), bytesText(commitLimit)))
	}
	verdict.Reason = strings.Join(reason, ReasonSeparator)
	return verdict, true
}
