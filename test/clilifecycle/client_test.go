package clilifecycle

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
)

// client is one person's discobox CLI: a home directory of its own, so its SSH
// key and state are too. Each test has one, as somebody new to the server.
type client struct {
	bin, home string
	env       []string
}

func newClient(t *testing.T, bin, server, home string) *client {
	t.Helper()
	return &client{bin: bin, home: home, env: []string{
		"HOME=" + home,
		"XDG_STATE_HOME=" + filepath.Join(home, "state"),
		"DISCOBOX_SERVER=" + server,
		"DISCOBOX_PROJECT=default",
	}}
}

// output runs the CLI for the test itself: the polls of `await` and `boot`, and
// the cleanup. The timeout ends a poll whose command hangs, which the poll's own
// limit can't do.
func (c *client) output(args ...string) (string, error) {
	// Not the test's context, which has ended by the time the cleanup runs.
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, c.bin, args...) //nolint:gosec // The binary under test, which the caller names.
	cmd.Env = append([]string{"PATH=" + os.Getenv("PATH")}, c.env...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("discobox %s: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(stderr.String()))
	}
	return stdout.String(), nil
}

func (c *client) logBoxes(t *testing.T, tag string) {
	t.Helper()
	out, err := c.output("ls", "--archived", "--tag", tag)
	if err != nil {
		t.Logf("list the test's boxes: %v", err)
		return
	}
	t.Logf("the test's boxes when it failed:\n%s", out)
}

// deleteBoxes deletes the boxes tagged tag, fails the test unless they are
// gone, and reports whether there were any.
func (c *client) deleteBoxes(t *testing.T, tag string) bool {
	t.Helper()
	const limit = 2 * time.Minute
	asked := map[string]bool{}
	var problems []string
	for deadline := time.Now().Add(limit); ; time.Sleep(time.Second) {
		out, err := c.output("ls", "-q", "--archived", "--tag", tag)
		ids := strings.Fields(out)
		if err == nil && len(ids) == 0 {
			break
		}
		if err != nil {
			problems = append(problems, err.Error())
		}
		if time.Now().After(deadline) {
			t.Errorf("cleanup: boxes %v tagged %s are not gone after %s:\n%s", ids, tag, limit, strings.Join(problems, "\n"))
			break
		}
		for _, id := range ids {
			if asked[id] {
				continue
			}
			// A protected box refuses a purge, and unprotecting one that is
			// not protected changes nothing.
			if _, err := c.output("unprotect", id); err != nil {
				problems = append(problems, err.Error())
			}
			_, err := c.output("admin", "box", "purge", id)
			// A purge the server could not finish at once answers 409 and goes
			// on in the background; the listing above says when it is done.
			// Any other failure is worth asking again.
			asked[id] = err == nil || strings.Contains(err.Error(), "it will be retried in the background")
			if err != nil {
				problems = append(problems, err.Error())
			}
		}
	}
	return len(asked) > 0
}

// revokeKeys removes from the server the keys this client has made in its own
// home directory. madeBox says whether the client made a box.
func (c *client) revokeKeys(madeBox bool) error {
	own := map[string]bool{}
	var files []string
	if err := filepath.WalkDir(c.home, func(path string, _ fs.DirEntry, err error) error {
		if strings.HasSuffix(path, ".pub") {
			files = append(files, path)
		}
		return err
	}); err != nil {
		return err
	}
	for _, file := range files {
		line, err := os.ReadFile(file)
		if err != nil {
			return err
		}
		key, _, _, _, err := ssh.ParseAuthorizedKey(line)
		if err != nil {
			return fmt.Errorf("%s: %w", file, err)
		}
		own[ssh.FingerprintSHA256(key)] = true
	}
	if len(own) == 0 {
		// Every run that makes a box enrolls a key, so none here means it is
		// somewhere this does not look, and would be left behind.
		if madeBox {
			return errors.New("the test made a box, but its client has no public key")
		}
		return nil
	}
	out, err := c.output("-o", "json", "admin", "ssh-key", "ls")
	if err != nil {
		return err
	}
	var listed struct {
		SSHKeys []struct{ ID, Fingerprint string }
	}
	if err := json.Unmarshal([]byte(out), &listed); err != nil {
		return err
	}
	for _, key := range listed.SSHKeys {
		if own[key.Fingerprint] {
			if _, err := c.output("admin", "ssh-key", "rm", key.ID); err != nil {
				return err
			}
		}
	}
	return nil
}

// checkNothingLeft fails the run if any test's box outlived its own cleanup,
// and deletes it.
func checkNothingLeft(t *testing.T, c *client, suite string) {
	t.Helper()
	out, err := c.output("-o", "json", "ls", "--archived", "--tag", suiteTag)
	if err != nil {
		t.Errorf("cleanup: list what the suite left: %v", err)
		return
	}
	var listed struct {
		Sandboxes []struct {
			ID   string
			Meta struct{ Tags map[string]string }
		}
	}
	if err := json.Unmarshal([]byte(out), &listed); err != nil {
		t.Errorf("cleanup: list what the suite left: %v", err)
		return
	}
	for _, box := range listed.Sandboxes {
		tag := box.Meta.Tags[suiteTag]
		if strings.HasPrefix(tag, suite+"-") {
			t.Errorf("cleanup: box %s of test %s was left behind", box.ID, tag)
			c.deleteBoxes(t, suiteTag+"="+tag)
		}
	}
}

func randomHex(t *testing.T) string {
	t.Helper()
	b := make([]byte, 4)
	if _, err := rand.Read(b); err != nil {
		t.Fatal(err)
	}
	return hex.EncodeToString(b)
}
