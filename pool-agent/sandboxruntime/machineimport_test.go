package sandboxruntime

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/discobox-ai/vm/pkg/machine"

	"github.com/discobox-ai/discobox/pkg/sandboxconfig"
	"github.com/discobox-ai/discobox/pkg/tarsums"

	workerclient "github.com/discobox-ai/discobox/pool-agent/api/gen"
	workerapimodel "github.com/discobox-ai/discobox/pool-agent/api/model"
	"github.com/discobox-ai/discobox/pool-agent/provisioner"
)

// importTestEntry is one entry of a container's tree, as an export writes it.
type importTestEntry struct {
	name, content, link string
	dir                 bool
}

// containerTree is a container's exported tree holding entries, owned by
// whoever runs the test so its restore gets past each chown.
func containerTree(t *testing.T, entries ...importTestEntry) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	archive := tarsums.NewWriter(&buf)
	for _, e := range entries {
		header := &tar.Header{Name: e.name, Typeflag: tar.TypeReg, Mode: 0o644, Size: int64(len(e.content)), Uid: os.Getuid(), Gid: os.Getgid()}
		switch {
		case e.dir:
			header.Typeflag, header.Mode, header.Size = tar.TypeDir, 0o755, 0
		case e.link != "":
			header.Typeflag, header.Linkname, header.Size = tar.TypeSymlink, e.link, 0
		}
		if err := archive.WriteHeader(header); err != nil {
			t.Fatal(err)
		}
		if _, err := archive.Write([]byte(e.content)); err != nil {
			t.Fatal(err)
		}
	}
	if err := archive.Close(); err != nil {
		t.Fatal(err)
	}
	return &buf
}

// machineImportCreate is the create of an imported box: machineCreate, with
// a push-delivered source, repo, that the tree carries.
func machineImportCreate(sandboxID string) *workerapimodel.PoolSandboxCreateRequest {
	req := machineCreate(sandboxID)
	req.Config.Source = workerclient.NewOptGitSource(workerapimodel.GitSource{
		Kind:     workerclient.GitSourceKindGit,
		Slug:     workerclient.NewOptString("repo"),
		Delivery: workerclient.NewOptGitSourceDelivery(workerclient.GitSourceDeliveryPush),
	})
	return req
}

// importedBox is the tree of a container box with a home, a working root and
// a checkout of its source, repo, and one of a source its create no longer
// names, gone.
func importedBox(t *testing.T) *bytes.Buffer {
	return containerTree(t,
		importTestEntry{name: "data/", dir: true},
		importTestEntry{name: "data/home/", dir: true},
		importTestEntry{name: "data/home/discobox/", dir: true},
		importTestEntry{name: "data/home/discobox/.bashrc", content: "alias ll='ls -l'\n"},
		importTestEntry{name: "data/.layouts/", dir: true},
		importTestEntry{name: "data/.layouts/%2Fhome%2Fdiscobox", content: "bind\n"},
		importTestEntry{name: "data/.working-root/", dir: true},
		importTestEntry{name: "data/.working-root/notes.txt", content: "notes"},
		importTestEntry{name: "sources/", dir: true},
		importTestEntry{name: "sources/repo/", dir: true},
		importTestEntry{name: "sources/repo/README", content: "the checkout"},
		importTestEntry{name: "sources/repo/.git/", dir: true},
		importTestEntry{name: "sources/repo/.git/HEAD", content: "ref: refs/heads/main\n"},
		importTestEntry{name: "sources/gone/", dir: true},
		importTestEntry{name: "sources/gone/left-behind", content: "not placed"},
		importTestEntry{name: "origins/", dir: true},
		importTestEntry{name: "origins/repo.git/", dir: true},
		importTestEntry{name: "origins/repo.git/HEAD", content: "ref: refs/heads/main\n"},
	)
}

