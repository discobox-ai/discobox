package cli

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
)

// cleanUp deletes all the test made on the server, and fails the test if any
// of it stays. A failed test logs its boxes first.
func (p *person) cleanUp(t *testing.T) {
	t.Helper()
	if t.Failed() {
		out, err := p.output("ls", "--archived", "--tag", p.tag)
		if err != nil {
			out = err.Error()
		}
		t.Logf("the test's boxes when it failed:\n%s", out)
	}
	madeBox, err := p.deleteBoxes(p.tag)
	if err != nil {
		t.Errorf("cleanup: %v", err)
	}
	if err := p.revokeKeys(madeBox); err != nil {
		t.Errorf("cleanup: revoke the test's SSH key: %v", err)
	}
}

// deleteBoxes deletes the boxes tagged tag, waits until they are gone, and
// reports whether there were any. It goes on after a command that fails, to
// leave nothing behind, and returns that failure even when a later try works.
func (c client) deleteBoxes(tag string) (bool, error) {
	const limit = 2 * time.Minute
	asked := map[string]bool{}
	var problems, pending []error
	for deadline := time.Now().Add(limit); ; time.Sleep(time.Second) {
		out, err := c.output("ls", "-q", "--archived", "--tag", tag)
		ids := strings.Fields(out)
		if err == nil && len(ids) == 0 {
			return len(asked) > 0, errors.Join(problems...)
		}
		if err != nil {
			problems = append(problems, err)
		}
		if time.Now().After(deadline) {
			return len(asked) > 0, errors.Join(append(append(problems, pending...), fmt.Errorf("boxes %v tagged %s are not gone after %s", ids, tag, limit))...)
		}
		for _, id := range ids {
			if asked[id] {
				continue
			}
			// A protected box refuses a purge, and unprotecting one that is
			// not protected changes nothing.
			if _, err := c.output("unprotect", id); err != nil {
				problems = append(problems, err)
			}
			_, err := c.output("admin", "box", "purge", id)
			// A purge the server could not finish at once answers 409 and goes
			// on in the background; the listing above says when it is done. Its
			// reason matters only if the box stays. No other failure is expected.
			switch {
			case err == nil:
				asked[id] = true
			case strings.Contains(err.Error(), "it will be retried in the background"):
				asked[id] = true
				pending = append(pending, err)
			default:
				problems = append(problems, err)
			}
		}
	}
}

// revokeKeys removes from the server the keys this client has made in its own
// home directory. madeBox says whether the client made a box.
func (c client) revokeKeys(madeBox bool) error {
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

// checkNothingLeft reports any box of this run that outlived its own test's
// cleanup, and deletes it.
func checkNothingLeft() error {
	home, err := os.MkdirTemp("", "discobox-e2e-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(home) //nolint:errcheck // An empty directory of the system's temporary ones.
	c := newClient(home)
	out, err := c.output("-o", "json", "ls", "--archived", "--tag", cleanupTag)
	if err != nil {
		return fmt.Errorf("list what the run left: %w", err)
	}
	var listed struct {
		Sandboxes []struct {
			ID   string
			Meta struct{ Tags map[string]string }
		}
	}
	if err := json.Unmarshal([]byte(out), &listed); err != nil {
		return fmt.Errorf("list what the run left: %w", err)
	}
	var problems []error
	for _, box := range listed.Sandboxes {
		tag := box.Meta.Tags[cleanupTag]
		if strings.HasPrefix(tag, suite.id+"-") {
			_, err := c.deleteBoxes(cleanupTag + "=" + tag)
			problems = append(problems, fmt.Errorf("box %s of test %s was left behind", box.ID, tag), err)
		}
	}
	return errors.Join(problems...)
}

func randomHex() string {
	b := make([]byte, 4)
	_, _ = rand.Read(b) // It never fails.
	return hex.EncodeToString(b)
}
