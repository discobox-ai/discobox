//go:build !linux

package server

import (
	"github.com/discobox-ai/discobox/sandbox-agent/execs"
	"github.com/discobox-ai/discobox/sandbox-agent/rexexec"
	agentstore "github.com/discobox-ai/discobox/sandbox-agent/store"
	"github.com/discobox-ai/discobox/sandbox-agent/terminal"
)

// newRexRuntime is nil: rex runs as a box's server on Linux alone.
func newRexRuntime(Config, *agentstore.Store, func() *execs.Manager, func() *terminal.Service) *rexexec.Runtime {
	return nil
}
