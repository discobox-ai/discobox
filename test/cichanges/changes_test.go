// Package cichanges_test checks how CI decides a pull request changes only
// docs/: scripts/ci-changes.sh's answer, and that every job of the CI
// workflow waits on it; which end-to-end tests scripts/e2e-changes.sh chooses,
// and that the E2E CLI workflow runs those; each workflow's concurrency group
// and cancellation; and where the live run's provider keys may be.
package cichanges_test

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// Each case is a pull request: a base commit, then one commit of changes,
// merged the way GitHub's refs/pull/N/merge is, and the script run on that
// merge commit as the changes job runs it.
func TestChanges(t *testing.T) {
	for _, tc := range []struct {
		name  string
		event string
		pr    func(t *testing.T, dir string)
		want  string
	}{
		{"docs only", "pull_request", func(t *testing.T, dir string) {
			write(t, dir, "docs/adr/new.md", "new\n")
			write(t, dir, "docs/public/cli.md", "changed\n")
		}, "code=false"},
		{"code beside docs", "pull_request", func(t *testing.T, dir string) {
			write(t, dir, "docs/adr/new.md", "new\n")
			write(t, dir, "cli/main.go", "package main // changed\n")
		}, "code=true"},
		{"top-level Markdown is code", "pull_request", func(t *testing.T, dir string) {
			write(t, dir, "README.md", "changed\n")
		}, "code=true"},
		{"a design doc beside code is code", "pull_request", func(t *testing.T, dir string) {
			write(t, dir, "cli/DESIGN.md", "changed\n")
		}, "code=true"},
		{"a path that only starts with docs is code", "pull_request", func(t *testing.T, dir string) {
			write(t, dir, "docsite/index.md", "new\n")
		}, "code=true"},
		{"a file moved into docs/ counts where it was", "pull_request", func(t *testing.T, dir string) {
			git(t, dir, "mv", "cli/main.go", "docs/main.go")
		}, "code=true"},
		{"a file deleted outside docs/", "pull_request", func(t *testing.T, dir string) {
			git(t, dir, "rm", "-q", "cli/main.go")
		}, "code=true"},
		{"a push is never filtered", "push", func(t *testing.T, dir string) {
			write(t, dir, "docs/adr/new.md", "new\n")
		}, "code=true"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			checkScript(t, "ci-changes.sh", tc.event, func(t *testing.T, dir string) {
				write(t, dir, "cli/main.go", "package main\n")
				write(t, dir, "docs/adr/old.md", "old\n")
			}, tc.pr, tc.want)
		})
	}
}

