package testcli

import "testing"

func TestATestIsNamedWithASentence(t *testing.T) {
	if err := CheckName("TestStop/Stopping_a_box_ends_it"); err != nil {
		t.Errorf("a sentence is refused: %v", err)
	}
	for _, name := range []string{"TestStop", "TestStop/stopped", "TestStop/stopping_a_box_ends_it", "TestStop/Stopping_a_box/and_starting_it"} {
		if err := CheckName(name); err == nil {
			t.Errorf("CheckName(%q) = nil, want an error", name)
		}
	}
}
