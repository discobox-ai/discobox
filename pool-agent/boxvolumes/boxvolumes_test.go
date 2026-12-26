package boxvolumes

import (
	"slices"
	"testing"

	"github.com/moby/moby/api/types/mount"

	"github.com/discobox-ai/discobox/harness"
)

func TestWithRuntimeStateLabelsEveryStatePathNothingElseMounts(t *testing.T) {
	// One state path is a mount of the box's own, which a second mount there
	// would have Docker refuse as a duplicate.
	given := []mount.Mount{
		{Type: mount.TypeBind, Source: "/srv/data", Target: "/.discobox/data"},
		{Type: mount.TypeBind, Source: "/srv/src", Target: "/var/lib/rancher/"},
	}
	got := WithRuntimeState(given)

	if !slices.EqualFunc(got[:len(given)], given, func(a, b mount.Mount) bool { return a.Source == b.Source && a.Target == b.Target }) {
		t.Fatalf("given mounts = %+v, want them unchanged", got[:len(given)])
	}
	var targets []string
	for _, m := range got[len(given):] {
		if m.Type != mount.TypeVolume || m.Source != "" || m.VolumeOptions == nil || m.VolumeOptions.Labels[Label] == "" {
			t.Fatalf("mount %+v, want an anonymous volume labeled %s", m, Label)
		}
		targets = append(targets, m.Target)
	}
	want := slices.DeleteFunc(slices.Clone(harness.ContainerRuntimeStatePaths), func(p string) bool { return p == "/var/lib/rancher" })
	if !slices.Equal(targets, want) {
		t.Fatalf("volume targets = %v, want %v", targets, want)
	}
}