// The issue's done-when, on disco-vm's fake driver: a container's tree
// imported onto a machine pool is staged, its origins where the pool serves
// them, and its create's first placement copies the rest into the machine's
// data root, laid out as a machine keeps it, before apply wires it. Once the
// agent answers, the placement is recorded and the staged copy goes, and a
// later start places nothing again.
func TestAMachineImportsAContainersTreeAtItsFirstPlacement(t *testing.T) {
	requirePOSIXHost(t)
	f := newMachineFixture(t, nil)
	ctx := context.Background()
	r := f.runtime
	const sandboxID = "sbx_imported"

	if err := r.ImportTree(ctx, sandboxID, importedBox(t)); err != nil {
		t.Fatalf("import onto a machine pool: %v", err)
	}
	if staged, err := r.importedTreeStaged(sandboxID); err != nil || !staged {
		t.Fatalf("staged = %v, %v; want the tree held for the create", staged, err)
	}
	if _, err := r.GetSandbox(ctx, sandboxID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("an imported tree with no create yet = %v, want no sandbox", err)
	}

	// What apply finds: the tree is in the data root before it wires it.
	var atApply []string
	f.driver.applying = func(guest machine.Machine) {
		for _, file := range []string{"/.discobox/data/home/discobox/.bashrc", "/.discobox/data/.working-root/notes.txt"} {
			if _, err := guest.CopyFrom(ctx, file); err == nil {
				atApply = append(atApply, file)
			}
		}
	}
	sb, err := r.CreateSandbox(ctx, machineImportCreate(sandboxID), false)
	if err != nil {
		t.Fatal(err)
	}
	if sb.Status != StatusRunning {
		t.Fatalf("imported sandbox is %s, want running", sb.Status)
	}
	if len(atApply) != 2 {
		t.Fatalf("apply found %v, want the imported tree placed before it", atApply)
	}
	// Flushed to the machine's disk before apply can restart it.
	f.driver.mu.Lock()
	events := slices.Clone(f.driver.events["sbx-imported"])
	f.driver.mu.Unlock()
	if synced, applied := slices.Index(events, "sync"), slices.IndexFunc(events, func(e string) bool { return strings.HasPrefix(e, "apply") }); synced < 0 || synced > applied {
		t.Fatalf("machine events = %v, want the placed tree synced before apply", events)
	}
	// The guest's copy owns what it unpacks by root: the tree's owner is
	// given back before the sync. Root's own entries need none.
	if owned := slices.Index(events, fmt.Sprintf("own %d:%d", os.Getuid(), os.Getgid())); os.Getuid() != 0 && (owned < 0 || owned > slices.Index(events, "sync")) {
		t.Fatalf("machine events = %v, want the tree's owner given back before the sync", events)
	}
	f.driver.applying = nil

	inst, err := f.owner.Instance(ctx, "sbx-imported")
	if err != nil {
		t.Fatal(err)
	}
	guest, err := r.engine.Guest(ctx, inst)
	if err != nil {
		t.Fatal(err)
	}
	record, _, err := r.readMachineRecord(sandboxID)
	if err != nil {
		t.Fatal(err)
	}
	if len(record.Bootstrap.Runtime.Sources) != 1 {
		t.Fatalf("bootstrap sources = %+v, want repo's", record.Bootstrap.Runtime.Sources)
	}
	target := record.Bootstrap.Runtime.Sources[0].Target
	sourceDir := path.Join("/.discobox/data", sandboxconfig.MachineSourceDir(target))
	for file, want := range map[string]string{
		// data/<p> at the data root's <p>, its records with it.
		"/.discobox/data/home/discobox/.bashrc":       "alias ll='ls -l'\n",
		"/.discobox/data/.layouts/%2Fhome%2Fdiscobox": "bind\n",
		"/.discobox/data/.working-root/notes.txt":     "notes",
		// sources/<slug> at its target's directory, recorded as moved in.
		sourceDir + "/README":    "the checkout",
		sourceDir + "/.git/HEAD": "ref: refs/heads/main\n",
		path.Join("/.discobox/data", sandboxconfig.MachineSourceRecord(target)): sandboxconfig.LayoutBind,
	} {
		if got := readMachineFile(t, guest, file); got != want {
			t.Errorf("%s = %q, want %q", file, got, want)
		}
	}
	// A source the create does not name is not placed, anywhere.
	if _, err := guest.CopyFrom(ctx, "/.discobox/data/gone"); err == nil {
		t.Error("a source the create does not name was placed")
	}
	// Origins are the pool's, and stay where it serves them.
	if _, err := os.Stat(filepath.Join(r.sandboxOriginPath(sandboxID, "repo"), "HEAD")); err != nil {
		t.Fatalf("the imported origin: %v", err)
	}
	// Its agent answered: recorded, and the staged copy is gone.
	if record.TreePlaced != inst.ID {
		t.Fatalf("tree placed in %q, want the instance %q", record.TreePlaced, inst.ID)
	}
	if staged, err := r.importedTreeStaged(sandboxID); err != nil || staged {
		t.Fatalf("staged after the create = %v, %v; want it removed", staged, err)
	}

	// The box is its machine's now: a file it changes stays changed across a
	// restart, which places nothing of the tree again.
	if err := guest.CopyTo(ctx, "/", fileTree(t, ".discobox/data/.working-root/notes.txt", "edited")); err != nil {
		t.Fatal(err)
	}
	if err := r.StopSandbox(ctx, sandboxID, nil); err != nil {
		t.Fatal(err)
	}
	if err := r.StartSandbox(ctx, sandboxID, nil); err != nil {
		t.Fatal(err)
	}
	if guest, err = r.engine.Guest(ctx, inst); err != nil {
		t.Fatal(err)
	}
	if got := readMachineFile(t, guest, "/.discobox/data/.working-root/notes.txt"); got != "edited" {
		t.Fatalf("notes after a restart = %q, want the box's own edit", got)
	}
}

