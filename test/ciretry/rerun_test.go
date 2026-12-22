package ciretry_test

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// The job and annotation are those of CI run 51106420644, attempt 1 (#2792).
func TestCIRerunsOnlyRunnersThatFailedToStart(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("requires a POSIX shell")
	}
	if _, err := exec.LookPath("jq"); err != nil {
		t.Skip("requires jq")
	}
	script, err := filepath.Abs("../../scripts/ci-rerun.sh")
	if err != nil {
		t.Fatal(err)
	}
	const (
		head    = "a10d47bd367ce9c8c466827f27a3536d4052b4cc"
		fault   = "Depot cache startup registration failed."
		green   = `{"id":1,"name":"check","conclusion":"success","steps":[{"name":"Set up job"}],"runner_name":"depot-a"}`
		skipped = `{"id":2,"name":"changes","conclusion":"skipped","steps":[],"runner_name":""}`
		noStart = `{"id":157814929600,"name":"darwin-test","conclusion":"failure","steps":[],"runner_name":"depot-8c2pcg4wlc"}`
		another = `{"id":4,"name":"darwin","conclusion":"failure","steps":[],"runner_name":"depot-ghg2p9pdbh"}`
		broken  = `{"id":5,"name":"test","conclusion":"failure","steps":[{"name":"Set up job"}],"runner_name":"depot-b"}`
		stopped = `{"id":6,"name":"windows","conclusion":"cancelled","steps":[],"runner_name":""}` //nolint:misspell // GitHub's conclusion is spelled cancelled.
	)
	type run struct {
		Path       string `json:"path"`
		Event      string `json:"event"`
		HeadBranch string `json:"head_branch"`
		Conclusion string `json:"conclusion"`
		RunAttempt int    `json:"run_attempt"`
		HeadSHA    string `json:"head_sha"`
	}
	for _, tc := range []struct {
		name string
		edit func(*run)
		// pages holds each page of the run's jobs.
		pages []string
		// annotations holds the message on each failed job, by job ID.
		annotations map[string]string
		newest      string
		rerun       bool
	}{
		{name: "one runner failed to start", pages: []string{green + "," + skipped + "," + noStart},
			annotations: map[string]string{"157814929600": fault}, rerun: true},
		{name: "two runners failed to start, on two pages", pages: []string{green + "," + noStart, another},
			annotations: map[string]string{"157814929600": fault, "4": fault}, rerun: true},
		{name: "a test failed beside it, on another page", pages: []string{noStart, broken},
			annotations: map[string]string{"157814929600": fault, "5": "Process completed with exit code 1."}},
		{name: "a job was canceled beside it", pages: []string{noStart + "," + stopped},
			annotations: map[string]string{"157814929600": fault, "6": fault}},
		{name: "a job with steps carries the annotation", pages: []string{broken},
			annotations: map[string]string{"5": fault}},
		{name: "no steps for another reason", pages: []string{noStart + "," + another},
			annotations: map[string]string{"157814929600": fault, "4": "The job was not started because the runner was lost."}},
		{name: "no job failed", pages: []string{green}},
		{name: "second attempt", edit: func(r *run) { r.RunAttempt = 2 }, pages: []string{noStart},
			annotations: map[string]string{"157814929600": fault}},
		{name: "pull request from a branch called main", edit: func(r *run) { r.Event = "pull_request" }, pages: []string{noStart},
			annotations: map[string]string{"157814929600": fault}},
		{name: "another workflow", edit: func(r *run) { r.Path = ".github/workflows/main-build.yml" }, pages: []string{noStart},
			annotations: map[string]string{"157814929600": fault}},
		{name: "main moved on", pages: []string{noStart}, newest: "bc346e932",
			annotations: map[string]string{"157814929600": fault}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			info := run{".github/workflows/ci.yml", "push", "main", "failure", 1, head}
			if tc.edit != nil {
				tc.edit(&info)
			}
			infoJSON, err := json.Marshal(info)
			if err != nil {
				t.Fatal(err)
			}
			newest := tc.newest
			if newest == "" {
				newest = head
			}
			var jobs strings.Builder
			for _, page := range tc.pages {
				jobs.WriteString(`{"jobs":[` + page + "]}\n")
			}
			const api = "repos/discobox-ai/discobox/"
			responses := map[string]string{
				"api " + api + "actions/runs/7":                                         string(infoJSON),
				"api --paginate " + api + "actions/runs/7/attempts/1/jobs?per_page=100": jobs.String(),
				"api " + api + "git/ref/heads/main":                                     `{"object":{"sha":"` + newest + `"}}`,
				"api -X POST " + api + "actions/runs/7/rerun-failed-jobs":               `{}`,
			}
			for id, message := range tc.annotations {
				responses["api "+api+"check-runs/"+id+"/annotations"] = `[{"annotation_level":"failure","message":"` + message + `"}]`
			}
			// gh answers the requests above, logs each, and fails any other.
			var stub strings.Builder
			stub.WriteString("#!/bin/sh\necho \"$*\" >>" + dir + "/requests\ncase \"$*\" in\n")
			for args, body := range responses {
				stub.WriteString("'" + args + "') cat <<'JSON'\n" + body + "\nJSON\n;;\n")
			}
			stub.WriteString("*) echo \"unexpected: gh $*\" >&2; exit 1 ;;\nesac\n")
			if err := os.WriteFile(filepath.Join(dir, "gh"), []byte(stub.String()), 0o755); err != nil {
				t.Fatal(err)
			}

			cmd := exec.CommandContext(t.Context(), script, "7") //nolint:gosec // G204: the repository's own script.
			cmd.Env = append(os.Environ(),
				"PATH="+dir+string(os.PathListSeparator)+os.Getenv("PATH"),
				"GITHUB_REPOSITORY=discobox-ai/discobox",
			)
			out, err := cmd.CombinedOutput()
			if err != nil {
				t.Fatalf("%v\n%s", err, out)
			}
			requests, err := os.ReadFile(filepath.Join(dir, "requests"))
			if err != nil {
				t.Fatal(err)
			}
			if got := strings.Contains(string(requests), "rerun-failed-jobs"); got != tc.rerun {
				t.Errorf("re-ran = %v, want %v\n%s", got, tc.rerun, out)
			}
			if want := map[bool]string{true: "::warning title=Re-running", false: "Not re-running"}[tc.rerun]; !strings.Contains(string(out), want) {
				t.Errorf("printed %q, want it to say %q", out, want)
			}
		})
	}
}

