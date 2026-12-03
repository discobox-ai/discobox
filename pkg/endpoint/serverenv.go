package endpoint

import (
	"os"

	"github.com/joho/godotenv"
)

// ServerEnvFile is the env file LoadServerEnvFile reads by default, and
// ServerEnvFileVar names a different one.
//
// Deliberately not `.env`. A server that loads whatever `.env` sits in the
// current directory silently reconfigures itself from an unrelated project's
// file, which is how a hand-built binary run from a source tree ends up
// pointing at a development image or database nobody asked for. Development
// still wants that file, so the dev loop names it — `.wnb.yaml` runs the server
// with `DISCOBOX_ENV_FILE=.env` — rather than the server guessing.
const (
	ServerEnvFile    = ".discobox-server.env"
	ServerEnvFileVar = "DISCOBOX_ENV_FILE"
)

// LoadServerEnvFile reads ServerEnvFile, or the file ServerEnvFileVar names,
// into the process environment. Set ServerEnvFileVar to the empty string to
// load nothing.
//
// A missing file is not an error: the file is an optional convenience, and
// every setting it carries can be set in the environment directly. The
// environment wins — godotenv never replaces a variable that is already set —
// so an explicit `DISCOBOX_...=x discobox-server` still means what it says.
//
// The server calls it before its config.Load reads the environment, and the
// dev loop's run step (internal/cmd/discobox-dev-server) before ServerLogPath,
// so both resolve the same state directory from the same file.
func LoadServerEnvFile() {
	name, ok := os.LookupEnv(ServerEnvFileVar)
	if !ok {
		name = ServerEnvFile
	}
	if name == "" {
		return
	}
	_ = godotenv.Load(name)
}
