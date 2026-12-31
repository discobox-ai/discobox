package cli

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"
)

// provisionJSON is what `provision -o json` prints.
type provisionJSON struct {
	State        string                      `json:"state"`
	Ready        bool                        `json:"ready"`
	UpdatedAt    time.Time                   `json:"updatedAt"`
	Features     map[string]provisionFeature `json:"features"`
	Run          int                         `json:"run"`
	RunStartedAt time.Time                   `json:"runStartedAt"`
}

// provisionFeature is one item of a provisionJSON.
type provisionFeature struct {
	State string `json:"state"`
}

func TestProvision(t *testing.T) {
	t.Parallel()
	t.Run("Provisioning is shown as a table with a row for each item and no log", func(t *testing.T) {
		t.Parallel()
		id := newProvisionedBox(t)
		status := provisionStatus(t, id)
		if status.State != "ready" || !status.Ready || status.UpdatedAt.IsZero() || status.Run < 1 {
			t.Fatalf("-o json = %+v, want it ready, with a time and a run", status)
		}
		lines := strings.Split(strings.TrimSuffix(run(t, "provision", id), "\n"), "\n")
		if got, want := strings.Join(strings.Fields(lines[0]), " "), "ITEM STATE HOW STARTED TOOK STEP / ERROR"; got != want {
			t.Fatalf("heading = %q, want %q", got, want)
		}
		if got, want := len(lines)-1, len(status.Features); got != want {
			t.Fatalf("%d rows, want one for each of the %d items:\n%s", got, want, strings.Join(lines, "\n"))
		}
		for _, line := range lines[1:] {
			row := strings.Fields(line)
			// rex is the one item that is off unless a project turns it on.
			want := "ready"
			if row[0] == "rex" {
				want = "off"
			}
			if row[1] != want || status.Features[row[0]].State != want {
				t.Fatalf("item %s = %q in the table and %q in the JSON, want %q", row[0], row[1], status.Features[row[0]].State, want)
			}
		}
	})

	t.Run("Provisioning with --tail prints that many of the last log lines, or all of them for 0", func(t *testing.T) {
		t.Parallel()
		id := newProvisionedBox(t)
		all := provisionLog(t, id, "--tail", "0")
		if len(all) <= 200 {
			t.Fatalf("--tail 0 printed %d log lines, want more than the 200 printed by default", len(all))
		}
		if got, want := provisionLog(t, id, "--tail", "5"), all[len(all)-5:]; !slices.Equal(got, want) {
			t.Fatalf("log with --tail 5 = %q, want %q", got, want)
		}
		for _, tail := range []string{"10001", "-1"} {
			checkRefused(t, try(t, "provision", id, "--tail", tail), "--tail must be from 0 to 10000\n")
		}
	})

	t.Run("Provisioning with -f prints the last 200 log lines and keeps running after the last one", func(t *testing.T) {
		t.Parallel()
		id := newProvisionedBox(t)
		table := strings.Split(strings.TrimSuffix(run(t, "provision", id), "\n"), "\n")
		all := provisionLog(t, id, "--tail", "0")
		want := slices.Concat(table, all[max(0, len(all)-200):])
		log := follow(t, "provision", id, "-f")
		log.waitLine(t, len(want)-1, "the last of the 200 log lines", func(string) bool { return true })
		// Nothing more is provisioned, and the command still runs.
		time.Sleep(3 * time.Second)
		log.running(t)
		if got := log.lines(); !slices.Equal(got, want) {
			t.Fatalf("stdout = %q, want %q", got, want)
		}
	})

	t.Run("Provisioning with --item prints that item's log lines alone, without its name", func(t *testing.T) {
		t.Parallel()
		id := newProvisionedBox(t)
		var item string
		for name, feature := range provisionStatus(t, id).Features {
			if feature.State == "ready" && (item == "" || name < item) {
				item = name
			}
		}
		var want []string
		for _, line := range provisionLog(t, id, "--tail", "0") {
			at, text, _ := strings.Cut(line, " ")
			if text, ok := strings.CutPrefix(text, item+" | "); ok {
				want = append(want, at+" "+text)
			}
		}
		if len(want) == 0 {
			t.Fatalf("the log has no line of %s", item)
		}
		if got := provisionLog(t, id, "--item", item, "--tail", "0"); !slices.Equal(got, want) {
			t.Fatalf("log with --item %s = %q, want %q", item, got, want)
		}
		checkRefused(t, try(t, "provision", id, "--item", "nosuchitem"), "the sandbox provisions no item \"nosuchitem\"\n")
	})

	t.Run("Provisioning with --run takes a number, and a run that never was has no log lines", func(t *testing.T) {
		t.Parallel()
		id := newProvisionedBox(t)
		checkRefused(t, try(t, "provision", id, "--run", "nosuchrun"),
			`invalid argument "nosuchrun" for "--run" flag: strconv.ParseInt: parsing "nosuchrun": invalid syntax`+"\n")
		if got := provisionLog(t, id, "--run", "99", "--tail", "2"); len(got) != 0 {
			t.Fatalf("log with --run 99 = %q, want none", got)
		}
	})
}

// newProvisionedBox makes a box and waits until all its items are provisioned.
// A box can be used before that, while tools still install in the background.
func newProvisionedBox(t *testing.T) string {
	t.Helper()
	id := newBox(t)
	p := me(t)
	wait(t, id, "ready", func() (string, error) {
		out, err := p.Output("provision", "-o", "json", id)
		if err != nil {
			return "", err
		}
		var status provisionJSON
		err = json.Unmarshal([]byte(out), &status)
		return status.State, err
	})
	return id
}

// provisionStatus is what `provision -o json` prints.
func provisionStatus(t *testing.T, id string) provisionJSON {
	t.Helper()
	out := run(t, "provision", "-o", "json", id)
	var status provisionJSON
	// An item has more fields than provisionFeature.
	if err := json.Unmarshal([]byte(out), &status); err != nil {
		t.Fatalf("stdout = %q, want JSON: %v", out, err)
	}
	return status
}

// provisionLog runs `discobox provision` with these arguments, checks that it
// prints the table that it prints without them, and returns the log lines after
// that table.
func provisionLog(t *testing.T, id string, args ...string) []string {
	t.Helper()
	table := run(t, "provision", id)
	out := run(t, append([]string{"provision", id}, args...)...)
	log, ok := strings.CutPrefix(out, table)
	if !ok {
		t.Fatalf("stdout = %q, want it to start with the table, %q", out, table)
	}
	if log == "" {
		return nil
	}
	return strings.Split(strings.TrimSuffix(log, "\n"), "\n")
}
