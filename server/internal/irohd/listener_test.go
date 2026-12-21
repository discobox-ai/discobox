package irohd

import (
	"bytes"
	"context"
	"log"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/discobox-ai/discobox/pkg/endpoint"
)

// The "back on a relay" line reports how long the server was without one,
// counted from when the relay was lost, not from the moment it returned.
func TestListenerWatchLogsHowLongTheRelayWasGone(t *testing.T) {
	var logged bytes.Buffer
	log.SetOutput(&logged)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })
	log.SetFlags(0)
	t.Cleanup(func() { log.SetFlags(log.LstdFlags) })

	state := endpoint.IrohListenerState{Online: true, HomeRelay: "https://relay.test./"}
	w := NewListenerWatch()
	w.readState = func(context.Context) (endpoint.IrohListenerState, error) { return state, nil }
	ctx := context.Background()

	w.sample(ctx, true)
	state = endpoint.IrohListenerState{}
	w.sample(ctx, false)

	// The relay has been gone 44s by the time the next sample sees it back.
	w.mu.Lock()
	w.since = time.Now().Add(-44 * time.Second)
	w.mu.Unlock()

	logged.Reset()
	state = endpoint.IrohListenerState{Online: true, HomeRelay: "https://relay.test./"}
	w.sample(ctx, false)

	if got := logged.String(); !strings.Contains(got, "after 44s without one") {
		t.Fatalf("log = %q, want it to say the relay was gone 44s", got)
	}
}
