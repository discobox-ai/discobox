package upgrade

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// record keeps what the checks compare with after the upgrade, and writes it to
// the run's logs. It verifies the files first: a program in the box may have
// changed one since its setup, which must not look like the upgrade's doing.
func record() error {
	type recorded struct {
		Pool, PoolContainer, Box, BoxContainer, BoxStartedAt string
		Files                                                map[string]string
	}
	var all []recorded
	for _, b := range suite.boxes {
		for _, c := range checks {
			if !c.needsBox {
				continue
			}
			if err := c.verify(b); err != nil {
				return fmt.Errorf("box %d, before the upgrade: %w", b.n, err)
			}
		}
		poolContainer, err := b.pool.find()
		if err != nil {
			return err
		}
		b.pool.container = poolContainer.ID
		if b.container, err = b.find(); err != nil {
			return err
		}
		sums := map[string]string{}
		for path, content := range b.files {
			sum := sha256.Sum256([]byte(content))
			sums[path] = "sha256:" + hex.EncodeToString(sum[:])
		}
		all = append(all, recorded{
			Pool: b.pool.id, PoolContainer: b.pool.container,
			Box: b.id, BoxContainer: b.container.ID, BoxStartedAt: b.container.State.StartedAt,
			Files: sums,
		})
	}
	data, err := json.MarshalIndent(all, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(suite.dir, "recorded.json"), data, 0o600)
}

// collectLogs writes what the server and Docker say of every pool and box after
// a phase, in a folder named for the phase. What can't be asked, because the
// server is down say, has the error in its file.
func collectLogs(phase string) {
	dir := filepath.Join(suite.dir, strings.ReplaceAll(strings.ToLower(phase), " ", "-"))
	if err := os.MkdirAll(dir, 0o750); err != nil {
		fmt.Fprintln(os.Stderr, "collect logs:", err)
		return
	}
	var files sync.WaitGroup
	keep := func(name string, ask func() (string, error)) {
		files.Go(func() {
			text, err := ask()
			if err != nil {
				text += "\n" + err.Error() + "\n"
			}
			if err := os.WriteFile(filepath.Join(dir, name), []byte(text), 0o600); err != nil {
				fmt.Fprintln(os.Stderr, "collect logs:", err)
			}
		})
	}
	inspect := func(find func() (container, error)) func() (string, error) {
		return func() (string, error) {
			c, err := find()
			if err != nil {
				return "", err
			}
			return docker(time.Minute, "inspect", c.ID)
		}
	}
	for _, b := range suite.boxes {
		p := b.pool
		if p.id == "" {
			continue
		}
		name := fmt.Sprintf("pool-%d", p.n)
		keep(name+".json", func() (string, error) { return suite.cli.Output("-o", "json", "admin", "pool", "get", p.id) })
		keep(name+"-container.json", inspect(p.find))
		keep(name+"-agent.log", func() (string, error) {
			// The agent runs in one of two units, by turns.
			return docker(time.Minute, "exec", "discobox-vm-"+p.id, "journalctl", "--no-pager", "--unit", "discobox-pool-agent@*.service")
		})
	}
	suite.mu.Lock()
	defer suite.mu.Unlock()
	for _, b := range suite.made {
		keep("box-"+b.name+".json", func() (string, error) { return suite.cli.Output("-o", "json", "admin", "box", "get", b.id) })
		keep("box-"+b.name+"-container.json", inspect(b.find))
	}
	files.Wait()
}

var commandLog sync.Mutex

// logCommand adds a CLI command and what it did to the run's commands.log.
func logCommand(args []string, stdout, stderr string, code int, err error) {
	commandLog.Lock()
	defer commandLog.Unlock()
	file, openErr := os.OpenFile(filepath.Join(suite.dir, "commands.log"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if openErr != nil {
		fmt.Fprintln(os.Stderr, "commands.log:", openErr)
		return
	}
	defer file.Close() //nolint:errcheck // A log.
	fmt.Fprintf(file, "%s discobox %q\nexit code: %d, error: %v\nstdout:\n%s\nstderr:\n%s\n", time.Now().UTC().Format(time.RFC3339), args, code, err, stdout, stderr)
}
