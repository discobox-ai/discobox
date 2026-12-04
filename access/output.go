package access

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"strings"
	"unicode"

	"github.com/discobox-ai/discobox/pkg/agentcreds"
)

// emitter renders results and failures in whichever mode the caller asked for.
// Both modes write results to stdout and failures to stderr, so a caller can
// consume one without parsing around the other — and so `run` can hand its
// child the real stdout untouched.
type emitter struct {
	structured bool
	out        io.Writer
	err        io.Writer
}

func newEmitter(structured bool) *emitter {
	return &emitter{structured: structured, out: os.Stdout, err: os.Stderr}
}

// errorEnvelope is the structured shape of a failure. It is nested under
// "error" so a caller can tell a failure from a result by the presence of one
// key, without inspecting the fields of either.
type errorEnvelope struct {
	Error errorBody `json:"error"`
}

type errorBody struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

// emit writes a successful result.
func (e *emitter) emit(value any, human func(io.Writer)) {
	if e.structured {
		encoded, err := json.Marshal(value)
		if err != nil {
			e.fail(agentcreds.CodeUnavailable, fmt.Sprintf("encode response: %v", err))
			return
		}
		fmt.Fprintln(e.out, string(encoded))
		return
	}
	human(e.out)
}

// fail writes a failure with an explicit code.
func (e *emitter) fail(code, message string) {
	if e.structured {
		//nolint:errchkjson // Fixed struct of strings; marshaling cannot fail.
		encoded, _ := json.Marshal(errorEnvelope{Error: errorBody{Code: code, Message: message}})
		fmt.Fprintln(e.err, string(encoded))
		return
	}
	fmt.Fprintf(e.err, "%s: %s\n", Name, message)
}

// report turns an error from the protocol client into output and an exit
// status. The code is the protocol's own classification, so an agent branches
// on a stable token rather than on the wording of a message.
func (e *emitter) report(err error) int {
	if err == nil {
		return exitOK
	}
	// Code and Message are the protocol's own split, so both come from it: the
	// CLI does not get to invent its own classification or its own wording.
	e.fail(agentcreds.Code(err), agentcreds.Message(err))
	return exitError
}

// pending is diagnostic output, leaving stdout as one final result even when
// an execution tool yields while the approval command is still running.
func (e *emitter) pending(kind, requestID string, waiting bool) {
	resume := fmt.Sprintf("%s wait --json %s '%s'", Name, kind, strings.ReplaceAll(requestID, "'", "'\\''"))
	message := "Approval is pending. Wait for the answer with: " + resume
	if waiting {
		message = "Waiting for approval. Keep monitoring this running execution if your tool yields a session/job ID; do not end your turn while approval is pending. After approval, resume the authorized task. If the execution is lost, resume with: " + resume
	}
	if e.structured {
		//nolint:errchkjson // Fixed struct of strings and a bool; marshaling cannot fail.
		encoded, _ := json.Marshal(struct {
			Progress progressBody `json:"progress"`
		}{Progress: progressBody{Status: "pending", Kind: kind, RequestID: requestID, Waiting: waiting, Message: message}})
		fmt.Fprintln(e.err, string(encoded))
		return
	}
	fmt.Fprintf(e.err, "%s %s: %s\n", kind, requestID, message)
}

// undelivered says, on stderr, that a wait ended with the request granted and
// what was granted not yet usable in this sandbox, what it waits on, and how
// to wait again (ADR 26-12-04-514 §4). It is progress, not a failure: a
// person said yes, and the request stands.
func (e *emitter) undelivered(status agentcreds.RequestStatus) {
	var awaiting []string
	for _, part := range []*agentcreds.PartStatus{status.Use, status.Delegate} {
		if part != nil && part.Status == agentcreds.StatusDelivering && part.Credential != nil && part.Credential.Awaiting != "" {
			awaiting = append(awaiting, part.Credential.Awaiting)
		}
	}
	why := "delivery has not finished"
	if len(awaiting) > 0 {
		why = strings.Join(awaiting, "; ")
	}
	resume := fmt.Sprintf("%s wait --json request '%s'", Name, strings.ReplaceAll(status.RequestID, "'", "'\\''"))
	message := "Granted, but not usable in this discobox yet: " + why + ". Do not ask for it again: the grant stands. Wait for it to be delivered with: " + resume
	if e.structured {
		//nolint:errchkjson // Fixed struct of strings and a bool; marshaling cannot fail.
		encoded, _ := json.Marshal(struct {
			Progress progressBody `json:"progress"`
		}{Progress: progressBody{Status: agentcreds.StatusDelivering, Kind: "request", RequestID: status.RequestID, Message: message}})
		fmt.Fprintln(e.err, string(encoded))
		return
	}
	fmt.Fprintf(e.err, "request %s: %s\n", status.RequestID, message)
}

// progressBody is separate from errorBody so pending approval cannot be
// mistaken for a failure by a structured consumer.
type progressBody struct {
	Status    string `json:"status"`
	Kind      string `json:"kind"`
	RequestID string `json:"requestId"`
	Waiting   bool   `json:"waiting"`
	Message   string `json:"message"`
}

// writeDenialMessage prints what whoever denied a request said with the
// denial (ADR 26-12-04-993), indented under the status, one line of it to a
// line. The service accepts only plain text, newline and tab its only control
// characters; any other is dropped here all the same, since the terminal is
// the agent's, not the service's.
func writeDenialMessage(w io.Writer, message string) {
	if message == "" {
		return
	}
	fmt.Fprintln(w, "  denied with this message, from whoever denied it (read it, and do what it says instead of asking again the same way):")
	for _, line := range strings.Split(message, "\n") {
		line = strings.Map(func(r rune) rune {
			if r != '\t' && unicode.IsControl(r) {
				return -1
			}
			return r
		}, line)
		fmt.Fprintf(w, "    %s\n", line)
	}
}
