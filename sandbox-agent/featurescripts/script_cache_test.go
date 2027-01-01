package featurescripts_test

import (
	"runtime"
	"testing"

	"github.com/discobox-ai/discobox/pkg/testcachetest"
)

func TestHarnessPromptScriptIsAnInputOfTheTestCache(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the script runs in the Linux image")
	}
	testcachetest.RequireInput(t, "TestHarnessPromptWithNoPromptPrintsNothing", "features/core/harness-prompt")
}
