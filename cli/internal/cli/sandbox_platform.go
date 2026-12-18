package cli

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"runtime"
	"strings"
	"sync"

	apiclientgen "github.com/discobox-ai/discobox/api/gen"
	apimodel "github.com/discobox-ai/discobox/api/model"
	"github.com/discobox-ai/discobox/cli/internal/sandboxcreate"
	"github.com/discobox-ai/discobox/pkg/platform"
	"github.com/discobox-ai/discobox/pkg/sandboxpath"
)

// undeclaredPlatform is what a discobox or a pool that has declared no platform
// is taken to run, for judging paths in it and for nothing else: Linux. A
// platform is undeclared on a discobox or pool from before platforms were
// recorded, every one of which is a Linux container, and on a pool whose agent
// has not reported yet. Only the OS is read; the architecture spells no path
// differently.
var undeclaredPlatform = platform.Platform{OS: "linux", Arch: runtime.GOARCH}

// declaredPlatform reads a platform as the API spells it, taking an undeclared
// or unreadable one as undeclaredPlatform.
func declaredPlatform(spelled string) platform.Platform {
	p, err := platform.Parse(spelled)
	if err != nil || p.IsZero() {
		return undeclaredPlatform
	}
	return p
}

// sandboxPaths is the path rules of an existing discobox: its own platform's
// (ADR 0145 §6).
func sandboxPaths(sandbox *apimodel.Sandbox) sandboxpath.Paths {
	return sandboxpath.For(declaredPlatform(sandbox.Platform.Or("")))
}

// newSandboxPlacement is the pool a new discobox goes on and the platform that
// pool hosts, which every path the create places in the discobox is judged by.
//
// pool is what --pool named — an ID, a short ID, or a name — and is resolved to
// the pool's ID, which the create then asks for. Empty leaves placement to the
// server, which puts a discobox on the project's default pool, so that is the
// pool whose platform is read; the ID stays empty, because the server's answer
// is the one that counts. With neither a named nor a default pool, explain
// how to place the box before sending a create the server would reject.
//
// A discobox creating another reads its project's pools but not the project
// (ADR 26-11-23-743 §1), so a pool it names resolves and is read as a
// person's is, and with no --pool the project's read is refused (403). It then
// creates on the default pool with undeclaredPlatform, as every create did
// before a platform was read, and as the SSH sync after it goes ahead without
// the sync. A server that refuses the pool's read too (one from before a
// discobox could read pools) refuses a pool the caller named instead: that
// pool is a choice of platform, and paths placed for a guessed one would name
// places the discobox does not have.
func (a *App) newSandboxPlacement(ctx context.Context, client *apiclientgen.Client, projectID, pool string, getProject func() (*apimodel.Project, error)) (string, platform.Platform, error) {
	pool = strings.TrimSpace(pool)
	poolID, p, err := a.readNewSandboxPlacement(ctx, client, projectID, pool, getProject)
	var refused *plainStatusError
	if errors.As(err, &refused) && refused.code == http.StatusForbidden {
		if pool != "" {
			return "", platform.Platform{}, fmt.Errorf("--pool %s: the server refuses this caller a read of the pool, so what platform the discobox would run on is unknown; leave --pool out to create on the project's default pool", pool)
		}
		return "", undeclaredPlatform, nil
	}
	return poolID, p, err
}

// newSandboxSettings is what a prompt create reads from the server before it
// can be built: where it is placed and the platform there
// (newSandboxPlacement), and the project's skills sources (projectSkills)
// unless it leaves them out. Neither read waits on the other, and both stand
// between Enter and the create, so they are made at once. A failed placement
// is the error reported when both fail, as it was when they ran in turn.
func (a *App) newSandboxSettings(ctx context.Context, client *apiclientgen.Client, projectID, pool string, withProjectSkills bool, getProject func() (*apimodel.Project, error), opts *sandboxcreate.PromptOptions) error {
	var skills []sandboxcreate.SkillsRepository
	var skillsErr error
	var wg sync.WaitGroup
	if withProjectSkills {
		wg.Go(func() { skills, skillsErr = projectSkills(ctx, client, projectID) })
	}
	poolID, p, err := a.newSandboxPlacement(ctx, client, projectID, pool, getProject)
	wg.Wait()
	if err != nil {
		return err
	}
	if skillsErr != nil {
		return skillsErr
	}
	opts.PoolID, opts.Platform, opts.ProjectSkills = poolID, p, skills
	return nil
}

func (a *App) readNewSandboxPlacement(ctx context.Context, client *apiclientgen.Client, projectID, pool string, getProject func() (*apimodel.Project, error)) (string, platform.Platform, error) {
	var poolID, lookup string
	if pool != "" {
		resolved, err := a.resolvePoolID(ctx, client, projectID, pool)
		if err != nil {
			return "", platform.Platform{}, err
		}
		poolID, lookup = resolved, resolved
	} else {
		project, err := getProject()
		if err != nil {
			return "", platform.Platform{}, err
		}
		lookup = project.DefaultPoolId.Or("")
		if lookup == "" {
			return "", platform.Platform{}, missingPoolError(ctx, client, projectID)
		}
	}
	res, err := client.GetPool(ctx, apiclientgen.GetPoolParams{ProjectId: projectID, PoolId: lookup})
	if err != nil {
		return "", platform.Platform{}, err
	}
	found, err := expectResponse[apimodel.Pool](res)
	if err != nil {
		return "", platform.Platform{}, err
	}
	return poolID, declaredPlatform(found.Platform.Or("")), nil
}

// The project read tells us there is no default, but not whether there are
// pools to choose from. List them only to tailor the advice. A refused list
// must not be mistaken for the refused project read that allows a create.
func missingPoolError(ctx context.Context, client *apiclientgen.Client, projectID string) error {
	const create = "a project admin can run discobox admin provider ls, then discobox admin pool create <name> --provider <provider> --project <project>"
	res, err := client.ListPools(ctx, apiclientgen.ListPoolsParams{ProjectId: projectID})
	body, ok := res.(*apimodel.ListPoolsBody)
	if err != nil || !ok {
		return fmt.Errorf("%w. Pass --pool <pool> for this box. If there are no pools, %s", sandboxcreate.ErrPoolsUnknown, create)
	}
	if len(body.GetPools()) == 0 {
		return fmt.Errorf("%w. To add one, %s. Then pass --pool <name> for this box or set the project default with discobox admin pool set-default <name> --project <project>", sandboxcreate.ErrNoPools, create)
	}
	return fmt.Errorf("%w. Pass --pool <pool> for this box. A project admin can run discobox admin pool set-default <pool> --project <project>", sandboxcreate.ErrNoDefaultPool)
}
