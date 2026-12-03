// Package agentcontainers is the identity of the containers a pool agent makes
// on its Docker daemon, sandboxes and snapshot builds, and the removal of one
// pool's own when that pool is deleted from a daemon it shares with other pools
// (ADR 26-11-19-441).
//
// The agent names and labels its containers with these conventions, and the
// server's Docker engine finds them by the same ones when it deletes a pool, so
// the conventions live in one place both import. The project and pool labels
// are also the ones the engine puts on what it makes for a pool (its
// container, console and one-shots): every Discobox container on a daemon
// names its project and pool with them, and only a sandbox or a snapshot
// build is the agent's.
package agentcontainers

import (
	"context"
	"errors"
	"fmt"
	"strings"

	cerrdefs "github.com/containerd/errdefs"
	"github.com/moby/moby/client"
)

const (
	// LabelManaged marks a sandbox container.
	LabelManaged = "discobox.sandbox.managed"
	// LabelProject and LabelPool name the project and pool a container is
	// for. Every container an agent makes carries both, and so does every
	// container the server's engine makes for a pool.
	LabelProject = "discobox.project_id"
	LabelPool    = "discobox.pool_id"
	// SnapshotBuildPrefix begins every snapshot build container's name, which
	// is how a build is found: a build's labels reach every container started
	// from its snapshot, so it carries only its project's and pool's, which
	// every container of the pool carries, and none saying it is a build.
	SnapshotBuildPrefix = "discobox-snapshot-"
)

// SnapshotBuildName is the name of pool poolID's build container for the
// build named build.
func SnapshotBuildName(poolID, build string) string {
	return snapshotBuildPoolPrefix(poolID) + build
}

func snapshotBuildPoolPrefix(poolID string) string {
	return SnapshotBuildPrefix + poolID + "-"
}

// OwnedBy reports whether a container with labels and names (as Docker lists
// them, each with its leading slash) was made by the agent of pool poolID in
// project projectID: both labels match exactly, and it is a sandbox or one of
// that pool's snapshot builds. Anything else, a sibling pool's container or a
// container of another kind that happens to carry the labels, is not.
func OwnedBy(projectID, poolID string, labels map[string]string, names []string) bool {
	if projectID == "" || poolID == "" || labels[LabelProject] != projectID || labels[LabelPool] != poolID {
		return false
	}
	if labels[LabelManaged] == "true" {
		return true
	}
	prefix := snapshotBuildPoolPrefix(poolID)
	for _, name := range names {
		if strings.HasPrefix(strings.TrimPrefix(name, "/"), prefix) {
			return true
		}
	}
	return false
}

// RemovePool removes every container, running or stopped, that the agent of
// pool poolID in project projectID made on cli's daemon (OwnedBy), by ID, with
// its anonymous volumes. A container already gone counts as removed. It
// tries every container and returns each failure, a list's included, so a
// caller that retries removes what is left: a pool's deletion must not finish
// with any of them still on the daemon.
//
// The caller stops the pool's agent first, so it starts nothing new while its
// containers go.
func RemovePool(ctx context.Context, cli *client.Client, projectID, poolID string) error {
	if projectID == "" || poolID == "" {
		return fmt.Errorf("remove a pool's agent containers: project ID %q and pool ID %q are both required", projectID, poolID)
	}
	listed, err := cli.ContainerList(ctx, client.ContainerListOptions{
		All:     true,
		Filters: client.Filters{}.Add("label", LabelProject+"="+projectID).Add("label", LabelPool+"="+poolID),
	})
	if err != nil {
		return fmt.Errorf("list pool %s's agent containers: %w", poolID, err)
	}
	var errs []error
	for _, ctr := range listed.Items {
		if !OwnedBy(projectID, poolID, ctr.Labels, ctr.Names) {
			continue
		}
		if _, err := cli.ContainerRemove(ctx, ctr.ID, client.ContainerRemoveOptions{Force: true, RemoveVolumes: true}); err != nil && !cerrdefs.IsNotFound(err) {
			errs = append(errs, fmt.Errorf("remove pool %s's container %s %v: %w", poolID, ctr.ID, ctr.Names, err))
		}
	}
	return errors.Join(errs...)
}
