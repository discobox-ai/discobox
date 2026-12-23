package execs

import (
	"runtime"
	"testing"

	"github.com/discobox-ai/discobox/pkg/testcachetest"
)

func TestLauncherScriptIsAnInputOfTheTestCache(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the script runs in the Linux image")
	}
	testcachetest.RequireInput(t, "TestLauncherRunsAnExistingPathAsGiven", "features/core/discobox-shell")
}
