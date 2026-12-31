package upgrade

import (
	"errors"
	"fmt"
	"testing"
)

// The four phases run in this order, which is the order go test finds them in.

func TestPreUpgrade(t *testing.T) {
	p := begin(t, 0)
	p.step(t, "Both releases are found, and the one to upgrade from is the older one", findReleases)
	p.step(t, "The release manifests of both releases download", downloadManifests)
	p.step(t, "The install script installs the old release", func() error {
		return suite.server.install(&suite.from)
	})
	p.step(t, "Running `discobox ls` starts the old server, which reports ready", func() error {
		if err := suite.server.launch(); err != nil {
			return err
		}
		return suite.server.waitSettled(suite.from.version)
	})
	p.setUp(t)
	p.step(t, "The containers and files are recorded before the upgrade", record)
}

func TestUpgrade(t *testing.T) {
	p := begin(t, 1)
	p.step(t, "The install script installs the new release over the old one", func() error {
		return suite.server.install(&suite.to)
	})
	p.step(t, "Running `discobox ls` replaces the old server with the new one", func() error {
		return suite.server.replace()
	})
	p.step(t, "The new server reports ready with every pool upgraded", func() error {
		return suite.server.waitSettled(suite.to.version)
	})
}

func TestPostUpgrade(t *testing.T) {
	p := begin(t, 2)
	p.verify(t)
	// Before box 1 is restarted, which starts its installs again.
	p.each(t, "Every tool of a box made before the upgrade is installed in the end", "box", (*box).toolsInstalled)
	p.each(t, "A new box made after the upgrade starts and runs a command", "pool", func(b *box) error {
		if !b.pool.usable {
			return notUsable{fmt.Sprintf("pool %d is not ready", b.pool.n)}
		}
		made := &box{n: b.n, name: fmt.Sprintf("new-%d", b.n), pool: b.pool}
		if err := made.create(); err != nil {
			return err
		}
		if err := poll(readyLimit, fmt.Sprintf("the new box %s", made.id), "running", made.displayState); err != nil {
			return err
		}
		got, err := made.exec("", "echo new-box-works")
		if err != nil {
			return err
		}
		if want := "new-box-works\n"; got != want {
			return fmt.Errorf("the command in the new box printed %q, want %q", got, want)
		}
		return nil
	})
}

func TestBoxUpgrade(t *testing.T) {
	p := begin(t, 3)
	p.step(t, "Stopping and starting a box moves it to the new release (box 1)", func() error {
		return suite.boxes[0].upgrade()
	})
	// Box 2 is verified as well, since restarting box 1 must not touch it.
	p.verify(t)
	p.step(t, "Every tool of the restarted box is installed in the end (box 1)", suite.boxes[0].toolsInstalled)
}

// upgrade restarts the box, which rebuilds its container on the running
// release, and records the new container.
func (b *box) upgrade() error {
	// Empty for a box whose agent is of v0.20.0 or older, which does not say
	// when it started. The new agent does (checkVersions), so the wait below
	// still ends only once the box runs it.
	_, before, err := suite.cli.Readiness(b.id)
	if err != nil {
		return err
	}
	if err := run("admin", "box", "stop", b.id); err != nil {
		return err
	}
	b.usable = false
	if err := poll(waitLimit, "the stopped box", "stopped", b.displayState); err != nil {
		return err
	}
	if err := run("admin", "box", "start", b.id); err != nil {
		return err
	}
	if err := poll(readyLimit, "the started box", "ready", suite.cli.Restarted(b.id, before)); err != nil {
		return err
	}
	old := b.container.ID
	if b.container, err = b.find(); err != nil {
		return err
	}
	b.usable = true
	var got struct {
		Config  struct{ Bundle, PlatformBundle string }
		Runtime struct {
			Upgrade struct {
				Available bool
				Reason    string
			}
		}
	}
	if err := getJSON(&got, "admin", "box", "get", b.id); err != nil {
		return err
	}
	var problems []error
	if b.container.ID == old {
		problems = append(problems, fmt.Errorf("the box's container = %s, the one from before the restart, want a new one", old))
	}
	if want := suite.to.manifest.Bundles.Harnesses[harness]; got.Config.Bundle != want {
		problems = append(problems, fmt.Errorf("the box's harness bundle = %q, want %q", got.Config.Bundle, want))
	}
	if want := suite.to.manifest.Bundles.Platform; got.Config.PlatformBundle != want {
		problems = append(problems, fmt.Errorf("the box's platform bundle = %q, want %q", got.Config.PlatformBundle, want))
	}
	if got.Runtime.Upgrade.Available {
		problems = append(problems, fmt.Errorf("the box's runtime.upgrade.available = true (%s), want it not to be", got.Runtime.Upgrade.Reason))
	}
	return errors.Join(problems...)
}