// A create that fails before its agent answers keeps the staged tree, and a
// start that makes the box's machine again places it into the new instance:
// nothing is lost to a machine that never came up with it.
func TestAnImportedTreeOutlivesACreateThatFails(t *testing.T) {
	requirePOSIXHost(t)
	f := newMachineFixture(t, nil)
	ctx := context.Background()
	r := f.runtime
	const sandboxID = "sbx_importfail"
	if err := r.ImportTree(ctx, sandboxID, importedBox(t)); err != nil {
		t.Fatal(err)
	}
	f.driver.inPlaceFailures.Store(1)
	if _, err := r.CreateSandbox(ctx, machineImportCreate(sandboxID), false); err == nil {
		t.Fatal("a create whose apply failed succeeded")
	}
	if staged, err := r.importedTreeStaged(sandboxID); err != nil || !staged {
		t.Fatalf("staged after a failed create = %v, %v; want it kept", staged, err)
	}

	// The machine it was placed in is gone, and with it the copy.
	inst, err := f.owner.Instance(ctx, "sbx-importfail")
	if err != nil {
		t.Fatal(err)
	}
	if err := r.destroyMachine(ctx, inst.Name); err != nil {
		t.Fatal(err)
	}
	if _, err := r.CreateSandbox(ctx, machineImportCreate(sandboxID), false); err != nil {
		t.Fatal(err)
	}
	inst, err = f.owner.Instance(ctx, "sbx-importfail")
	if err != nil {
		t.Fatal(err)
	}
	guest, err := r.engine.Guest(ctx, inst)
	if err != nil {
		t.Fatal(err)
	}
	if got := readMachineFile(t, guest, "/.discobox/data/home/discobox/.bashrc"); got != "alias ll='ls -l'\n" {
		t.Fatalf(".bashrc in the machine made again = %q, want the imported one", got)
	}
	if staged, err := r.importedTreeStaged(sandboxID); err != nil || staged {
		t.Fatalf("staged once placed = %v, %v; want it removed", staged, err)
	}
}

// The import is the container pool's restore, shared: it refuses a sandbox
// this pool already holds, as a container pool does.
func TestAMachinePoolRefusesAnImportOfASandboxItHolds(t *testing.T) {
	requirePOSIXHost(t)
	f := newMachineFixture(t, nil)
	ctx := context.Background()
	if _, err := f.runtime.CreateSandbox(ctx, machineCreate("sbx_held"), false); err != nil {
		t.Fatal(err)
	}
	if err := f.runtime.ImportTree(ctx, "sbx_held", importedBox(t)); !errors.Is(err, ErrTreeExists) {
		t.Fatalf("import over a held sandbox = %v, want ErrTreeExists", err)
	}
}

