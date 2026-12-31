package upgrade

import (
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	// The server's database is a SQLite one.
	_ "github.com/glebarez/go-sqlite"

	"github.com/discobox-ai/discobox/test/e2e/testcli"
)

// cleanUp deletes everything the run made but its logs. It goes on after a
// failure, to leave as little as it can.
func cleanUp() error {
	// The tests' time, and an interrupt that ended them, don't end this.
	suite.end = time.Time{}
	suite.interrupted.Store(false)

	problems := []error{}
	ids, err := poolIDs()
	problems = append(problems, err)
	if suite.server.release != nil {
		problems = append(problems, deleteThroughServer())
	}
	if suite.server.running() {
		if err := suite.server.shutDown(); err != nil {
			problems = append(problems, err, suite.server.kill())
		}
	}
	for _, id := range ids {
		problems = append(problems, deleteFromDocker(id))
	}
	problems = append(problems, os.RemoveAll(suite.server.sockets))
	for _, name := range []string{"server", "bin", "home", "skills", "empty.env"} {
		problems = append(problems, os.RemoveAll(filepath.Join(suite.dir, name)))
	}
	return errors.Join(problems...)
}

// poolIDs reads the pools from the server's own database, where those of a
// server that failed to start are too.
func poolIDs() (ids []string, err error) {
	if _, err := os.Stat(databaseFile()); errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	db, err := sql.Open("sqlite", databaseFile())
	if err != nil {
		return nil, err
	}
	defer func() { err = errors.Join(err, db.Close()) }()
	rows, err := db.Query("select id from pools") //nolint:noctx // A local file.
	if err != nil {
		return nil, fmt.Errorf("read the pools from the database: %w", err)
	}
	defer rows.Close() //nolint:errcheck // rows.Err says what went wrong.
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return ids, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

// deleteThroughServer purges the boxes and then deletes the pools, as a person
// would. It starts the server again if the run ended with none.
func deleteThroughServer() error {
	if !suite.server.running() {
		if err := suite.server.start(*suite.server.release); err != nil {
			return err
		}
	}
	if err := suite.server.waitSettled("cleanup"); err != nil {
		// A pool that did not upgrade can still be deleted.
		fmt.Fprintln(os.Stderr, "cleanup:", err)
	}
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
