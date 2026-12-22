package terminal

import (
	"os"
	"path/filepath"
	"testing"
)

// A box upgraded from an agent that kept save-back keeps the sentinels that
// agent delivered, so a credential file still holding one is repaired
// rather than taken for a login made in the box.
func TestImportCaptureSentinelsKeepsWhatAnOlderAgentDelivered(t *testing.T) {
	dir := t.TempDir()
	checkpoint := filepath.Join(dir, "checkpoint.json")
	if err := os.WriteFile(checkpoint, []byte(`{"sequence":3,"sentinels":{"TOKEN":"sentinel-b"},"knownSentinels":{"TOKEN":["sentinel-a"],"OTHER":["sentinel-c"]},"receipt":{"candidateId":"x"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "history.json")
	if err := ImportCaptureSentinels(path, checkpoint); err != nil {
		t.Fatal(err)
	}
	history := LoadSentinelHistory(path)
	for name, value := range map[string]string{"TOKEN": "sentinel-a", "OTHER": "sentinel-c"} {
		if !history.Delivered(name, value) {
			t.Fatalf("%s=%s not in the history", name, value)
		}
	}
	if !history.Delivered("TOKEN", "sentinel-b") {
		t.Fatal("the sentinel delivered last is not in the history")
	}
	if err := ImportCaptureSentinels(path, filepath.Join(dir, "missing.json")); err != nil {
		t.Fatalf("a box with no checkpoint: %v", err)
	}
}
