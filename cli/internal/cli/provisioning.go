package cli

import (
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	apiclientgen "github.com/discobox-ai/discobox/api/gen"
	apimodel "github.com/discobox-ai/discobox/api/model"
	"github.com/discobox-ai/discobox/cli/internal/sandboxcreate"
	"github.com/discobox-ai/discobox/pkg/programstatus"
	"github.com/discobox-ai/discobox/pkg/provisionspec"
)

// sandboxProvisioning is what a running box reports of its provisioning that
// a person should see (ADR 26-10-16-423 §6): the features still being
// provisioned, or the ones that failed. It is empty once every feature is
// ready, and for a box that reports none.
//
// The document is read by sandboxcreate.RecordedProvision. Every string in it
// was written by the box, and is made displayable here. A summary listing's
// row, which carries no document, has no text and says only whether it failed
// for good.
func sandboxProvisioning(sb apimodel.Sandbox) (text string, finalFailure bool) {
	if state, ok := sb.Runtime.RuntimeState.Get(); !ok || state != apiclientgen.SandboxRuntimeRuntimeStateRunning {
		return "", false
	}
	status, ok := sandboxcreate.RecordedProvision(sb.Runtime)
	if !ok {
		// Such a row says only whether provisioning failed for good
		// (ADR 26-12-07-683 §1); what failed is the focused box's detail.
		summary, _ := sb.Runtime.AgentSummary.Get()
		return "", summary.ProvisionFailed.Or(false)
	}
	var provisioning, failed []string
	for _, name := range slices.Sorted(maps.Keys(status.Features)) {
		switch feature := status.Features[name]; feature.State {
		case provisionspec.StatePending, provisionspec.StateProvisioning:
			provisioning = append(provisioning, name)
		case provisionspec.StateFailed:
			failed = append(failed, name)
		}
	}
	switch {
	case status.State == provisionspec.StateFailed && !status.Ready && status.Error != "":
		text = "provisioning failed: " + status.Error
	case len(failed) == 1:
		text = fmt.Sprintf("%s failed to provision: %s", failed[0], status.Features[failed[0]].Error)
	case len(failed) > 1:
		text = "failed to provision: " + strings.Join(failed, ", ")
	case len(provisioning) == 1:
		text = "provisioning " + provisioning[0]
		// One feature in progress has room for how far it has got.
		if progress := sandboxcreate.ProgressText(status.Features[provisioning[0]].Progress, time.Now()); progress != "" {
			text += ": " + progress
		}
	case len(provisioning) > 1:
		text = "provisioning " + strings.Join(provisioning, ", ")
	}
	// Lead with the retry so it stays visible in a narrow console row.
	if status.Retry != nil && text != "" {
		text = "retrying: " + text
	}
	// A box its own egress restricts that had to provision in place says why,
	// beside what failed: its features' downloads ran under that restriction.
	if reason, ok := sb.Runtime.StartedFrom.Get(); ok && len(failed) > 0 {
		if why := reason.Reason.Or(""); why != "" {
			text += " (started from the base: " + why + ")"
		}
	}
	finalFailure = status.FailedForGood()
	return terminalSafe(programstatus.Displayable(text, programstatus.MaxMsg)), finalFailure
}