// Each case is a pull request merged as GitHub merges it, and what
// scripts/e2e-changes.sh chooses for it: the end-to-end tests, and whether they
// run against the published main build or a build of the pull request's source.
func TestE2EChanges(t *testing.T) {
	const dir = "test/e2e/cli/"
	command := func(name string) string {
		return "package cli\n\nfunc " + name + "(t *testing.T) {\n}\n"
	}
	for _, tc := range []struct {
		name  string
		event string
		pr    func(t *testing.T, repo string)
		want  string
	}{
		{"no end-to-end test", "pull_request", func(t *testing.T, repo string) {
			write(t, repo, "cli/main.go", "package main // changed\n")
			write(t, repo, "test/e2e/ci.py", "# changed\n")
		}, "run=\nbuild=source"},
		{"a changed command", "pull_request", func(t *testing.T, repo string) {
			write(t, repo, dir+"send_test.go", command("TestSend")+"// changed\n")
		}, "run=^(TestSend)$\nbuild=published"},
		{"a changed command and a new one of two words", "pull_request", func(t *testing.T, repo string) {
			write(t, repo, dir+"send_test.go", command("TestSend")+"// changed\n")
			write(t, repo, dir+"new_key_test.go", command("TestNewKey"))
		}, "run=^(TestNewKey|TestSend)$\nbuild=published"},
		{"a helper file, though it has tests of its own", "pull_request", func(t *testing.T, repo string) {
			write(t, repo, dir+"box_test.go", command("TestABoxHelperWorks")+"// changed\n")
			write(t, repo, dir+"main_test.go", "package cli\n\nfunc TestMain(m *testing.M) {\n}\n")
		}, "run=\nbuild=published"},
		{"a deleted command", "pull_request", func(t *testing.T, repo string) {
			git(t, repo, "rm", "-q", dir+"send_test.go")
		}, "run=\nbuild=published"},
		{"a renamed command", "pull_request", func(t *testing.T, repo string) {
			git(t, repo, "rm", "-q", dir+"send_test.go")
			write(t, repo, dir+"type_test.go", command("TestType"))
		}, "run=^(TestType)$\nbuild=published"},
		{"a file elsewhere under test/e2e", "pull_request", func(t *testing.T, repo string) {
			write(t, repo, "test/e2e/other/send_test.go", command("TestSend"))
			write(t, repo, dir+"deeper/send_test.go", command("TestSend"))
		}, "run=\nbuild=published"},
		{"a changed command and its documentation", "pull_request", func(t *testing.T, repo string) {
			write(t, repo, dir+"send_test.go", command("TestSend")+"// changed\n")
			write(t, repo, "docs/public/cli.md", "changed\n")
			write(t, repo, "REVIEW.md", "changed\n")
		}, "run=^(TestSend)$\nbuild=published"},
		{"a changed command and the code it tests", "pull_request", func(t *testing.T, repo string) {
			write(t, repo, dir+"send_test.go", command("TestSend")+"// changed\n")
			write(t, repo, "cli/main.go", "package main // changed\n")
		}, "run=^(TestSend)$\nbuild=source"},
		{"a changed command and a new directory of code", "pull_request", func(t *testing.T, repo string) {
			write(t, repo, dir+"send_test.go", command("TestSend")+"// changed\n")
			write(t, repo, "brand-new/image/Dockerfile", "FROM scratch\n")
		}, "run=^(TestSend)$\nbuild=source"},
		{"a changed command and Markdown that a program embeds", "pull_request", func(t *testing.T, repo string) {
			write(t, repo, dir+"send_test.go", command("TestSend")+"// changed\n")
			write(t, repo, "cli/skill/SKILL.md", "changed\n")
		}, "run=^(TestSend)$\nbuild=source"},
		{"a changed command and code moved under test", "pull_request", func(t *testing.T, repo string) {
			write(t, repo, dir+"send_test.go", command("TestSend")+"// changed\n")
			git(t, repo, "mv", "cli/main.go", "test/main.go")
		}, "run=^(TestSend)$\nbuild=source"},
		{"a main build runs everything", "workflow_run", func(t *testing.T, repo string) {
			write(t, repo, "cli/main.go", "package main // changed\n")
		}, "run=.\nbuild=published"},
		{"a run by hand builds the commit it is started on", "workflow_dispatch", func(t *testing.T, repo string) {
			write(t, repo, dir+"send_test.go", command("TestSend")+"// changed\n")
		}, "run=.\nbuild=source"},
		{"the nightly run runs everything", "schedule", func(t *testing.T, repo string) {
			write(t, repo, "cli/main.go", "package main // changed\n")
		}, "run=.\nbuild=published"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			checkScript(t, "e2e-changes.sh", tc.event, func(t *testing.T, repo string) {
				write(t, repo, "cli/main.go", "package main\n")
				write(t, repo, dir+"box_test.go", command("TestABoxHelperWorks"))
				write(t, repo, dir+"send_test.go", command("TestSend"))
				write(t, repo, dir+"send_key_test.go", command("TestSendKey"))
			}, tc.pr, tc.want)
		})
	}
}

// A test function that the script can't find from its file's name would be left
// out of the pull request that changes it, with nothing to say so. This adds
// the repository's own test files in a pull request, and every function that
// has a test for a server, which is a t.Run named with a sentence, is chosen.
func TestE2EChangesFindsEveryCommand(t *testing.T) {
	paths, err := filepath.Glob("../../test/e2e/cli/*_test.go")
	if err != nil {
		t.Fatal(err)
	}
	files := map[string]string{}
	var functions []string
	for _, path := range paths {
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		// A checkout on Windows can have CRLF line endings.
		source := strings.ReplaceAll(string(data), "\r\n", "\n")
		files["test/e2e/cli/"+filepath.Base(path)] = source
		for _, function := range strings.Split(source, "\nfunc ")[1:] {
			name, _, _ := strings.Cut(function, "(")
			if strings.HasPrefix(name, "Test") && strings.Contains(function, "\n\tt.Run(\"") {
				functions = append(functions, name)
			}
		}
	}
	if len(functions) == 0 {
		t.Fatal("no end-to-end test found")
	}
	checkScript(t, "e2e-changes.sh", "pull_request", func(t *testing.T, repo string) {
		write(t, repo, "cli/main.go", "package main\n")
	}, func(t *testing.T, repo string) {
		for name, source := range files {
			write(t, repo, name, source)
		}
	}, "run=^("+strings.Join(functions, "|")+")$\nbuild=published")
}

