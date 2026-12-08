package terminal

// A revive resumes a terminal's program by running ResumeCommand, the sandbox
// agent's discobox-resume personality, with the resume record in ResumeEnv,
// rather than by typing the program's argv into the shell: the protocol
// forbids making shell text of any part of it (ADR 26-12-04-219).
const (
	ResumeCommand = "discobox-resume"
	ResumeEnv     = "DISCOBOX_RESUME"
)

// Resume is what ResumeEnv carries, as JSON: the argv to execute as it is, and
// the directory to execute it in, empty for where the terminal starts.
type Resume struct {
	Argv []string `json:"argv"`
	Cwd  string   `json:"cwd,omitempty"`
}
