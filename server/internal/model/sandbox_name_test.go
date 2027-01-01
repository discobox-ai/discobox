package model

import "testing"

// ListedName is DisplayName without the msg, which is Activity: the name a
// msg never changes, running or not, and what the box is doing only while it
// runs (ADR 26-11-19-075).
func TestSandboxListedNameIsTheDisplayNameWithoutTheMsg(t *testing.T) {
	given := "Daily check"
	blank := " "
	for _, tc := range []struct {
		label    string
		meta     *string
		handle   string
		status   string
		running  bool
		want     string
		wantShow string
		activity string
	}{
		{label: "handle", handle: "kind_hawking", want: "kind_hawking", wantShow: "kind_hawking"},
		{label: "ID", want: "sbx_1", wantShow: "sbx_1"},
		{label: "window title", handle: "kind_hawking", status: `{"sessions":[{"primary":true,"title":"Reaper cleanup"}]}`, running: true, want: "Reaper cleanup", wantShow: "Reaper cleanup"},
		{label: "given name over the title", meta: &given, handle: "kind_hawking", status: `{"sessions":[{"primary":true,"title":"Reaper cleanup"}]}`, running: true, want: "Daily check", wantShow: "Daily check"},
		{label: "blank given name", meta: &blank, handle: "kind_hawking", want: "kind_hawking", wantShow: "kind_hawking"},
		{label: "msg", handle: "kind_hawking", status: `{"sessions":[{"primary":true,"title":"Reaper cleanup","programStatus":{"state":"working","msg":"Running the tests"}}]}`, running: true, want: "Reaper cleanup", wantShow: "Reaper cleanup: Running the tests", activity: "Running the tests"},
		{label: "msg of a stopped box", handle: "kind_hawking", status: `{"sessions":[{"primary":true,"title":"Reaper cleanup","programStatus":{"state":"working","msg":"Running the tests"}}]}`, want: "Reaper cleanup", wantShow: "Reaper cleanup"},
		{label: "unreadable status", handle: "kind_hawking", status: `{"sessions":"no"}`, running: true, want: "kind_hawking", wantShow: "kind_hawking"},
	} {
		t.Run(tc.label, func(t *testing.T) {
			sandbox := &Sandbox{ID: "sbx_1", Name: tc.handle, MetaName: tc.meta}
			report := SandboxAgentReport{Status: []byte(tc.status)}
			sandbox.AgentFacts = SandboxAgentFactsOf(report.Status, sandbox.GivenName() != "")
			if tc.running {
				sandbox.RuntimeState = SandboxRuntimeStateRunning
			}
			if got := sandbox.ListedName(); got != tc.want {
				t.Errorf("ListedName() = %q, want %q", got, tc.want)
			}
			if got := sandbox.DisplayName(report); got != tc.wantShow {
				t.Errorf("DisplayName() = %q, want %q", got, tc.wantShow)
			}
			if got := sandbox.Activity(report); got != tc.activity {
				t.Errorf("Activity() = %q, want %q", got, tc.activity)
			}
		})
	}
}
