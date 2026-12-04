package access

import (
	"context"
	"flag"
	"strings"
	"time"

	"github.com/discobox-ai/discobox/pkg/agentcreds"
)

// runWait resumes an existing request. The kind is explicit because request
// IDs belong to the service, not to this portable client.
func runWait(ctx context.Context, args []string) int {
	var structured bool
	var timeout, delivery time.Duration
	flags := flag.NewFlagSet("wait", flag.ContinueOnError)
	flags.BoolVar(&structured, "json", false, "emit JSON")
	flags.DurationVar(&timeout, "timeout", time.Hour, "how long to wait for approval")
	flags.DurationVar(&delivery, "delivery-timeout", agentcreds.DefaultDeliveryTimeout, "how long to wait, once a request is granted, for the credential to be usable here")
	if !parse(flags, args) {
		return exitUsage
	}
	out := newEmitter(structured)
	if flags.NArg() != 2 || (flags.Arg(0) != "request" && flags.Arg(0) != "trust") {
		return usageError(out, "use wait [--json] [--timeout 1h] [--delivery-timeout 2m] request|trust REQUEST_ID")
	}
	kind, requestID := flags.Arg(0), flags.Arg(1)
	if strings.TrimSpace(requestID) == "" || requestID == "." || requestID == ".." || strings.ContainsAny(requestID, "/?#% \t\r\n") {
		return usageError(out, "request ID must be a single non-empty path segment")
	}
	if timeout <= 0 || delivery <= 0 {
		return usageError(out, "timeout and delivery-timeout must be positive")
	}
	waitCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	client := newClient()
	out.pending(kind, requestID, true)
	if kind == "trust" {
		status, err := client.WaitForTrustRequest(waitCtx, agentcreds.TrustRequestStatus{RequestID: requestID}, 2*time.Second)
		if err != nil {
			return out.report(err)
		}
		return waited(out.trustStatus(status), !status.Settled())
	}
	status, err := client.WaitForRequest(waitCtx, agentcreds.RequestStatus{RequestID: requestID}, 2*time.Second, delivery)
	if err != nil {
		return out.report(err)
	}
	return out.requestWaited(status, true)
}
