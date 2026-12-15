package execs

import "github.com/discobox-ai/discobox/sandbox-agent/rexexec"

// setLaunchUser has no one to name: a Windows box has no rex runs.
func setLaunchUser(*rexexec.LaunchSpec, *User) error { return nil }
