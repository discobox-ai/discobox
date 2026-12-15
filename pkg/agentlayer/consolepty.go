package agentlayer

import "strconv"

// ConsolePTYCommand is the agent's pool console helper (ADR 26-12-11-469 §1):
// it runs a program on a pty it allocates and speaks execstream frames over
// its stdin and stdout, so a console reached by an exec with no terminal can
// still be one.
//
// It is spelled as a flag, not a subcommand: an agent from before it takes a
// bare word it does not know as an argument and starts as the box's agent,
// while a flag it does not know makes it exit with ConsolePTYUnknownExit.
const ConsolePTYCommand = "--console-pty"

// ConsolePTYUnknownExit is the status an agent from before ConsolePTYCommand
// exits with when run with it: its flag set's refusal of an unknown flag.
const ConsolePTYUnknownExit = 2

// ConsolePTYNoAgentExit is the status a backend's guard ends the helper's exec
// with when the host has no agent to run it, writing nothing: a shell's status
// for a command that is not there.
const ConsolePTYNoAgentExit = 127

// ConsolePTYArgs are the arguments that run agent's console helper at a
// terminal of rows by cols (either zero leaves the pty's default), running
// command, or a login shell when it is empty.
func ConsolePTYArgs(agent string, rows, cols int, command []string) []string {
	args := []string{agent, ConsolePTYCommand}
	if rows > 0 && cols > 0 {
		args = append(args, "--rows", strconv.Itoa(rows), "--cols", strconv.Itoa(cols))
	}
	if len(command) > 0 {
		args = append(args, "--")
		args = append(args, command...)
	}
	return args
}
