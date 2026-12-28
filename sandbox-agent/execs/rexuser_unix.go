//go:build !windows

package execs

import (
	"os"

	"github.com/discobox-ai/discobox/sandbox-agent/rexexec"
)

// setLaunchUser names the user a rex run's program starts as, the one a
// shim would have switched to.
func setLaunchUser(spec *rexexec.LaunchSpec, user *User) error {
	credential, ok, err := userCredential(user)
	if err != nil || !ok {
		return err
	}
	spec.UID, spec.GID = &credential.Uid, &credential.Gid
	spec.Groups = credential.Groups
	return nil
}

// launchIdentity is who a run of user starts as: nobody named is this
// process's own identity.
func launchIdentity(user *User) (identity, error) {
	var spec rexexec.LaunchSpec
	if err := setLaunchUser(&spec, user); err != nil {
		return identity{}, err
	}
	if spec.UID != nil && spec.GID != nil {
		return identity{uid: *spec.UID, gid: *spec.GID, groups: spec.Groups}, nil
	}
	groups, err := os.Getgroups()
	if err != nil {
		return identity{}, err
	}
	out := identity{uid: uint32(os.Getuid()), gid: uint32(os.Getgid())} //nolint:gosec // ids fit.
	for _, group := range groups {
		out.groups = append(out.groups, uint32(group)) //nolint:gosec // ids fit.
	}
	return out, nil
}

// RunIDs is the user and group a rex run of user starts as.
func RunIDs(user *User) (uid, gid uint32, err error) {
	ids, err := launchIdentity(user)
	return ids.uid, ids.gid, err
}
