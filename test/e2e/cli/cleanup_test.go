package cli

import (
	"bytes"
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

	"github.com/discobox-ai/discobox/test/e2e/testcli"
)

// cleanUp deletes all the test made on the server, and fails the test if any
// of it stays. A failed test logs its boxes first.
func (p *person) cleanUp(t *testing.T) {
	t.Helper()
	if t.Failed() {
		p.logBoxes(t)
	}
	// The secrets go first: one can be bound to every box of the project.
	if _, err := deleteSecrets(p.Client, p.name+"-"); err != nil {
		t.Errorf("cleanup: %v", err)
	}
	boxes, err := deleteBoxes(p.Client, p.tag)
	if err != nil {
		t.Errorf("cleanup: %v", err)
	}
	if err := checkRequestsClosed(p.Client, boxes); err != nil {
		t.Errorf("cleanup: %v", err)
	}
	if err := revokeKeys(p.Client, len(boxes) > 0); err != nil {
		t.Errorf("cleanup: revoke the test's SSH key: %v", err)
	}
}

// logBoxes logs the test's boxes as `discobox ls` lists them, and then all the
// server says of each. That is hundreds of lines for a box, so it goes on one:
// the summary page shows the last lines of the log alone, and what the test
// found wrong must be among them.
func (p *person) logBoxes(t *testing.T) {
	t.Helper()
	table, err := p.Output("ls", "--archived", "--tag", p.tag)
	if err != nil {
		t.Logf("the test's boxes when it failed: %v", err)
		return
	}
	t.Logf("the test's boxes when it failed:\n%s", table)
	for _, row := range strings.Split(table, "\n")[1:] {
		id, _, _ := strings.Cut(row, " ")
		if id == "" {
			continue
		}
		out, err := p.Output("-o", "json", "admin", "box", "get", id)
		var line bytes.Buffer
		if err == nil {
			err = json.Compact(&line, []byte(out))
		}
		if err != nil {
			t.Logf("box %s when the test failed: %v", id, err)
			continue
		}
		t.Logf("box %s when the test failed: %s", id, line.String())
	}
}

// deleteBoxes deletes the boxes tagged tag, waits until they are gone, and
// returns the IDs of those it deleted. It goes on after a command that fails, to
// leave nothing behind, and returns that failure even when a later try works.
func deleteBoxes(c testcli.Client, tag string) (map[string]bool, error) {
	const limit = 2 * time.Minute
	asked := map[string]bool{}
	var problems, pending []error
	for deadline := time.Now().Add(limit); ; time.Sleep(time.Second) {
		out, err := c.Output("ls", "-q", "--archived", "--tag", tag)
		ids := strings.Fields(out)
		if err == nil && len(ids) == 0 {
			return asked, errors.Join(problems...)
		}
		if err != nil {
			problems = append(problems, err)
		}
		if time.Now().After(deadline) {
			return asked, errors.Join(append(append(problems, pending...), fmt.Errorf("boxes %v tagged %s are not gone after %s", ids, tag, limit))...)
		}
		for _, id := range ids {
			if asked[id] {
				continue
			}
			// A protected box refuses a purge, and unprotecting one that is
			// not protected changes nothing.
			if _, err := c.Output("unprotect", id); err != nil {
				problems = append(problems, err)
			}
			_, err := c.Output("admin", "box", "purge", id)
			// A purge the server could not finish at once answers 409 and goes
			// on in the background; the listing above says when it is done. Its
			// reason matters only if the box stays. No other failure is expected.
			switch {
			case err == nil:
				asked[id] = true
			case strings.Contains(err.Error(), testcli.PurgePending):
				asked[id] = true
				pending = append(pending, err)
			default:
				problems = append(problems, err)
			}
		}
	}
}

// deleteSecrets deletes the secrets whose names start with prefix, and returns
// those names. The server deletes a secret's bindings with it.
func deleteSecrets(c testcli.Client, prefix string) ([]string, error) {
	out, err := c.Output("-o", "json", "secret", "ls")
	if err != nil {
		return nil, err
	}
	var listed struct{ Secrets []struct{ ID, Name string } }
	if err := json.Unmarshal([]byte(out), &listed); err != nil {
		return nil, fmt.Errorf("list the secrets: %w", err)
	}
	var names []string
	var problems []error
	for _, secret := range listed.Secrets {
		if !strings.HasPrefix(secret.Name, prefix) {
			continue
		}
		names = append(names, secret.Name)
		if _, err := c.Output("secret", "rm", secret.ID); err != nil {
			problems = append(problems, err)
		}
	}
	return names, errors.Join(problems...)
}

// checkRequestsClosed checks that no API access request of these deleted boxes
// still waits for an answer, and denies one that does. The server keeps an
// answered request on record for good: the CLI has no command that deletes it.
func checkRequestsClosed(c testcli.Client, boxes map[string]bool) error {
	if len(boxes) == 0 {
		return nil
	}
	requests, err := accessRequests(c)
	if err != nil {
		return err
	}
	var problems []error
	for _, request := range requests {
		if boxes[request.RequesterSandboxID] && request.Status == "pending" {
			_, err := c.Output("api-access", "deny", request.ID)
			problems = append(problems, fmt.Errorf("API access request %s outlived its box %s", request.ID, request.RequesterSandboxID), err)
		}
	}
	return errors.Join(problems...)
}

// accessRequest is one API access request, as `api-access ls -o json` gives it.
type accessRequest struct{ ID, RequesterSandboxID, Status string }

// accessRequests are all the server's API access requests.
func accessRequests(c testcli.Client) ([]accessRequest, error) {
	out, err := c.Output("-o", "json", "api-access", "ls")
	if err != nil {
		return nil, err
	}
	var listed struct{ APIAccessRequests []accessRequest }
	if err := json.Unmarshal([]byte(out), &listed); err != nil {
		return nil, fmt.Errorf("list the API access requests: %w", err)
	}
	return listed.APIAccessRequests, nil
}

// revokeKeys removes from the server the keys this client has made in its own
// home directory. madeBox says whether the client made a box.
func revokeKeys(c testcli.Client, madeBox bool) error {
	own := map[string]bool{}
	var files []string
	if err := filepath.WalkDir(c.Home(), func(path string, _ fs.DirEntry, err error) error {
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
	out, err := c.Output("-o", "json", "admin", "ssh-key", "ls")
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
			if _, err := c.Output("admin", "ssh-key", "rm", key.ID); err != nil {
				return err
			}
		}
	}
	return nil
}

// checkNothingLeft reports any box or secret of this run that outlived its own
// test's cleanup, and deletes it.
func checkNothingLeft() error {
	home, err := os.MkdirTemp("", "discobox-e2e-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(home) //nolint:errcheck // An empty directory of the system's temporary ones.
	c := testcli.New(suite.bin, home, suite.server)
	names, err := deleteSecrets(c, personName(suite.id)+"-")
	for _, name := range names {
		err = errors.Join(err, fmt.Errorf("secret %s was left behind", name))
	}
	return errors.Join(err, checkNoBoxLeft(c))
}

func checkNoBoxLeft(c testcli.Client) error {
	out, err := c.Output("-o", "json", "ls", "--archived", "--tag", cleanupTag)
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
			_, err := deleteBoxes(c, cleanupTag+"="+tag)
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
