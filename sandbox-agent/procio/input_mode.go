package procio

// InputMode is the kernel's line discipline for the current terminal.
type InputMode struct {
	Echo      bool `json:"echo"`
	Canonical bool `json:"canonical"`
	Signals   bool `json:"signals"`
}
