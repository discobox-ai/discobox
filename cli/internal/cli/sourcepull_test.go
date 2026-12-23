package cli

import (
	"errors"
	"fmt"
	"runtime"
	"strings"
	"testing"

	"github.com/discobox-ai/discobox/cli/internal/sandboxcreate"
)

// A retry after a bound source failed asks the pool again and names no
// credential strategy: this machine's credential is never used for that
// source. Any other undelivered source is retried with the local strategy.
func TestABoundSourcesRetryNamesNoCredentialStrategy(t *testing.T) {
	a := &App{serverURL: "http://127.0.0.1:8080"}
	id := shellQuote("sbx_1", runtime.GOOS == "windows")
	bound := fmt.Errorf("deliver: %w", &sandboxcreate.BoundSourceError{Slug: "primary", Reason: "the remote could not be reached"})
	if got := a.sourceRetryCommand("proj_1", "sbx_1", bound); strings.Contains(got, "--git-credentials") || !strings.Contains(got, "attach "+id) {
		t.Errorf("after a bound source failed: %q, want attach with no credential strategy", got)
	}
	if got := a.sourceRetryCommand("proj_1", "sbx_1", errors.New("no route")); !strings.Contains(got, "attach --git-credentials=local "+id) {
		t.Errorf("after another failure: %q, want attach --git-credentials=local", got)
	}
}
