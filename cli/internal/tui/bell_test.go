package tui

import (
	"testing"
	"time"
)

// bellModel is a window whose three reads have all landed with nothing
// waiting, open on the list.
func bellModel(t *testing.T) *Model {
	t.Helper()
	boxes := testSandboxes()
	m := newTestModel(t, newFakeSource(boxes...))
	m.list.setAll(boxes)
	for _, read := range []attentionRead{attentionListing, attentionRequests, attentionRefusals} {
		if got := rawSent(t, m.ringForAttention(read)); got != "" {
			t.Fatalf("read %d with nothing waiting rang %q", read, got)
		}
	}
	return m
}

// A request filed on a box rings once: the read that brings it rings, and
// the next read of the same request is quiet.
func TestARequestRingsTheBellOnce(t *testing.T) {
	t.Parallel()
	m := bellModel(t)
	m.setCredentialRequests([]CredentialRequest{waitingRequest()})
	if got := rawSent(t, m.ringForAttention(attentionRequests)); got != bellSequence {
		t.Fatalf("new request rang %q, want the bell", got)
	}
	m.setCredentialRequests([]CredentialRequest{waitingRequest()})
	if got := rawSent(t, m.ringForAttention(attentionRequests)); got != "" {
		t.Fatalf("same request again rang %q, want nothing", got)
	}
	// Answered and another filed in one beat: the count is the same and the
	// request is new.
	next := waitingRequest()
	next.ID = "sreq_2"
	m.setCredentialRequests([]CredentialRequest{next})
	if got := rawSent(t, m.ringForAttention(attentionRequests)); got != bellSequence {
		t.Fatalf("a request replacing another rang %q, want the bell", got)
	}
}

// The box the workspace shows has its band; a request there rings nothing.
// One on another box rings.
func TestOnlyABoxNotOnScreenRings(t *testing.T) {
	t.Parallel()
	m := bellModel(t)
	m.paneBox = m.list.all[0]
	m.toolShown = &pane{tool: "diff"}
	if !m.inPanes() {
		t.Fatal("test setup: the workspace is not showing a box")
	}

	m.setCredentialRequests([]CredentialRequest{waitingRequest()})
	if got := rawSent(t, m.ringForAttention(attentionRequests)); got != "" {
		t.Fatalf("request on the box on screen rang %q, want its band alone", got)
	}

	other := waitingRequest()
	other.ID, other.SandboxID = "sreq_2", m.list.all[1].ID
	m.setCredentialRequests([]CredentialRequest{waitingRequest(), other})
	if got := rawSent(t, m.ringForAttention(attentionRequests)); got != bellSequence {
		t.Fatalf("request on another box rang %q, want the bell", got)
	}
}

// A refusal rings like a request; seeing it again on the next poll does not.
func TestARefusalRingsTheBell(t *testing.T) {
	t.Parallel()
	m := bellModel(t)
	m.list.all[0].HarnessID = "harness_claude"
	rejection := harnessRejection()
	m.setSecretRejections([]SecretRejection{rejection})
	if got := rawSent(t, m.ringForAttention(attentionRefusals)); got != bellSequence {
		t.Fatalf("new refusal rang %q, want the bell", got)
	}
	m.setSecretRejections([]SecretRejection{rejection})
	if got := rawSent(t, m.ringForAttention(attentionRefusals)); got != "" {
		t.Fatalf("same refusal again rang %q, want nothing", got)
	}
}

// What a window opens on is its baseline: until the listing, the inbox and
// the refusals have each landed once, nothing rings.
func TestTheFirstReadsAreTheBaseline(t *testing.T) {
	t.Parallel()
	boxes := testSandboxes()
	m := newTestModel(t, newFakeSource(boxes...))
	m.list.setAll(boxes)
	m.setCredentialRequests([]CredentialRequest{waitingRequest()})
	for _, read := range []attentionRead{attentionListing, attentionRequests, attentionRefusals} {
		if got := rawSent(t, m.ringForAttention(read)); got != "" {
			t.Fatalf("first read %d rang %q for a request the window opened on", read, got)
		}
	}
	later := waitingRequest()
	later.ID, later.Created = "sreq_2", later.Created.Add(time.Minute)
	m.setCredentialRequests([]CredentialRequest{waitingRequest(), later})
	if got := rawSent(t, m.ringForAttention(attentionRequests)); got != bellSequence {
		t.Fatalf("request after the baseline rang %q, want the bell", got)
	}
}

// A harness change is an offer: it raises the green band and rings nothing.
func TestAHarnessChangeRingsNothing(t *testing.T) {
	t.Parallel()
	m := bellModel(t)
	m.list.all[1].HarnessConfigPending, m.list.all[1].HarnessConfigCandidate = true, "cand_1"
	if got := rawSent(t, m.ringForAttention(attentionListing)); got != "" {
		t.Fatalf("harness change rang %q, want nothing", got)
	}
}

// A beat where the inbox came back without a request (its server missed the
// read) does not make that request new when the next beat has it again.
func TestARequestMissingFromOneReadDoesNotRingAgain(t *testing.T) {
	t.Parallel()
	m := bellModel(t)
	m.setCredentialRequests([]CredentialRequest{waitingRequest()})
	if got := rawSent(t, m.ringForAttention(attentionRequests)); got != bellSequence {
		t.Fatalf("new request rang %q, want the bell", got)
	}
	m.setCredentialRequests(nil)
	m.ringForAttention(attentionRequests)
	m.setCredentialRequests([]CredentialRequest{waitingRequest()})
	if got := rawSent(t, m.ringForAttention(attentionRequests)); got != "" {
		t.Fatalf("request back after a short read rang %q, want nothing", got)
	}
}
