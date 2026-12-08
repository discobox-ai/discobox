package services

import (
	"encoding/json"
	"testing"
)

func TestCachedHarnessSelectionPreservesPostedHistory(t *testing.T) {
	raw := json.RawMessage(`{"sessions":[{"terminalId":"ex_1","harnessId":"old","currentHarnessId":"old","future":42}],"futureTop":true}`)
	selected, err := sandboxAgentStatusCurrentHarness(raw, "new")
	if err != nil {
		t.Fatal(err)
	}
	var got struct {
		Sessions []struct {
			HarnessID string `json:"harnessId"`
			Current   string `json:"currentHarnessId"`
			Future    int    `json:"future"`
		}
		FutureTop bool `json:"futureTop"`
	}
	if err := json.Unmarshal(selected, &got); err != nil {
		t.Fatal(err)
	}
	if len(got.Sessions) != 1 || got.Sessions[0].Current != "new" || got.Sessions[0].HarnessID != "old" || got.Sessions[0].Future != 42 || !got.FutureTop {
		t.Fatalf("selection changed history: %s", selected)
	}
}

func TestSelectionDropsARestartCommandPostedUnderAnotherHarness(t *testing.T) {
	record := json.RawMessage(`{"terminalId":"ex_1","harnessId":"old","currentHarnessId":"old","restartCommand":["claude","--resume","s"],"restartCwd":"/workspace"}`)
	switched, err := CurrentTerminalHarness(record, "new")
	if err != nil {
		t.Fatal(err)
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(switched, &fields); err != nil {
		t.Fatal(err)
	}
	if _, ok := fields["restartCommand"]; ok {
		t.Fatalf("a restart command reported under another harness is shown: %s", switched)
	}
	if _, ok := fields["restartCwd"]; ok {
		t.Fatalf("a restart directory reported under another harness is shown: %s", switched)
	}
	same, err := CurrentTerminalHarness(record, "old")
	if err != nil {
		t.Fatal(err)
	}
	fields = nil
	if err := json.Unmarshal(same, &fields); err != nil {
		t.Fatal(err)
	}
	if string(fields["restartCommand"]) != `["claude","--resume","s"]` || string(fields["restartCwd"]) != `"/workspace"` {
		t.Fatalf("a restart command under the selected harness is dropped: %s", same)
	}
}