// The run of a main build finds the newest one through curl, so this puts a
// curl of its own on the PATH: the first call is for the redirect to the newest
// build's page, and the second for that build's manifest.
func TestE2EMainBuild(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("requires a POSIX shell")
	}
	if _, err := exec.LookPath("jq"); err != nil {
		t.Skip("requires jq")
	}
	const (
		page   = "https://github.com/discobox-ai/discobox-main/releases/tag/"
		build  = "v0.20.1-main.5050.gfbcca67"
		commit = "fbcca6756e930435ab11531fbb68a2869f22310d"
	)
	for _, tc := range []struct {
		name, page, manifest string
		// want is empty when the script must fail.
		want string
	}{
		{"the newest build", page + build, `{"revision":"` + commit + `"}`, "version=" + build + "\nrevision=" + commit + "\n"},
		{"no build is published", "https://github.com/discobox-ai/discobox-main/releases", `{}`, ""},
		{"a release that is no main build", page + "v0.20.1", `{"revision":"` + commit + `"}`, ""},
		{"a manifest without a commit", page + build, `{}`, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bin := t.TempDir()
			fake := "#!/bin/sh\ncase \"$*\" in\n*/releases/latest) printf %s '" + tc.page + "' ;;\n" +
				"*/releases/download/" + build + "/discobox-manifest-linux-amd64.json) printf %s '" + tc.manifest + "' ;;\n*) exit 22 ;;\nesac\n"
			if err := os.WriteFile(filepath.Join(bin, "curl"), []byte(fake), 0o700); err != nil { //nolint:gosec // G306: a script has to be executable.
				t.Fatal(err)
			}
			output := filepath.Join(t.TempDir(), "output")
			cmd := exec.CommandContext(t.Context(), "../../scripts/e2e-main-build.sh")
			cmd.Env = append(os.Environ(), "PATH="+bin+string(os.PathListSeparator)+os.Getenv("PATH"), "GITHUB_OUTPUT="+output)
			out, err := cmd.Output()
			if (err == nil) != (tc.want != "") || string(out) != tc.want {
				t.Fatalf("printed %q with error %v, want %q", out, err, tc.want)
			}
			written, err := os.ReadFile(output)
			if err != nil && !os.IsNotExist(err) {
				t.Fatal(err)
			}
			if string(written) != tc.want {
				t.Errorf("wrote %q to GITHUB_OUTPUT, want %q", written, tc.want)
			}
		})
	}
}