// The workflow asks only about CI on main, and only its own job may re-run it.
func TestCIRerunWorkflowFollowsCIOnMain(t *testing.T) {
	raw, err := os.ReadFile("../../.github/workflows/ci-rerun.yml")
	if err != nil {
		t.Fatal(err)
	}
	var workflow struct {
		On struct {
			WorkflowRun struct {
				Workflows []string `yaml:"workflows"`
				Types     []string `yaml:"types"`
				Branches  []string `yaml:"branches"`
			} `yaml:"workflow_run"`
		} `yaml:"on"`
		Permissions map[string]string `yaml:"permissions"`
		Jobs        map[string]struct {
			If          string            `yaml:"if"`
			Permissions map[string]string `yaml:"permissions"`
		} `yaml:"jobs"`
	}
	if err := yaml.Unmarshal(raw, &workflow); err != nil {
		t.Fatal(err)
	}
	on := workflow.On.WorkflowRun
	if strings.Join(on.Workflows, ",") != "CI" || strings.Join(on.Types, ",") != "completed" || strings.Join(on.Branches, ",") != "main" {
		t.Errorf("runs on %+v, want CI completed on main", on)
	}
	job := workflow.Jobs["rerun"]
	if want := "github.event.workflow_run.conclusion == 'failure' && github.event.workflow_run.event == 'push' && github.event.workflow_run.run_attempt == 1"; job.If != want {
		t.Errorf("runs if %q, want %q", job.If, want)
	}
	if len(workflow.Permissions) != 1 || workflow.Permissions["contents"] != "read" {
		t.Errorf("workflow permissions %v, want contents: read alone", workflow.Permissions)
	}
	if p := job.Permissions; len(p) != 3 || p["contents"] != "read" || p["actions"] != "write" || p["checks"] != "read" {
		t.Errorf("job permissions %v, want contents: read, actions: write and checks: read", p)
	}
}
