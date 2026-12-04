package access

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/discobox-ai/discobox/pkg/agentcreds"
)

// A denial's message reaches the agent: under the status in text, and as
// message in --json (ADR 26-12-04-993 §4). A denial without one says nothing
// more than denied.
func TestADeniedRequestCarriesItsMessage(t *testing.T) {
	denied := agentcreds.RequestStatus{RequestID: "sreq_1", Status: agentcreds.StatusDenied, Message: "too wide:\n\task for read-only on discobox-ai/vm",
		Use: &agentcreds.PartStatus{Status: agentcreds.StatusDenied}}
	serve(t, &fakeService{status: denied})
	stdout, stderr, code := capture(t, "", func() int { return Run([]string{"wait", "request", "sreq_1"}) })
	if code != exitError {
		t.Fatalf("exit = %d, want %d: %s", code, exitError, stderr)
	}
	for _, want := range []string{"sreq_1 denied\n", "denied with this message", "\n    too wide:\n    \task for read-only on discobox-ai/vm\n"} {
		if !strings.Contains(stdout, want) {
			t.Fatalf("stdout lacks %q:\n%s", want, stdout)
		}
	}

	stdout, _, _ = capture(t, "", func() int { return Run([]string{"wait", "--json", "request", "sreq_1"}) })
	var got agentcreds.RequestStatus
	if err := json.Unmarshal([]byte(stdout), &got); err != nil || got.Message != denied.Message {
		t.Fatalf("--json = %s (%v), want the message", stdout, err)
	}

	serve(t, &fakeService{status: agentcreds.RequestStatus{RequestID: "sreq_2", Status: agentcreds.StatusDenied}})
	stdout, _, _ = capture(t, "", func() int { return Run([]string{"wait", "request", "sreq_2"}) })
	if strings.Contains(stdout, "message") {
		t.Fatalf("a denial without a message printed one:\n%s", stdout)
	}
}

func TestADeniedTrustCarriesItsMessage(t *testing.T) {
	svc := &fakeService{
		trustStatus: agentcreds.TrustRequestStatus{RequestID: "treq_1", Status: agentcreds.StatusPending, Host: "10.0.0.1:443"},
		trustPolls:  []agentcreds.TrustRequestStatus{{RequestID: "treq_1", Status: agentcreds.StatusDenied, Host: "10.0.0.1:443", Message: "use the corporate proxy\x1b[2J"}},
	}
	serve(t, svc)
	stdout, _, code := capture(t, "", func() int { return Run([]string{"trust", "10.0.0.1", "--justification", "x", "--wait"}) })
	if code != exitError || !strings.Contains(stdout, "    use the corporate proxy[2J\n") {
		t.Fatalf("exit %d, stdout:\n%q", code, stdout)
	}
}