// A pull request runs only the tests the script chose, and no job but the one
// that chooses when it chose none. Main runs them all, after each main build and
// nightly, with the tests of the commit the build was made from. A later build
// never cancels a run of main's, nor does one that published nothing take the
// place of a run that waits.
func TestE2EWorkflowRunsTheChosenTests(t *testing.T) {
	data, err := os.ReadFile("../../.github/workflows/e2e-cli.yml")
	if err != nil {
		t.Fatal(err)
	}
	var workflow struct {
		On struct {
			PullRequest struct {
				Paths []string `yaml:"paths"`
			} `yaml:"pull_request"`
			Push        any `yaml:"push"`
			WorkflowRun struct {
				Workflows []string `yaml:"workflows"`
				Types     []string `yaml:"types"`
				Branches  []string `yaml:"branches"`
			} `yaml:"workflow_run"`
			Schedule []map[string]string `yaml:"schedule"`
		} `yaml:"on"`
		Concurrency struct {
			Group            string `yaml:"group"`
			CancelInProgress any    `yaml:"cancel-in-progress"`
		} `yaml:"concurrency"`
		Jobs map[string]struct {
			Needs any    `yaml:"needs"`
			If    string `yaml:"if"`
			Steps []struct {
				With map[string]any `yaml:"with"`
			} `yaml:"steps"`
		} `yaml:"jobs"`
	}
	if err := yaml.Unmarshal(data, &workflow); err != nil {
		t.Fatal(err)
	}
	if got, want := strings.Join(workflow.On.PullRequest.Paths, ","), "test/e2e/cli/*_test.go"; got != want {
		t.Errorf("a pull request runs it for %q, want %q", got, want)
	}
	if workflow.On.Push != nil {
		t.Errorf("a push runs it (%v), but the push's build is not published yet", workflow.On.Push)
	}
	// GitHub matches the workflow to wait for by its name, and says nothing when
	// none has that name.
	var mainBuild struct {
		Name string `yaml:"name"`
	}
	data, err = os.ReadFile("../../.github/workflows/main-build.yml")
	if err != nil {
		t.Fatal(err)
	}
	if err := yaml.Unmarshal(data, &mainBuild); err != nil {
		t.Fatal(err)
	}
	after := workflow.On.WorkflowRun
	if strings.Join(after.Workflows, ",") != mainBuild.Name || strings.Join(after.Types, ",") != "completed" || strings.Join(after.Branches, ",") != "main" {
		t.Errorf("it runs after %v of %v on %v, want completed of %q on main", after.Types, after.Workflows, after.Branches, mainBuild.Name)
	}
	if want := "(github.event_name == 'workflow_run' && github.event.workflow_run.conclusion != 'success') && github.run_id || "; !strings.Contains(workflow.Concurrency.Group, want) {
		t.Errorf("concurrency group %q lacks %q", workflow.Concurrency.Group, want)
	}
	if got, want := workflow.Jobs["choose"].If, "github.event_name != 'workflow_run' || github.event.workflow_run.conclusion == 'success'"; got != want {
		t.Errorf("the choose job runs if %q, want %q", got, want)
	}
	if len(workflow.On.Schedule) != 1 {
		t.Errorf("it has %d schedules, want the nightly one", len(workflow.On.Schedule))
	}
	if got, want := fmt.Sprint(workflow.Concurrency.CancelInProgress), "${{ github.event_name == 'pull_request' }}"; got != want {
		t.Errorf("cancel-in-progress %q, want %q", got, want)
	}
	job := workflow.Jobs["e2e-cli"]
	if job.Needs != "choose" || job.If != "needs.choose.outputs.run != ''" {
		t.Errorf("the tests' job needs %v and runs if %q, want choose and its answer not empty", job.Needs, job.If)
	}
	target, ref := "", ""
	for _, step := range job.Steps {
		if value, ok := step.With["ref"]; ok {
			ref = fmt.Sprint(value)
		}
		if value, ok := step.With["target"]; ok {
			target = fmt.Sprint(value)
		}
	}
	if want := "ci:e2e:cli RUN=${{ needs.choose.outputs.run }} VERSION=${{ needs.choose.outputs.version }}"; target != want {
		t.Errorf("the tests' job runs %q, want %q", target, want)
	}
	if want := "${{ github.event_name != 'pull_request' && needs.choose.outputs.revision || '' }}"; ref != want {
		t.Errorf("the tests' job checks out %q, want %q", ref, want)
	}
}

// A job added to CI later runs on a docs-only pull request unless it is gated
// like the others; this makes that a decision rather than an omission.
func TestEveryJobWaitsOnChanges(t *testing.T) {
	data, err := os.ReadFile("../../.github/workflows/ci.yml")
	if err != nil {
		t.Fatal(err)
	}
	var workflow struct {
		On struct {
			MergeGroup struct {
				Types []string `yaml:"types"`
			} `yaml:"merge_group"`
		} `yaml:"on"`
		Jobs map[string]struct {
			Needs any    `yaml:"needs"`
			If    string `yaml:"if"`
		} `yaml:"jobs"`
	}
	if err := yaml.Unmarshal(data, &workflow); err != nil {
		t.Fatal(err)
	}
	if types := workflow.On.MergeGroup.Types; len(types) != 1 || types[0] != "checks_requested" {
		t.Errorf("CI merge_group types = %v, want [checks_requested]", types)
	}
	changes, ok := workflow.Jobs["changes"]
	if !ok {
		t.Fatal("ci.yml has no changes job")
	}
	// Main pushes and merge groups skip change detection and run the code checks.
	// Unrelated label events skip change detection and all dependent jobs.
	if want := "github.event_name == 'pull_request' && (github.event.action != 'labeled' || github.event.label.name == 'macos')"; changes.If != want {
		t.Errorf("job changes runs if %q, want %q", changes.If, want)
	}
	for name, job := range workflow.Jobs {
		// A failed changes job leaves its output empty, so the job runs.
		// A skipped changes job also allows pushes and merge groups through.
		want := "${{ !cancelled() && needs.changes.outputs.code != 'false' && (github.event_name != 'pull_request' || needs.changes.result != 'skipped') }}" //nolint:misspell // GitHub's expression function is spelled cancelled().
		switch name {
		case "changes":
			continue
		case "docs":
			want = "needs.changes.outputs.code == 'false'"
		case "darwin", "darwin-test":
			// macOS bills at 20x: a pull request runs these only with the
			// `macos` label. Main pushes and merge groups always run them.
			want = "${{ !cancelled() && needs.changes.outputs.code != 'false' && (github.event_name != 'pull_request' || (needs.changes.result != 'skipped' && contains(github.event.pull_request.labels.*.name, 'macos'))) }}" //nolint:misspell // GitHub's expression function is spelled cancelled().
		}
		if job.Needs != "changes" {
			t.Errorf("job %s needs %v, want changes", name, job.Needs)
		}
		if job.If != want {
			t.Errorf("job %s runs if %q, want %q", name, job.If, want)
		}
	}
}

