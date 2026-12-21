package sandboxruntime

import (
	"context"
	"testing"
	"time"

	"github.com/discobox-ai/discobox/pkg/sourcecache"
)

// A create's source pull waits for the create to stage the box's proxy
// policy before it reads the box's bindings (ADR 26-12-21-520 §2), and is not
// left waiting by a create that ends without staging it.
func TestACreatesPullWaitsUntilTheCreateStages(t *testing.T) {
	for _, stages := range []bool{true, false} {
		staged := make(chan struct{})
		release := make(chan struct{})
		pulled := make(chan time.Time, 1)
		pull := func(ctx context.Context) (map[string]sourcecache.Delivery, error) {
			if err := AwaitStaged(ctx); err != nil {
				return nil, err
			}
			pulled <- time.Now()
			return nil, nil
		}
		var stagedAt time.Time
		create := func(ctx context.Context) (*Sandbox, error) {
			select {
			case <-pulled:
				t.Errorf("stages=%v: the pull ran before the create staged", stages)
			case <-time.After(50 * time.Millisecond):
			}
			stagedAt = time.Now()
			if stages {
				markStaged(ctx)
				close(staged)
				<-release
			}
			return &Sandbox{}, nil
		}
		done := make(chan struct{})
		go func() {
			defer close(done)
			if _, err := withSourcePull(WithSourcePull(context.Background(), pull), create); err != nil {
				t.Errorf("withSourcePull: %v", err)
			}
		}()
		if stages {
			<-staged
			select {
			case at := <-pulled:
				if at.Before(stagedAt) {
					t.Fatalf("the pull ran before the create staged")
				}
				pulled <- at
			case <-time.After(5 * time.Second):
				t.Fatal("the pull did not run once the create staged")
			}
			close(release)
		}
		<-done
	}
	if err := AwaitStaged(context.Background()); err != nil {
		t.Fatalf("a pull no create runs beside waited: %v", err)
	}
}

// A bound pull's Git sends the username each forge takes with a token.
func TestABoundPullsUsernameIsTheForgesOwn(t *testing.T) {
	for host, want := range map[string]string{
		"github.com":      "x-access-token",
		"GitLab.com":      "oauth2",
		"bitbucket.org":   "x-token-auth",
		"git.example.com": "x-access-token",
	} {
		if got := gitPullUsername(host); got != want {
			t.Errorf("gitPullUsername(%q) = %q, want %q", host, got, want)
		}
	}
}
