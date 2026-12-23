package desktop

import (
	"runtime"
	"testing"

	"github.com/discobox-ai/discobox/pkg/testcachetest"
)

func TestChromiumHookIsAnInputOfTheTestCache(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the script runs in the Linux image")
	}
	testcachetest.RequireInput(t, "TestChromiumForcesTheScaleOnlyOnTheDesktop", "features/browser/chromium.d/discobox-scale")
}
