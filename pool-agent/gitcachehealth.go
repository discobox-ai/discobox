package poolagent

import (
	"fmt"
	"strings"

	"github.com/discobox-ai/discobox/pkg/poolhealth"
	"github.com/discobox-ai/discobox/pool-agent/gitcache"
)

// gitCacheCondition is the `gitCache` health condition (ADR 26-12-10-928):
// impaired while a cache of the pool's has failed to pack its refs
// gitcache.PackFailureLimit times in a row, ok otherwise. Its loose refs then
// pile up, and every source pulled from that remote slows, but the pool
// still takes sandboxes: the condition is for a person to see and act on.
//
// Since is when the first cache named began failing, so it holds across
// reports while the same caches fail.
func gitCacheCondition(failing []gitcache.PackFailure) poolhealth.Condition {
	if len(failing) == 0 {
		return poolhealth.Condition{Type: poolhealth.TypeGitCache, Status: poolhealth.StatusOK}
	}
	first := failing[0]
	since := first.Since
	for _, f := range failing[1:] {
		if f.Since.Before(since) {
			since = f.Since
		}
	}
	since = since.UTC()
	message := fmt.Sprintf("the pool's Git cache of %s has failed to pack its refs %d times in a row, so sources from it are slow to reach their boxes: %s", first.Key, first.Failures, oneLine(first.Err))
	if len(failing) > 1 {
		message = fmt.Sprintf("%d of the pool's Git caches fail to pack their refs; %s", len(failing), message)
	}
	if len(message) > poolhealth.MaxMessage {
		message = strings.ToValidUTF8(message[:poolhealth.MaxMessage-len("…")], "") + "…"
	}
	return poolhealth.Condition{Type: poolhealth.TypeGitCache, Status: poolhealth.StatusImpaired, Message: message, Since: &since}
}

// oneLine is git's error as one line: its first, which says what failed.
func oneLine(err string) string {
	line, _, _ := strings.Cut(strings.TrimSpace(err), "\n")
	return line
}
