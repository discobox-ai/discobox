package monitors

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/discobox-ai/discobox/pkg/fsdurable"
)

// Dirs is where a box's monitors and events live. Every path is under the run
// user's home: an instance and its events outlive a stop and start of the box
// (ADR 26-10-31-073 §5), and the CLI, the runner and the user's own `ls` all
// read them as that user.
type Dirs struct {
	// Enabled holds one file per enabled instance; the files are the whole of
	// what is on.
	Enabled string
	// State holds a directory per instance: its status, its stderr log, and
	// the monitor's own state directory.
	State string
	// Pending holds the default queue's events no pop has returned yet.
	Pending string
	// Read holds the default queue's events a pop returned, so `read` still
	// finds them.
	Read string
	// Queues holds a directory per named queue, each with its own pending/
	// and read/ (ADR 26-12-15-675 §1). The default queue stays in Pending
	// and Read, where it was before there were others, so it needs no move.
	Queues string
}

// HomeDirs is Dirs under home.
func HomeDirs(home string) Dirs {
	return Dirs{
		Enabled: filepath.Join(home, ".discobox", "monitors", "enabled"),
		State:   filepath.Join(home, ".discobox", "monitors", "state"),
		Pending: filepath.Join(home, ".discobox", "events", "pending"),
		Read:    filepath.Join(home, ".discobox", "events", "read"),
		Queues:  filepath.Join(home, ".discobox", "events", "queues"),
	}
}

// InstanceStateDir is the directory the runner keeps an instance's status and
// log in.
func (d Dirs) InstanceStateDir(name string) string { return filepath.Join(d.State, name) }

// MonitorStateDir is the directory the monitor itself owns, its
// DISCOBOX_MONITOR_STATE. It is the instance's own by ID, not only by name:
// a runner of the instance the name had before, still finishing its run,
// writes its baseline where the new one never reads it.
func (d Dirs) MonitorStateDir(name, id string) string {
	return filepath.Join(d.State, name, "data-"+id)
}

func (d Dirs) enabledFile(name string) string { return filepath.Join(d.Enabled, name+".json") }

// Queue is the event queue named name in these directories: the default
// queue for "" or DefaultQueue. The name must be valid (ValidQueue).
func (d Dirs) Queue(name string) *Queue {
	name = QueueName(name)
	if name == DefaultQueue {
		return &Queue{Name: DefaultQueue, Pending: d.Pending, Read: d.Read}
	}
	dir := filepath.Join(d.Queues, name)
	return &Queue{Name: name, Pending: filepath.Join(dir, "pending"), Read: filepath.Join(dir, "read")}
}

// QueueNames is every queue in these directories: the default queue first,
// then each named queue that has a directory, by name. A named queue's
// directory is made the first time something queues to it or pops from it,
// and never removed.
func (d Dirs) QueueNames() ([]string, error) {
	names := []string{DefaultQueue}
	entries, err := os.ReadDir(d.Queues)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return names, nil
		}
		return names, err
	}
	for _, entry := range entries {
		name := entry.Name()
		if !entry.IsDir() || name == DefaultQueue || ValidQueue(name) != nil {
			continue
		}
		names = append(names, name)
	}
	return names, nil
}

