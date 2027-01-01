package sandboxcreate

import (
	"fmt"
	"net/http"
	"strings"

	apiclientgen "github.com/discobox-ai/discobox/api/gen"
)

// ProblemError is a server's RFC 9457 problem kept whole, so a caller that
// reports errors as data — `run --machine` (ADR 26-12-03-272 §4) — can carry
// its status and type on, while its text stays the sentence a person reads,
// escaped, since a problem's text can carry what a request named.
type ProblemError struct {
	Status   int
	Type     string
	Title    string
	Detail   string
	Instance string
}

func (e *ProblemError) Error() string {
	title, detail := displaySafe(e.Title), displaySafe(e.Detail)
	switch {
	case title != "" && detail != "":
		return fmt.Sprintf("request failed: %d %s: %s", e.Status, title, detail)
	case title != "":
		return fmt.Sprintf("request failed: %d %s", e.Status, title)
	case detail != "":
		return fmt.Sprintf("request failed: %d %s", e.Status, detail)
	default:
		return fmt.Sprintf("request failed: %d %s", e.Status, http.StatusText(e.Status))
	}
}

// RequestError is a sandbox agent route's refusal: the status it was answered
// with, and the message in its body. The message can be the box's own text, so
// Error escapes it.
type RequestError struct {
	Status  int
	Message string
}

func (e *RequestError) Error() string {
	return fmt.Sprintf("request failed: %d %s", e.Status, displaySafe(e.Message))
}

// NotRunning reports whether a refusal is the server's answer to a read of a
// discobox that is not running, or is still starting or being repaired
// (SandboxNotRunning in server/internal/resources/sandboxes). The status does
// not say so alone: a pool that cannot be reached and a discobox that needs a
// repair are 409s too, and the discobox may be running in both.
func NotRunning(status int, message string) bool {
	return status == http.StatusConflict && strings.HasPrefix(message, "discobox ") &&
		(strings.Contains(message, " is not running") || strings.Contains(message, " is still starting") || strings.Contains(message, " is still repairing"))
}

// ResponseError is the error a response other than the one a call expects
// stands for: the server's problem as a *ProblemError, the legacy error body
// as its text, and anything else as what it is.
func ResponseError(res any) error {
	if problem, ok := res.(*apiclientgen.ErrorModelStatusCode); ok && (problem.StatusCode != 0 || problem.Response.Title.Value != "" || problem.Response.Detail.Value != "") {
		model := problem.Response
		out := &ProblemError{Status: problem.StatusCode, Title: model.Title.Value, Detail: model.Detail.Value}
		if typ, ok := model.Type.Get(); ok {
			out.Type = typ.String()
		}
		if instance, ok := model.Instance.Get(); ok {
			out.Instance = instance.String()
		}
		return out
	}
	if problem, ok := res.(*apiclientgen.ErrorResponseStatusCode); ok {
		status := problem.StatusCode
		if message := problem.Response.Error; message != "" {
			return &RequestError{Status: status, Message: message}
		}
		if status != 0 {
			return &RequestError{Status: status, Message: http.StatusText(status)}
		}
	}
	return fmt.Errorf("unexpected response type %T", res)
}