// Every workflow's concurrency keeps two rules. A pull_request event on a
// merged PR (a label added after the merge) has the base branch as
// github.ref, so a PR run keyed on the ref joined main's group and canceled
// main's push run (#1271): a PR's runs are keyed on its number. And a tag's
// run publishes, so nothing may cancel it, in progress or pending.
func TestWorkflowConcurrency(t *testing.T) {
	const prKey = "github.event.pull_request.number || github.ref"
	const tagSafe = "${{ !startsWith(github.ref, 'refs/tags/') }}"
	paths, err := filepath.Glob("../../.github/workflows/*.yml")
	if err != nil {
		t.Fatal(err)
	}
	if len(paths) == 0 {
		t.Fatal("no workflows found")
	}
	for _, path := range paths {
		name := filepath.Base(path)
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		// `on` as a map, so a bare `pull_request:` (a null value) still
		// counts as present.
		var workflow struct {
			On          map[string]yaml.Node `yaml:"on"`
			Concurrency struct {
				Group            string `yaml:"group"`
				CancelInProgress any    `yaml:"cancel-in-progress"`
			} `yaml:"concurrency"`
		}
		if err := yaml.Unmarshal(data, &workflow); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		var push struct {
			Tags []string `yaml:"tags"`
		}
		if node, ok := workflow.On["push"]; ok {
			if err := node.Decode(&push); err != nil {
				t.Fatalf("%s: on.push: %v", name, err)
			}
		}
		group := workflow.Concurrency.Group
		cancel := fmt.Sprint(workflow.Concurrency.CancelInProgress)
		if _, ok := workflow.On["pull_request"]; ok && strings.Contains(group, "github.ref") && !strings.Contains(group, prKey) {
			t.Errorf("%s: concurrency group %q keys a pull request's runs on github.ref; key them on %q", name, group, prKey)
		}
		if len(push.Tags) > 0 {
			if cancel != "false" && cancel != tagSafe {
				t.Errorf("%s: a tag runs it, but cancel-in-progress is %q; want false or %q", name, cancel, tagSafe)
			}
			// A newer run replaces a pending one whatever
			// cancel-in-progress says, so each tag needs a group of its own.
			if !strings.Contains(group, "github.ref") {
				t.Errorf("%s: a tag runs it, but its concurrency group %q is not per ref", name, group)
			}
		}
	}
}

