package cli

import (
	"bytes"
	"strings"
	"testing"
	"time"

	"github.com/spf13/cobra"

	apiclientgen "github.com/discobox-ai/discobox/api/gen"
	apimodel "github.com/discobox-ai/discobox/api/model"
	"github.com/discobox-ai/discobox/pkg/poolhealth"
)

// A pool held by its agent says why in its message: the first health
// condition that is not ok (ADR 26-11-26-003). A pool whose conditions are
// all ok, or not measured, says nothing.
func TestPoolMessageNamesTheFirstConditionThatIsNotOK(t *testing.T) {
	const disk = "the pool's disk is nearly full: 140.0 MiB free of 98.0 GiB, under the 4.9 GiB threshold; it takes no new boxes until space is freed"
	pool := apimodel.Pool{
		DesiredState: apiclientgen.PoolDesiredStatePresent,
		Ready:        true,
		HealthConditions: []apimodel.PoolHealthCondition{
			{Type: poolhealth.TypeHost, Status: poolhealth.StatusOK},
			{Type: poolhealth.TypeDisk, Status: poolhealth.StatusLow, Message: apiclientgen.NewOptString(disk)},
		},
	}
	if got := poolMessage(pool); got != disk {
		t.Fatalf("message = %q, want the disk condition's %q", got, disk)
	}

	pool.Schedulable = true
	pool.HealthConditions = []apimodel.PoolHealthCondition{
		{Type: poolhealth.TypeHost, Status: poolhealth.StatusOK},
		{Type: poolhealth.TypeDisk, Status: poolhealth.StatusUnknown},
	}
	if got := poolMessage(pool); got != "" {
		t.Fatalf("message for a pool whose conditions are ok = %q, want none", got)
	}
}

// A condition the pool is impaired by, which holds nothing, is still said,
// after any that hold the pool.
func TestPoolMessageSaysAnImpairedConditionAfterOneThatHolds(t *testing.T) {
	const cache = "the pool's Git cache of remote/github.com/acme/widget has failed to pack its refs 3 times in a row"
	pool := apimodel.Pool{
		DesiredState: apiclientgen.PoolDesiredStatePresent,
		Ready:        true,
		Schedulable:  true,
		HealthConditions: []apimodel.PoolHealthCondition{
			{Type: poolhealth.TypeGitCache, Status: poolhealth.StatusImpaired, Message: apiclientgen.NewOptString(cache)},
			{Type: poolhealth.TypeDisk, Status: poolhealth.StatusOK},
		},
	}
	if got := poolMessage(pool); got != cache {
		t.Fatalf("message = %q, want the git cache condition's %q", got, cache)
	}
	pool.HealthConditions = append(pool.HealthConditions, apimodel.PoolHealthCondition{Type: poolhealth.TypeDisk, Status: poolhealth.StatusLow, Message: apiclientgen.NewOptString("disk full")})
	if got := poolMessage(pool); got != "disk full" {
		t.Fatalf("message = %q, want the condition that holds the pool first", got)
	}
}

// `pool get` lists each condition that is not ok on its own row, a failed
// host apart from a nearly full disk: two conditions, two messages.
func TestWritePoolListsEachConditionThatIsNotOK(t *testing.T) {
	since := time.Date(2026, 12, 2, 3, 0, 0, 0, time.UTC)
	pool := &apimodel.Pool{
		ID:           "pool_1",
		DesiredState: apiclientgen.PoolDesiredStatePresent,
		Ready:        true,
		HealthConditions: []apimodel.PoolHealthCondition{
			{Type: poolhealth.TypeHost, Status: poolhealth.StatusFailed, Message: apiclientgen.NewOptString("the pool's host cannot write its disk: read-only file system"), Since: apiclientgen.NewOptDateTime(since)},
			{Type: poolhealth.TypeDisk, Status: poolhealth.StatusLow, Message: apiclientgen.NewOptString("the pool's disk is nearly full")},
		},
	}
	var out bytes.Buffer
	cmd := &cobra.Command{}
	cmd.SetOut(&out)
	if err := (&App{}).writePool(cmd, pool, readPoolSnapshots(t.Context(), nil, "", *pool)); err != nil {
		t.Fatal(err)
	}
	var rows []string
	for _, line := range strings.Split(out.String(), "\n") {
		if strings.HasPrefix(line, "CONDITION") {
			rows = append(rows, strings.Join(strings.Fields(line)[1:], " "))
		}
	}
	if len(rows) != 2 ||
		!strings.HasPrefix(rows[0], "host failed since ") || !strings.HasSuffix(rows[0], ": the pool's host cannot write its disk: read-only file system") ||
		rows[1] != "disk low: the pool's disk is nearly full" {
		t.Fatalf("condition rows = %q, want the failed host and the low disk, each with its own message", rows)
	}
	if strings.Contains(out.String(), "MESSAGE") {
		t.Fatalf("pool get output repeats a condition as its MESSAGE:\n%s", out.String())
	}
}
