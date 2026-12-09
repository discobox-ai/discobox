package usage

import (
	"math"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/discobox-ai/discobox/pkg/modelusage"
)

// planHeaderPrefix begins the headers a subscription login's responses carry
// its plan's utilization in, one set per window:
// anthropic-ratelimit-unified-<window>-utilization, -reset and -status.
const planHeaderPrefix = "anthropic-ratelimit-unified-"

// PlanWindows reads a response's plan windows from its headers (§8), sorted by
// name; none for a response that carried none. A window is named by what its
// headers say, so a window the provider adds is read without a change here.
func PlanWindows(header http.Header) []modelusage.PlanWindow {
	var windows []modelusage.PlanWindow
	for key := range header {
		lower := strings.ToLower(key)
		name, ok := strings.CutPrefix(lower, planHeaderPrefix)
		if !ok {
			continue
		}
		name, ok = strings.CutSuffix(name, "-utilization")
		if !ok || name == "" {
			continue
		}
		// A utilization is a finite fraction: NaN, an infinity or a negative
		// figure is no reading, and NaN or an infinity cannot be stored.
		utilization, err := strconv.ParseFloat(strings.TrimSpace(header.Get(key)), 64)
		if err != nil || math.IsNaN(utilization) || math.IsInf(utilization, 0) || utilization < 0 {
			continue
		}
		window := modelusage.PlanWindow{Name: name, Utilization: utilization}
		if reset, err := strconv.ParseInt(strings.TrimSpace(header.Get(planHeaderPrefix+name+"-reset")), 10, 64); err == nil && reset > 0 {
			window.ResetsAt = time.Unix(reset, 0).UTC()
		}
		window.Status = strings.TrimSpace(header.Get(planHeaderPrefix + name + "-status"))
		windows = append(windows, window)
	}
	slices.SortFunc(windows, func(a, b modelusage.PlanWindow) int { return strings.Compare(a.Name, b.Name) })
	return windows
}