// instanceName is what an instance may be called: a filename and an exec's
// metadata, typed back by an agent.
var instanceName = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,63}$`)

// ValidName reports why name cannot name an instance, or nil.
func ValidName(name string) error {
	if !instanceName.MatchString(name) {
		return fmt.Errorf("instance name %q must be 1-64 lowercase letters, digits, '.', '-' and '_', starting with a letter or digit", name)
	}
	return nil
}

// DefaultQueue names the box's default queue wherever a queue is named. No
// named queue may take it.
const DefaultQueue = "default"

// ValidQueue reports why name cannot name a queue, or nil. A queue name is a
// directory name an agent types back, so it is held to what an instance name
// is; DefaultQueue is valid, and names the default queue.
func ValidQueue(name string) error {
	if !instanceName.MatchString(name) {
		return fmt.Errorf("queue name %q must be 1-64 lowercase letters, digits, '.', '-' and '_', starting with a letter or digit", name)
	}
	return nil
}

// storedQueue is a queue name as an instance or a status stores it: empty
// for the default queue, so a file written before there were named queues
// means what it meant, and a name that is not valid is an error, since a
// queue name becomes a directory name.
func storedQueue(name string) (string, error) {
	if name == "" || name == DefaultQueue {
		return "", nil
	}
	if err := ValidQueue(name); err != nil {
		return "", err
	}
	return name, nil
}

// QueueName is name as a queue is shown: DefaultQueue for "".
func QueueName(name string) string {
	if name == "" {
		return DefaultQueue
	}
	return name
}

// Instance is an enabled monitor: the file in Dirs.Enabled.
type Instance struct {
	// ID is new on every enable that creates the instance, and kept by
	// `enable --update`. The name is what a person types and can be enabled
	// again with other options the moment it is disabled; the ID is what
	// tells the reconciler and the runner that the file they see is not the
	// instance they started — and that an updated one is.
	ID      string `json:"id"`
	Name    string `json:"name"`
	Monitor string `json:"monitor"`
	// Path is the declaration the instance runs, resolved when it was enabled,
	// so a runner needs no discovery of its own.
	Path    string `json:"path"`
	Builtin bool   `json:"builtin,omitempty"`
	// Workdir is where the monitor runs: the repository root for a repository
	// monitor, the home directory for the image's.
	Workdir   string            `json:"workdir"`
	Options   map[string]string `json:"options,omitempty"`
	EnabledAt time.Time         `json:"enabledAt"`
	// UpdatedAt is when `enable --update` last changed the options.
	UpdatedAt *time.Time `json:"updatedAt,omitempty"`
	// Queue is the named queue the instance's events go to; empty is the
	// default queue, which is never written as a name, so a file written
	// before there were named queues means what it meant (ADR 26-12-15-675
	// §3). It says which session consumes the instance, not how it runs:
	// sameRun leaves it out, and a move restarts no run.
	Queue string `json:"queue,omitempty"`
}

// ErrNameTaken is an enable under a name another instance already holds: a
// different monitor, or — without --update — other options or another script
// of the same id.
var ErrNameTaken = errors.New("instance name taken")

// ErrNotEnabled is a disable or lookup of a name nothing is enabled under.
var ErrNotEnabled = errors.New("no instance enabled under that name")

// EnableResult is what Enable did.
type EnableResult int

const (
	// Created is a new instance, starting from an empty state directory.
	Created EnableResult = iota
	// Unchanged is the same monitor already enabled under the name, running
	// the same script in the same workdir with the same options.
	Unchanged
	// Updated is the instance enabled under the name given new options or a
	// new script, keeping its ID and state.
	Updated
)

// Enablement is what Enable did.
type Enablement struct {
	Result EnableResult
	// Instance is the instance as the file holds it now: for Unchanged, as it
	// already was. Its Queue is the one its events go to, whichever queue
	// the enable named or kept.
	Instance Instance
	// Previous is the instance as it was before, zero when it is Created: an
	// update that moved it to another queue left the events it already
	// queued in Previous.Queue.
	Previous Instance
}

// EnableOptions are how Enable treats an instance already enabled under the
// name.
type EnableOptions struct {
	// Update rewrites it as this enable resolved it, keeping its ID and state
	// (ADR 26-11-01-375 §2). Without it, anything that differs is
	// ErrNameTaken.
	Update bool
	// KeepQueue, with Update, keeps the queue it is on, whatever the
	// instance given names: the options given replace the old ones whole,
	// but the queue is not an option, and an update that names none must not
	// move the instance away from the session that consumes it
	// (ADR 26-12-15-675 §3).
	KeepQueue bool
}

// Enable puts the instance's file in place. When the same monitor is already
// enabled under the name, running the same script with the same options on
// the same queue, it changes nothing. With other options, another script of
// that id or another queue, it is ErrNameTaken, so an instance is never
// replaced or moved by accident — unless opts.Update is set, when the
// instance is rewritten as this enable resolved it — options, declaration
// and queue — keeping its ID, so the reconciler and its runner see the same
// instance, and its state, so nothing it already watched starts again at a
// baseline (ADR 26-11-01-375 §2). A name holding another monitor is
// ErrNameTaken either way.
//
// It returns what it did, the instance as it is now, and as it was before.
//
// A new instance starts from an empty state directory, so it reports only what
// happens after it is enabled (ADR 26-10-31-073 §3) rather than comparing
// against whatever a previous instance of the name last saw.
func Enable(d Dirs, inst Instance, opts EnableOptions) (Enablement, error) {
	if err := ValidName(inst.Name); err != nil {
		return Enablement{}, err
	}
	queue, err := storedQueue(inst.Queue)
	if err != nil {
		return Enablement{}, err
	}
	inst.Queue = queue
	existing, err := ReadInstance(d, inst.Name)
	switch {
	case err == nil:
		if opts.Update && opts.KeepQueue {
			inst.Queue = existing.Queue
		}
		if existing.Monitor == inst.Monitor && existing.sameRun(inst) && existing.Queue == inst.Queue {
			return Enablement{Result: Unchanged, Instance: existing, Previous: existing}, nil
		}
		if !opts.Update || existing.Monitor != inst.Monitor {
			// Another script of the same id — one named by path — is
			// another instance too, unless --update asks for the switch.
			what := describe(existing)
			if existing.Path != inst.Path {
				what += ", running " + existing.Path
			}
			if existing.Queue != inst.Queue {
				what += ", on queue " + QueueName(existing.Queue)
			}
			return Enablement{}, fmt.Errorf("%w: %q is %s", ErrNameTaken, inst.Name, what)
		}
		// The instance becomes what this enable resolved — its options, the
		// declaration it runs, the file its id resolves to now or the path
		// given, and its queue — and keeps its ID, state and enable time.
		updated := inst
		updated.ID, updated.EnabledAt = existing.ID, existing.EnabledAt
		at := inst.EnabledAt
		updated.UpdatedAt = &at
		if err := writeJSONFile(d.enabledFile(inst.Name), updated); err != nil {
			return Enablement{}, err
		}
		return Enablement{Result: Updated, Instance: updated, Previous: existing}, nil
	case !errors.Is(err, ErrNotEnabled):
		return Enablement{}, err
	}
	if err := os.RemoveAll(d.InstanceStateDir(inst.Name)); err != nil {
		return Enablement{}, err
	}
	id := make([]byte, 8)
	if _, err := rand.Read(id); err != nil {
		return Enablement{}, err
	}
	inst.ID = hex.EncodeToString(id)
	if err := writeJSONFile(d.enabledFile(inst.Name), inst); err != nil {
		return Enablement{}, err
	}
	return Enablement{Result: Created, Instance: inst}, nil
}

// Disable removes the instance's file, and with it the instance: the agent
// stops its runner. Its state directory goes too, so a later instance of the
// name starts from nothing.
func Disable(d Dirs, name string) error {
	if err := os.Remove(d.enabledFile(name)); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			// A finished instance has no file left, only its state; disabling
			// it is how that is cleared.
			if _, statErr := os.Stat(d.InstanceStateDir(name)); statErr == nil {
				return os.RemoveAll(d.InstanceStateDir(name))
			}
			return fmt.Errorf("%w: %q", ErrNotEnabled, name)
		}
		return err
	}
	return os.RemoveAll(d.InstanceStateDir(name))
}

// finishResult is what finishIf found.
type finishResult int

const (
	// finished: the file was the instance the run acted on, and is gone.
	finished finishResult = iota
	// optionsChanged: `enable --update` gave the instance options, or a
	// declaration, the run never saw; the file stays, and the instance runs
	// again with them.
	optionsChanged
	// replaced: the name holds another instance, or none; the file, if any,
	// is not this runner's to touch.
	replaced
)

// finishIf removes the instance's file, keeping its state — what a monitor
// that is done leaves, so status still says how it ended — only when the file
// still holds the instance and options a run acted on. A final event from a
// run with the old options says nothing about the new ones, and removing the
// file would drop what an update just added. The read and the remove are not
// one step; what is left between them is microseconds, not a run's length.
func finishIf(d Dirs, ran Instance) (finishResult, error) {
	current, err := ReadInstance(d, ran.Name)
	switch {
	case errors.Is(err, ErrNotEnabled):
		return replaced, nil
	case err != nil:
		return 0, err
	case current.ID != ran.ID:
		return replaced, nil
	case !current.sameRun(ran):
		return optionsChanged, nil
	}
	if err := os.Remove(d.enabledFile(ran.Name)); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return 0, err
	}
	return finished, nil
}

// ReadInstance is the instance enabled under name.
func ReadInstance(d Dirs, name string) (Instance, error) {
	data, err := os.ReadFile(d.enabledFile(name))
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return Instance{}, fmt.Errorf("%w: %q", ErrNotEnabled, name)
		}
		return Instance{}, err
	}
	var inst Instance
	if err := json.Unmarshal(data, &inst); err != nil {
		return Instance{}, fmt.Errorf("%s: %w", d.enabledFile(name), err)
	}
	// The file's name is the instance's name, whatever the file says: it is
	// what disable removes.
	inst.Name = name
	// The queue is a directory name: a file edited by hand must not name one
	// outside the queues' directory.
	if inst.Queue, err = storedQueue(inst.Queue); err != nil {
		return Instance{}, fmt.Errorf("%s: %w", d.enabledFile(name), err)
	}
	return inst, nil
}

// Enabled is every enabled instance, by name, and the files that could not be
// read as one.
func Enabled(d Dirs) ([]Instance, []error) {
	entries, err := os.ReadDir(d.Enabled)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, nil
		}
		return nil, []error{err}
	}
	var out []Instance
	var problems []error
	for _, entry := range entries {
		file := entry.Name()
		if entry.IsDir() || strings.HasPrefix(file, ".") || !strings.HasSuffix(file, ".json") {
			continue
		}
		name := strings.TrimSuffix(file, ".json")
		if err := ValidName(name); err != nil {
			problems = append(problems, fmt.Errorf("%s: %w", file, err))
			continue
		}
		inst, err := ReadInstance(d, name)
		if err != nil {
			problems = append(problems, err)
			continue
		}
		out = append(out, inst)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, problems
}

func describe(inst Instance) string {
	if len(inst.Options) == 0 {
		return inst.Monitor
	}
	keys := make([]string, 0, len(inst.Options))
	for k := range inst.Options {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	parts := make([]string, 0, len(keys))
	for _, k := range keys {
		parts = append(parts, k+"="+inst.Options[k])
	}
	return inst.Monitor + " " + strings.Join(parts, ",")
}

// sameRun reports whether two files of one instance run it the same way: the
// same declaration, workdir and options. `enable --update` changes any of
// them, or the queue, and nothing else. The queue is left out: it says where
// events go, not what the monitor watches, and restarting a streaming run for
// it would make a `tail` replay or skip lines (ADR 26-12-15-675 §3).
func (inst Instance) sameRun(other Instance) bool {
	return inst.Path == other.Path && inst.Workdir == other.Workdir && maps.Equal(inst.Options, other.Options)
}

// Describe is the instance as `<monitor> k=v,...`, for a listing.
func (inst Instance) Describe() string { return describe(inst) }

// writeJSONFile writes v whole: under a dot name beside path, then renamed
// over it, so a reader never sees half a file.
func writeJSONFile(path string, v any) error {
	data, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	return writeFileAtomic(path, append(data, '\n'))
}

// writeFileAtomic writes data whole and durably, making path's directory if
// need be.
func writeFileAtomic(path string, data []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	return fsdurable.WriteFile(path, data, 0o600)
}
