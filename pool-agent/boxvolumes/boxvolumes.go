// Package boxvolumes labels the anonymous volumes of a box's container and
// removes the ones no container has any more.
//
// The sandbox base image declares each container runtime's state directory as
// a VOLUME (ADR 26-11-23-993 §2). Docker names and labels such a volume with
// nothing that says it was a box's, so once its container is gone it cannot be
// told apart from a volume a person left on the same daemon. A box's container
// therefore mounts each of those paths as an anonymous volume carrying Label.
// Docker still removes it with its container (RemoveVolumes), and Sweep
// removes one a removal left behind.
package boxvolumes

import (
	"context"
	"fmt"
	"log/slog"
	"path"
	"slices"

	cerrdefs "github.com/containerd/errdefs"
	"github.com/moby/moby/api/types/mount"
	"github.com/moby/moby/client"

	"github.com/discobox-ai/discobox/harness"
)

// Label marks an anonymous volume that holds a box's container-runtime state.
// It is the boundary of what Sweep may remove on a daemon Discobox shares with
// a person's own volumes.
const Label = "discobox.runtime_state"

// WithRuntimeState is mounts plus a labeled anonymous volume at each
// container-runtime state path that mounts does not already target. It takes
// the place of the image's VOLUME at that path.
func WithRuntimeState(mounts []mount.Mount) []mount.Mount {
	out := slices.Clone(mounts)
	for _, target := range harness.ContainerRuntimeStatePaths {
		if slices.ContainsFunc(mounts, func(m mount.Mount) bool { return path.Clean(m.Target) == target }) {
			continue
		}
		out = append(out, mount.Mount{
			Type:          mount.TypeVolume,
			Target:        target,
			VolumeOptions: &mount.VolumeOptions{Labels: map[string]string{Label: "true"}},
		})
	}
	return out
}

// Sweep removes the labeled volumes no container refers to, running or
// stopped. Such a volume's container is gone, and a box never takes another
// container's runtime state (ADR 26-11-23-993 §3), so nothing will mount it
// again. It is not scoped to a pool: a deleted pool's volumes have no other
// agent to remove them.
//
// A volume the daemon will not remove is logged and left for the next pass.
func Sweep(ctx context.Context, cli *client.Client, logger *slog.Logger) error {
	list, err := cli.VolumeList(ctx, client.VolumeListOptions{
		Filters: client.Filters{}.Add("dangling", "true").Add("label", Label),
	})
	if err != nil {
		return fmt.Errorf("list orphaned box volumes: %w", err)
	}
	removed := 0
	for _, volume := range list.Items {
		// Without force, so one a container took since the list stays.
		if _, err := cli.VolumeRemove(ctx, volume.Name, client.VolumeRemoveOptions{}); err != nil {
			if !cerrdefs.IsNotFound(err) {
				logger.DebugContext(ctx, "keep orphaned box volume", "volume", volume.Name, "error", err)
			}
			continue
		}
		removed++
	}
	if removed > 0 {
		logger.InfoContext(ctx, "removed orphaned box volumes", "count", removed)
	}
	return nil
}