// A tree whose data holds a link where the machine keeps a source's checkout
// is refused at placement: the guest's copy, as root, would follow it out of
// the data root.
func TestAnImportedSourceUnderALinkInTheTreesDataIsRefused(t *testing.T) {
	requirePOSIXHost(t)
	f := newMachineFixture(t, nil)
	ctx := context.Background()
	r := f.runtime
	const sandboxID = "sbx_importlink"
	req := machineImportCreate(sandboxID)
	// Where the create puts repo, found as the create would.
	target := sandboxSources(r.paths, req)[0].target
	first := strings.SplitN(sandboxconfig.MachineSourceDir(target), "/", 2)[0]
	tree := containerTree(t,
		importTestEntry{name: "data/", dir: true},
		importTestEntry{name: "data/" + first, link: "/etc"},
		importTestEntry{name: "sources/", dir: true},
		importTestEntry{name: "sources/repo/", dir: true},
		importTestEntry{name: "sources/repo/README", content: "the checkout"},
	)
	if err := r.ImportTree(ctx, sandboxID, tree); err != nil {
		t.Fatal(err)
	}
	_, err := r.CreateSandbox(ctx, req, false)
	if err == nil || !strings.Contains(err.Error(), "holds a link") {
		t.Fatalf("create = %v, want the link refused", err)
	}
}

