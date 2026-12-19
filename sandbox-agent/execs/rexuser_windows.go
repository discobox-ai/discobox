package execs

import "github.com/discobox-ai/discobox/sandbox-agent/rexexec"

// setLaunchUser has no one to name: a Windows box has no rex runs.
func setLaunchUser(*rexexec.LaunchSpec, *User) error { return nil }

// launchIdentity is nobody's on Windows, which has no rex runs.
func launchIdentity(*User) (identity, error) { return identity{}, nil }

// RunIDs is nobody's on Windows, which has no rex runs.
func RunIDs(*User) (uid, gid uint32, err error) { return 0, 0, nil }
