package upgrade

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/discobox-ai/discobox/test/e2e/testcli"
)

// cleanUp deletes everything the run made but its logs. It goes on after a
// failure, to leave as little as it can.
func cleanUp() error {
	// The tests' time, and an interrupt that ended them, don't end this. The
	// last two minutes are for what no longer needs the server.
	if !suite.end.IsZero() {
		suite.end = suite.end.Add(cleanupReserve - 2*time.Minute)
	}
	suite.interrupted.Store(false)

	problems := []error{}
	if suite.server.launched {
		problems = append(problems, deleteThroughServer())
	}
	if old, running := suite.server.find(); running {
		if err := suite.server.shutDown(old); err != nil {
			problems = append(problems, err, old.kill())
		}
	}
	for _, b := range suite.boxes {
		// A pool has no ID here if the run ended before the test learned it.
		if b.pool.id != "" {
			problems = append(problems, deleteFromDocker(b.pool.id))
		}
	}
	problems = append(problems, suite.server.keepLogs(), os.RemoveAll(suite.server.sockets))
	for _, name := range []string{"server", "home", "cli", "skills", "empty.env"} {
		problems = append(problems, os.RemoveAll(filepath.Join(suite.dir, name)))
	}
	return errors.Join(problems...)
}

// deleteThroughServer purges the boxes and then deletes the pools, as a person
// would. It starts the server again if the run ended with none.
func deleteThroughServer() error {
	if !suite.server.answers() {
		if err := suite.server.launch(); err != nil {
			return err
		}
	}
	if err := suite.server.waitSettled("cleanup"); err != nil {
		// A pool that did not upgrade can still be deleted.
		fmt.Fprintln(os.Stderr, "cleanup:", err)
	}
	// The server may not have answered yet when it was started.
	suite.server.matchCLI()
	var problems []error
	var boxes struct{ Sandboxes []struct{ ID string } }
	// Not `discobox ls --archived`, which v0.20.0 does not have.
	listBoxes := func() error { return getJSON(&boxes, "admin", "box", "ls") }
	problems = append(problems, listBoxes())
	for _, b := range boxes.Sandboxes {
		if err := run("admin", "box", "purge", b.ID); err != nil && !strings.Contains(err.Error(), testcli.PurgePending) {
			problems = append(problems, err)
		}
	}
	problems = append(problems, poll(waitLimit, "the boxes left", "0", func() (string, error) {
		err := listBoxes()
		return fmt.Sprint(len(boxes.Sandboxes)), err
	}))

	var pools struct{ Pools []listedPool }
	listPools := func() error { return getJSON(&pools, "admin", "pool", "ls") }
	problems = append(problems, run("admin", "pool", "unset-default"), listPools())
	for _, p := range pools.Pools {
		problems = append(problems, run("admin", "pool", "rm", p.ID))
	}
	return errors.Join(append(problems, poll(waitLimit, "the pools left", "0", func() (string, error) {
		err := listPools()
		return fmt.Sprint(len(pools.Pools)), err
	}))...)
}

// deleteFromDocker deletes what is left of a pool once the server has deleted
// it, and says what that was. The pool's snapshot image and an unfinished
// snapshot build are expected (#2954). It fails if anything stays.
func deleteFromDocker(id string) error {
	label := "label=discobox.pool_id=" + id
	kinds := []struct{ list, remove []string }{
		{[]string{"ps", "-aq", "--filter", label}, []string{"rm", "-f", "-v"}},
		{[]string{"image", "ls", "-q", "--filter", label}, []string{"image", "rm", "-f"}},
		{[]string{"network", "ls", "-q", "--filter", "name=" + id}, []string{"network", "rm"}},
	}
	var problems []error
	for _, kind := range kinds {
		left, err := listDocker(kind.list)
		problems = append(problems, err)
		if len(left) == 0 {
			continue
		}
		command := slices.Concat(kind.remove, left)
		fmt.Println("still there after the pool was deleted, now deleted: docker", strings.Join(command, " "))
		_, err = docker(2*time.Minute, command...)
		problems = append(problems, err)
		if left, err = listDocker(kind.list); err != nil || len(left) > 0 {
			problems = append(problems, err, fmt.Errorf("docker %s of pool %s = %v, want none left", kind.list[0], id, left))
		}
	}
	return errors.Join(problems...)
}

func listDocker(args []string) ([]string, error) {
	out, err := docker(time.Minute, args...)
	ids := strings.Fields(out)
	slices.Sort(ids)
	return slices.Compact(ids), err
}
