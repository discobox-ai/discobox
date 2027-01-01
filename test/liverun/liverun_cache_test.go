package liverun_test

import (
	"runtime"
	"testing"

	"github.com/discobox-ai/discobox/pkg/testcachetest"
)

func TestLiveRunScriptIsAnInputOfTheTestCache(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the script is bash")
	}
	testcachetest.RequireInput(t, "TestRequiredFlags", "scripts/live-run.sh")
}