// CI cancels every superseded run, main's included: only main's newest
// commit needs checking, and a run waiting on a macOS runner must not hold
// main's group while the pushes behind it are replaced unrun (#1272). That is
// safe only because no tag runs it.
func TestCICancelsSupersededRuns(t *testing.T) {
	data, err := os.ReadFile("../../.github/workflows/ci.yml")
	if err != nil {
		t.Fatal(err)
	}
	var workflow struct {
		On struct {
			Push struct {
				Tags []string `yaml:"tags"`
			} `yaml:"push"`
		} `yaml:"on"`
		Concurrency struct {
			Group            string `yaml:"group"`
			CancelInProgress any    `yaml:"cancel-in-progress"`
		} `yaml:"concurrency"`
	}
	if err := yaml.Unmarshal(data, &workflow); err != nil {
		t.Fatal(err)
	}
	// An ignored label run must leave both active and pending CI alone.
	if want := "ci-${{ (github.event.action == 'labeled' && github.event.label.name != 'macos') && format('ignored-{0}', github.run_id) || github.event.pull_request.number || github.ref }}"; workflow.Concurrency.Group != want {
		t.Errorf("concurrency group %q, want %q", workflow.Concurrency.Group, want)
	}
	if got := fmt.Sprint(workflow.Concurrency.CancelInProgress); got != "true" {
		t.Errorf("cancel-in-progress %q, want true", got)
	}
	if len(workflow.On.Push.Tags) > 0 {
		t.Errorf("ci.yml runs on tags %v, and cancels in progress", workflow.On.Push.Tags)
	}
}

// A main build publishes, so it is never canceled in progress, and its runs
// share one group so a newer green commit replaces a pending build rather than
// queueing behind it. Only a run that builds joins that group: CI's own
// canceled runs on main complete too, and in the shared group each would
// replace a pending build and then skip it.
func TestMainBuildCoalescesOnlyBuildingRuns(t *testing.T) {
	data, err := os.ReadFile("../../.github/workflows/main-build.yml")
	if err != nil {
		t.Fatal(err)
	}
	var workflow struct {
		On struct {
			WorkflowRun struct {
				Workflows []string `yaml:"workflows"`
				Branches  []string `yaml:"branches"`
			} `yaml:"workflow_run"`
		} `yaml:"on"`
		Concurrency struct {
			Group            string `yaml:"group"`
			CancelInProgress any    `yaml:"cancel-in-progress"`
		} `yaml:"concurrency"`
		Jobs map[string]struct {
			If string `yaml:"if"`
		} `yaml:"jobs"`
	}
	if err := yaml.Unmarshal(data, &workflow); err != nil {
		t.Fatal(err)
	}
	if got := fmt.Sprint(workflow.Concurrency.CancelInProgress); got != "false" {
		t.Errorf("cancel-in-progress %q, want false", got)
	}
	group := workflow.Concurrency.Group
	const gate = "github.event.workflow_run.conclusion == 'success' && github.event.workflow_run.event == 'push'"
	// A dispatch from another branch builds nothing, so it must not join
	// the group either.
	const dispatch = "github.event_name == 'workflow_dispatch' && github.ref == 'refs/heads/main'"
	for _, want := range []string{gate, dispatch, "'main-build'", "github.run_id"} {
		if !strings.Contains(group, want) {
			t.Errorf("concurrency group %q lacks %q", group, want)
		}
	}
	for _, want := range []string{gate, dispatch} {
		if !strings.Contains(workflow.Jobs["version"].If, want) {
			t.Errorf("the version job's if %q does not gate on %q", workflow.Jobs["version"].If, want)
		}
	}
	if got := workflow.On.WorkflowRun; strings.Join(got.Workflows, ",") != "CI" || strings.Join(got.Branches, ",") != "main" {
		t.Errorf("runs after %v on %v, want CI on main", got.Workflows, got.Branches)
	}
}

// The upgrade test runs after every release that succeeded. GitHub matches the
// workflow to wait for by its name and says nothing when none has that name, so
// a renamed release workflow would end those runs without an error.
func TestUpgradeTestRunsAfterEachRelease(t *testing.T) {
	var release struct {
		Name string `yaml:"name"`
	}
	var upgrade struct {
		On struct {
			WorkflowRun struct {
				Workflows []string `yaml:"workflows"`
				Types     []string `yaml:"types"`
			} `yaml:"workflow_run"`
			Schedule []map[string]string `yaml:"schedule"`
		} `yaml:"on"`
		Jobs map[string]struct {
			If string `yaml:"if"`
		} `yaml:"jobs"`
	}
	for name, workflow := range map[string]any{"release.yml": &release, "e2e-upgrade.yml": &upgrade} {
		data, err := os.ReadFile("../../.github/workflows/" + name)
		if err != nil {
			t.Fatal(err)
		}
		if err := yaml.Unmarshal(data, workflow); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
	}
	after := upgrade.On.WorkflowRun
	if strings.Join(after.Workflows, ",") != release.Name || strings.Join(after.Types, ",") != "completed" {
		t.Errorf("e2e-upgrade.yml runs after %v of %v, want completed of %q", after.Types, after.Workflows, release.Name)
	}
	if len(upgrade.On.Schedule) != 1 {
		t.Errorf("e2e-upgrade.yml has %d schedules, want the nightly one", len(upgrade.On.Schedule))
	}
	if got, want := upgrade.Jobs["e2e-upgrade"].If, "github.event_name != 'workflow_run' || github.event.workflow_run.conclusion == 'success'"; got != want {
		t.Errorf("the job's if = %q, want %q", got, want)
	}
}

