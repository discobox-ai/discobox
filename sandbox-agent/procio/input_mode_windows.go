package procio

import "os"

// ReadInputMode is unavailable on ConPTY, which has no Unix line discipline.
func ReadInputMode(*os.File) *InputMode { return nil }
