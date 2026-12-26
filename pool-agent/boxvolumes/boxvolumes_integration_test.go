package boxvolumes

import (
	"archive/tar"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"os"
	"slices"
	"testing"
	"time"

	cerrdefs "github.com/containerd/errdefs"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/client"

	"github.com/discobox-ai/discobox/harness"
)

const dockerIntegrationEnv = "DISCOBOX_DOCKER_INTEGRATION"

// TestIntegrationSweepRemovesOnlyOrphanedBoxVolumes checks what a fake daemon
// cannot: that a labeled mount takes the place of the image's VOLUME, that the
// volume is still anonymous to RemoveVolumes, and that the daemon's dangling
// and label filters select what Sweep assumes they do.
func TestIntegrationSweepRemovesOnlyOrphanedBoxVolumes(t *testing.T) {
	if os.Getenv(dockerIntegrationEnv) != "1" {
		t.Skipf("set %s=1 to run Docker integration tests", dockerIntegrationEnv)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	cli, err := client.New(client.FromEnv)
	if err != nil {
		t.Fatalf("new docker client: %v", err)
	}
	defer func() { _ = cli.Close() }()

	name := "discobox-boxvolumes-" + fmt.Sprint(time.Now().UnixNano())
	buildVolumeImage(ctx, t, cli, name)

	// volumesOf creates a container and returns the volume at each path.
	volumesOf := func(suffix string, host *container.HostConfig) (string, map[string]string) {
		t.Helper()
		created, err := cli.ContainerCreate(ctx, client.ContainerCreateOptions{
			Name:       name + suffix,
			Config:     &container.Config{Image: name},
			HostConfig: host,
		})
		if err != nil {
			t.Fatalf("create container: %v", err)
		}
		t.Cleanup(func() {
			_, _ = cli.ContainerRemove(context.Background(), created.ID, client.ContainerRemoveOptions{Force: true, RemoveVolumes: true})
		})
		inspect, err := cli.ContainerInspect(ctx, created.ID, client.ContainerInspectOptions{})
		if err != nil {
			t.Fatalf("inspect container: %v", err)
		}
		volumes := map[string]string{}
		for _, m := range inspect.Container.Mounts {
			volume := m.Name
			volumes[m.Destination] = volume
			t.Cleanup(func() {
				_, _ = cli.VolumeRemove(context.Background(), volume, client.VolumeRemoveOptions{})
			})
		}
		if len(volumes) != len(harness.ContainerRuntimeStatePaths) {
			t.Fatalf("volumes = %v, want one at each of %v", volumes, harness.ContainerRuntimeStatePaths)
		}
		return created.ID, volumes
	}
	box := func() *container.HostConfig { return &container.HostConfig{Mounts: WithRuntimeState(nil)} }

	removedID, removed := volumesOf("-removed", box())
	leakedID, leaked := volumesOf("-leaked", box())
	_, stopped := volumesOf("-stopped", box())
	// A container that is not a box's, removed without its volumes: a person's
	// own leftovers, which Sweep must not take.
	personID, person := volumesOf("-person", &container.HostConfig{})

	remove := func(id string, volumes bool) {
		t.Helper()
		if _, err := cli.ContainerRemove(ctx, id, client.ContainerRemoveOptions{RemoveVolumes: volumes}); err != nil {
			t.Fatalf("remove container: %v", err)
		}
	}
	remove(removedID, true)
	remove(leakedID, false)
	remove(personID, false)

	exists := func(volume string) bool {
		t.Helper()
		_, err := cli.VolumeInspect(ctx, volume, client.VolumeInspectOptions{})
		if err != nil && !cerrdefs.IsNotFound(err) {
			t.Fatalf("inspect volume: %v", err)
		}
		return err == nil
	}
	check := func(what string, volumes map[string]string, want bool) {
		t.Helper()
		for path, volume := range volumes {
			if exists(volume) != want {
				t.Errorf("%s volume at %s: exists = %t, want %t", what, path, !want, want)
			}
		}
	}
	check("removed box's", removed, false)
	check("leaked box's, before the sweep,", leaked, true)

	if err := Sweep(ctx, cli, slog.Default()); err != nil {
		t.Fatalf("sweep: %v", err)
	}
	check("leaked box's", leaked, false)
	check("stopped box's", stopped, true)
	check("person's", person, true)
}

// buildVolumeImage builds an image tagged name that declares the sandbox base
// image's VOLUMEs. Nothing runs it.
func buildVolumeImage(ctx context.Context, t *testing.T, cli *client.Client, name string) {
	t.Helper()
	paths, err := json.Marshal(slices.Clone(harness.ContainerRuntimeStatePaths))
	if err != nil {
		t.Fatal(err)
	}
	dockerfile := []byte("FROM scratch\nVOLUME " + string(paths) + "\nCMD [\"/none\"]\n")
	var buildContext bytes.Buffer
	writer := tar.NewWriter(&buildContext)
	if err := writer.WriteHeader(&tar.Header{Name: "Dockerfile", Mode: 0o600, Size: int64(len(dockerfile))}); err != nil {
		t.Fatal(err)
	}
	if _, err := writer.Write(dockerfile); err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	result, err := cli.ImageBuild(ctx, &buildContext, client.ImageBuildOptions{Tags: []string{name}, Remove: true})
	if err != nil {
		t.Fatalf("build image: %v", err)
	}
	defer result.Body.Close()
	output, err := io.ReadAll(result.Body)
	if err != nil {
		t.Fatalf("read build output: %v", err)
	}
	t.Cleanup(func() {
		_, _ = cli.ImageRemove(context.Background(), name, client.ImageRemoveOptions{Force: true})
	})
	if _, err := cli.ImageInspect(ctx, name); err != nil {
		t.Fatalf("image not built: %v\n%s", err, output)
	}
}