// The machine holds an imported tree from the moment its copy is on the
// guest's disk, whatever comes after: a start whose agent never answers
// records it, the next start, finding the machine running and placed,
// removes the staged copy, and a new root that keeps the machine's volume
// places nothing of the tree again, even where a copy is still staged (a
// removal cut short) and the machine has had another instance ID since (a
// driver may give one across a new root), so an edit the box made after the
// import is never put back to the tree's.
func TestAnImportedTreeIsNotPlacedAgainOverTheVolumeANewRootKeeps(t *testing.T) {
	requirePOSIXHost(t)
	f := newMachineFixture(t, nil)
	r := f.runtime
	ctx := context.Background()
	const sandboxID = "sbx_importcut"
	if err := r.ImportTree(ctx, sandboxID, importedBox(t)); err != nil {
		t.Fatal(err)
	}

	// The create places and wires the tree, and its agent does not answer
	// in time: the start fails with the machine running.
	r.agentReadyTimeout = 2 * time.Second
	f.agents.healthzHeld = make(chan struct{})
	if _, err := r.CreateSandbox(ctx, machineImportCreate(sandboxID), false); err == nil {
		t.Fatal("a create whose agent never answered succeeded")
	}
	close(f.agents.healthzHeld)
	r.agentReadyTimeout = 0
	inst, err := f.owner.Instance(ctx, "sbx-importcut")
	if err != nil {
		t.Fatal(err)
	}
	if record, _, err := r.readMachineRecord(sandboxID); err != nil || record.TreePlaced != inst.ID {
		t.Fatalf("tree placed in %q, %v; want the instance %q, recorded once the copy was on its disk", record.TreePlaced, err, inst.ID)
	}
	if staged, err := r.importedTreeStaged(sandboxID); err != nil || !staged {
		t.Fatalf("staged after a start that ended before its agent answered = %v, %v; want it kept", staged, err)
	}

	// The next start finds the machine running and placed, and removes the
	// staged copy: the machine holds the box.
	if err := r.StartSandbox(ctx, sandboxID, nil); err != nil {
		t.Fatal(err)
	}
	if staged, err := r.importedTreeStaged(sandboxID); err != nil || staged {
		t.Fatalf("staged after a start = %v, %v; want it removed", staged, err)
	}
	// A boot whose agent answers reads that the box keeps its data on the
	// volume, which a new root keeps.
	if err := r.StopSandbox(ctx, sandboxID, nil); err != nil {
		t.Fatal(err)
	}
	if err := r.StartSandbox(ctx, sandboxID, nil); err != nil {
		t.Fatal(err)
	}

	// The box edits its work.
	guest, err := r.engine.Guest(ctx, inst)
	if err != nil {
		t.Fatal(err)
	}
	if err := guest.CopyTo(ctx, "/", fileTree(t, ".discobox/data/.working-root/notes.txt", "edited")); err != nil {
		t.Fatal(err)
	}
	// A removal cut short left part of the staged copy, and the machine is
	// part way through a new root it asked for, under which its driver gave
	// it another instance ID: the record names one the machine no longer
	// has.
	if err := os.MkdirAll(filepath.Join(r.sandboxDataRootPath(sandboxID), ".working-root"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(r.sandboxDataRootPath(sandboxID), ".working-root", "notes.txt"), []byte("notes"), 0o644); err != nil {
		t.Fatal(err)
	}
	record, _, err := r.readMachineRecord(sandboxID)
	if err != nil {
		t.Fatal(err)
	}
	record.Instance, record.TreePlaced = "an-earlier-instance", "an-earlier-instance"
	record.NewRoot, record.NewRootAsked = true, true
	if err := r.writeMachineRecord(sandboxID, record); err != nil {
		t.Fatal(err)
	}

	// A spec change's create finds the machine under its new ID and
	// finishes the new root, keeping its volume.
	req := machineImportCreate(sandboxID)
	req.Config.SpecFingerprint = workerclient.NewOptString("spec-2")
	if _, err := r.CreateSandbox(ctx, req, false); err != nil {
		t.Fatal(err)
	}
	if f.driver.upgrades != 1 {
		t.Fatalf("upgrades = %d, want the new root asked for given", f.driver.upgrades)
	}
	if inst, err = f.owner.Instance(ctx, "sbx-importcut"); err != nil {
		t.Fatal(err)
	}
	if guest, err = r.engine.Guest(ctx, inst); err != nil {
		t.Fatal(err)
	}
	if got := readMachineFile(t, guest, "/.discobox/data/.working-root/notes.txt"); got != "edited" {
		t.Fatalf("notes after a new root = %q, want the box's own edit", got)
	}
	if staged, err := r.importedTreeStaged(sandboxID); err != nil || staged {
		t.Fatalf("staged after the new root's start = %v, %v; want what was left removed", staged, err)
	}
}

// A tree whose files have more owners than a machine's placement gives back
// is refused by the import, before anything is kept: refused at placement
// instead, it would become a box that never starts, after a transfer had
// archived its source. The limit is the placement's own.
func TestAMachinePoolRefusesAnImportWithMoreOwnersThanItsPlacementGivesBack(t *testing.T) {
	requirePOSIXHost(t)
	f := newMachineFixture(t, nil)
	ctx := context.Background()
	r := f.runtime
	if r.placedTreeOwners != provisioner.MaxTreeOwners {
		t.Fatalf("a machine pool's import limit = %d, want its placement's, %d", r.placedTreeOwners, provisioner.MaxTreeOwners)
	}
	// One owner more than the limit, the extra one refused before the
	// restore would give it its file: owners a test can give files to are
	// few, so the limit is lowered to the one it can.
	r.placedTreeOwners = 1
	uid, gid := os.Getuid(), os.Getgid()
	if uid == 0 {
		uid, gid = 1000, 1000
	}
	var buf bytes.Buffer
	archive := tarsums.NewWriter(&buf)
	for _, h := range []*tar.Header{
		{Name: "data/", Typeflag: tar.TypeDir, Mode: 0o755, Uid: uid, Gid: gid},
		{Name: "data/mine", Typeflag: tar.TypeReg, Mode: 0o644, Uid: uid, Gid: gid},
		{Name: "data/theirs", Typeflag: tar.TypeReg, Mode: 0o644, Uid: uid + 4242, Gid: gid + 4242},
	} {
		if err := archive.WriteHeader(h); err != nil {
			t.Fatal(err)
		}
	}
	if err := archive.Close(); err != nil {
		t.Fatal(err)
	}
	err := r.ImportTree(ctx, "sbx_owners", &buf)
	if !errors.Is(err, ErrTreeRefused) || !strings.Contains(err.Error(), "more than 1 owners other than root") {
		t.Fatalf("import of a tree with two owners where one is given back = %v, want it refused", err)
	}
	if _, statErr := os.Stat(r.sandboxRoot("sbx_owners")); !errors.Is(statErr, fs.ErrNotExist) {
		t.Fatalf("the refused tree left %v, want nothing kept", statErr)
	}
}
