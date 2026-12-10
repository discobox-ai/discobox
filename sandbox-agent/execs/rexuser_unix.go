//go:build !windows

package execs

import "github.com/discobox-ai/discobox/sandbox-agent/rexexec"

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