// checkScript runs a script of scripts/ on a pull request, a commit of base then
// one of pr, merged the way GitHub's refs/pull/N/merge is. It checks the line
// the script prints and writes to GITHUB_OUTPUT.
func checkScript(t *testing.T, name, event string, base, pr func(t *testing.T, dir string), want string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("requires a POSIX shell")
	}
	script, err := filepath.Abs("../../scripts/" + name)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	git(t, dir, "init", "-q", "-b", "main")
	base(t, dir)
	commit(t, dir, "base")
	// The base branch moves on after the PR branches off, so HEAD^1
	// differs from the PR's own parent, as it does on GitHub.
	git(t, dir, "checkout", "-q", "-b", "pr")
	pr(t, dir)
	commit(t, dir, "pr")
	git(t, dir, "checkout", "-q", "main")
	write(t, dir, "server/main.go", "package main\n")
	commit(t, dir, "main moves on")
	git(t, dir, "merge", "-q", "--no-ff", "-m", "merge", "pr")

	output := filepath.Join(t.TempDir(), "output")
	cmd := exec.CommandContext(t.Context(), script, event) //nolint:gosec // G204: a script of the repository's own, run on a fixture event name.
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GITHUB_OUTPUT="+output)
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("%s: %v", out, err)
	}
	if got := strings.TrimSpace(string(out)); got != want {
		t.Errorf("printed %q, want %q", got, want)
	}
	written, err := os.ReadFile(output)
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.TrimSpace(string(written)); got != want {
		t.Errorf("wrote %q to GITHUB_OUTPUT, want %q", got, want)
	}
}

func write(t *testing.T, dir, name, content string) {
	t.Helper()
	path := filepath.Join(dir, name)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func commit(t *testing.T, dir, message string) {
	t.Helper()
	git(t, dir, "add", "-A")
	git(t, dir, "commit", "-q", "-m", message)
}

func git(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), "git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(),
		"GIT_AUTHOR_NAME=test", "GIT_AUTHOR_EMAIL=test@example.com",
		"GIT_COMMITTER_NAME=test", "GIT_COMMITTER_EMAIL=test@example.com",
		"GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %s: %v\n%s", strings.Join(args, " "), err, out)
	}
}

// The live run's keys are in the environment of its own `run:` steps alone. A
// `uses:` step hands its environment to everything inside it, and the task
// action installs Nix there and may run its target twice.
func TestLiveProviderKeysReachOnlyRunSteps(t *testing.T) {
	data, err := os.ReadFile("../../.github/workflows/live-providers.yml")
	if err != nil {
		t.Fatal(err)
	}
	var workflow struct {
		Env  map[string]string `yaml:"env"`
		Jobs map[string]struct {
			Env   map[string]string `yaml:"env"`
			Steps []map[string]any  `yaml:"steps"`
		} `yaml:"jobs"`
	}
	if err := yaml.Unmarshal(data, &workflow); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(fmt.Sprint(workflow.Env), "secrets") {
		t.Errorf("the workflow's env holds a secret: %v", workflow.Env)
	}
	keyed := 0
	for name, job := range workflow.Jobs {
		if strings.Contains(fmt.Sprint(job.Env), "secrets") {
			t.Errorf("job %s's env holds a secret: %v", name, job.Env)
		}
		for i, step := range job.Steps {
			if !strings.Contains(fmt.Sprint(step), "secrets") {
				continue
			}
			keyed++
			if _, ok := step["run"]; !ok || step["uses"] != nil {
				t.Errorf("job %s step %d is not a run step, and holds a secret: %v", name, i, step)
			}
		}
	}
	if keyed == 0 {
		t.Error("no step holds a key, so this test checks nothing")
	}
}
