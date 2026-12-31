package upgrade

import (
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/discobox-ai/discobox/pkg/provisionspec"
)

// toolsLimit bounds the wait for a box's tools. The box tries a failed one
// again up to three times, about 15 seconds, 1 minute, and 4 minutes after each
// failure.
const toolsLimit = 15 * time.Minute

// toolsInstalled waits until the box has finished installing its tools, most of
// which it installs after it is ready, and fails for each that it could not
// install. It is not one of the checks, which also run before the upgrade: the
// upgrade must happen while tools are still being installed.
func (b *box) toolsInstalled() error {
	if !b.usable {
		return notUsable{fmt.Sprintf("box %d is not running", b.n)}
	}
	var status provisionspec.Status
	if err := poll(toolsLimit, "the tools of the box "+b.id, "finished", func() (string, error) {
		var now struct {
			Runtime struct {
				AgentStatus struct{ Provision provisionspec.Status }
			}
		}
		err := getJSON(&now, "admin", "box", "get", b.id)
		status = now.Runtime.AgentStatus.Provision
		return toolsProgress(status), err
	}); err != nil {
		return err
	}
	return failedTools(status)
}

// toolsProgress is "finished" once nothing is being installed and no retry is
// to come. Until then it names the tools that are not installed.
func toolsProgress(status provisionspec.Status) string {
	if status.State == provisionspec.StateReady || status.FailedForGood() {
		return "finished"
	}
	var left []string
	for _, name := range slices.Sorted(maps.Keys(status.Features)) {
		switch tool := status.Features[name]; tool.State {
		case provisionspec.StateReady, provisionspec.StateOff:
		case provisionspec.StateFailed:
			left = append(left, fmt.Sprintf("%s failed (%s)", name, tool.Error))
		default:
			left = append(left, fmt.Sprintf("%s %s", name, tool.State))
		}
	}
	progress := fmt.Sprintf("%s: %s", status.State, strings.Join(left, ", "))
	if status.Retry != nil {
		progress += fmt.Sprintf("; retry %d of %d is to come", status.Retry.Attempt, status.Retry.Of)
	}
	return progress
}

// failedTools is an error for each tool that the box could not install.
func failedTools(status provisionspec.Status) error {
	if status.State == provisionspec.StateReady {
		return nil
	}
	var problems []error
	for _, name := range slices.Sorted(maps.Keys(status.Features)) {
		if tool := status.Features[name]; tool.State == provisionspec.StateFailed {
			problems = append(problems, fmt.Errorf("the box's tool %s = failed, want ready: %s", name, tool.Error))
		}
	}
	if len(problems) == 0 {
		return fmt.Errorf("the box's tools = %s, want ready: %s", status.State, status.Error)
	}
	return errors.Join(problems...)
}

func TestTheToolsAreFinishedOnceNoRetryIsLeft(t *testing.T) {
	features := map[string]provisionspec.FeatureStatus{
		"go":  {State: provisionspec.StateReady},
		"nix": {State: provisionspec.StateFailed, Error: "exit status 1"},
		"rex": {State: provisionspec.StateOff},
	}
	for _, c := range []struct {
		status         provisionspec.Status
		progress, fail string
	}{
		{provisionspec.Status{}, ": ", ""},
		{provisionspec.Status{State: provisionspec.StateReady}, "finished", ""},
		{
			provisionspec.Status{State: provisionspec.StateFailed, Features: features, Retry: &provisionspec.ScheduledRetry{Attempt: 2, Of: 3}},
			"failed: nix failed (exit status 1); retry 2 of 3 is to come", "",
		},
		{
			provisionspec.Status{State: provisionspec.StateFailed, Features: features},
			"finished", "the box's tool nix = failed, want ready: exit status 1",
		},
	} {
		progress := toolsProgress(c.status)
		if progress != c.progress {
			t.Errorf("toolsProgress(%+v) = %q, want %q", c.status, progress, c.progress)
		}
		if progress != "finished" {
			continue
		}
		var fail string
		if err := failedTools(c.status); err != nil {
			fail = err.Error()
		}
		if fail != c.fail {
			t.Errorf("failedTools(%+v) = %q, want %q", c.status, fail, c.fail)
		}
	}
}
