package upgrade

import (
	"errors"
	"fmt"
	"sync"
	"testing"

	"github.com/discobox-ai/discobox/test/e2e/testcli"
)

// check is one thing that must survive the upgrade. Its setup runs before the
// upgrade. Its verify runs after the upgrade, and again after a box is
// upgraded.
type check struct {
	setupName, verifyName string
	// about is what a failure names: "pool" or "box".
	about string
	// needsBox skips verify for a box that is not running, which boxesCheck or
	// the box's restart has already failed for. The recording before the upgrade
	// verifies these checks first.
	needsBox      bool
	setup, verify func(b *box) error
}

// checks is every check, in the order they run in.
var checks = []check{poolsCheck, boxesCheck, loginCheck, settingsCheck, filesCheck, skillCheck, internetCheck}

// The phases, in order. Each runs only if the one before it passed.
var phases = []*phase{
	{name: "Pre-upgrade", stops: true},
	{name: "Upgrade", stops: true},
	{name: "Post-upgrade"},
	{name: "Box upgrade"},
}

// phase is one part of the run and how it went.
type phase struct {
	name string
	// stops says that the phase's first failure ends it. A phase without it
	// goes on, to say everything that is wrong.
	stops bool

	mu       sync.Mutex
	ran      bool
	skipped  string
	failures []failure
}

// failure is a test that failed: its sentence, and what it got and wanted.
type failure struct {
	test string
	err  error
}

// notUsable is returned for a check that can't be made, because of something
// that already failed.
type notUsable struct{ why string }

func (e notUsable) Error() string { return e.why }

// begin starts the phase, or skips the test when the phase before did not pass.
// The phase's logs are collected when it ends.
func begin(t *testing.T, i int) *phase {
	t.Helper()
	p := phases[i]
	if !suite.live {
		return p
	}
	if last, ok := t.Deadline(); ok {
		suite.end = last.Add(-cleanupReserve)
	}
	if i > 0 && !phases[i-1].passed() {
		p.skipped = phases[i-1].name + " failed"
		if before := phases[i-1]; before.skipped != "" {
			p.skipped = before.skipped
		} else if !before.ran {
			p.skipped = before.name + " did not run"
		}
		t.Skip("skipped: " + p.skipped)
	}
	p.ran = true
	t.Cleanup(func() { collectLogs(p.name) })
	return p
}

func (p *phase) passed() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.ran && len(p.failures) == 0
}

// step runs one test, named with a sentence.
func (p *phase) step(t *testing.T, name string, do func() error) {
	t.Helper()
	t.Run(name, func(t *testing.T) {
		if err := testcli.CheckName(t.Name()); err != nil {
			t.Fatal(err)
		}
		if !suite.live {
			t.Skipf("%s is not set: `go tool task ci:e2e:upgrade` runs this", toEnv)
		}
		if p.stops && !p.passed() {
			t.Skip("an earlier step of this phase failed")
		}
		err := checkTime()
		if err == nil {
			err = do()
		}
		if why, ok := errors.AsType[notUsable](err); ok {
			t.Skip(why.why)
		}
		if err != nil {
			p.mu.Lock()
			p.failures = append(p.failures, failure{test: name, err: err})
			p.mu.Unlock()
			t.Fatal(err)
		}
	})
}

// each runs a test for every one of the boxes, or for their pools, at the same
// time.
func (p *phase) each(t *testing.T, name, about string, do func(b *box) error) {
	t.Helper()
	var tests sync.WaitGroup
	for _, b := range suite.boxes {
		tests.Go(func() {
			p.step(t, fmt.Sprintf("%s (%s %d)", name, about, b.n), func() error { return do(b) })
		})
	}
	tests.Wait()
}

func (p *phase) setUp(t *testing.T) {
	t.Helper()
	for _, c := range checks {
		p.each(t, c.setupName, c.about, c.setup)
	}
}

func (p *phase) verify(t *testing.T) {
	t.Helper()
	for _, c := range checks {
		p.each(t, c.verifyName, c.about, func(b *box) error {
			if c.needsBox && !b.usable {
				return notUsable{fmt.Sprintf("box %d is not running", b.n)}
			}
			return c.verify(b)
		})
	}
}
