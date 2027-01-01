package agentstore_test

import (
	"runtime"
	"testing"

	"github.com/discobox-ai/discobox/pkg/testcachetest"
)

func TestAgentStoreScriptIsAnInputOfTheTestCache(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the script runs in the Linux image")
	}
	testcachetest.RequireInput(t, "TestPinTakesTheNewestVersionInTheStore", "features/node/agent-store")
}
