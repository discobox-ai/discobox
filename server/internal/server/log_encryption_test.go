package server

import (
	"strings"
	"testing"

	"github.com/discobox-ai/discobox/server/internal/store"
)

// With no provider, a database outside the data directory is warned about on
// every start, whatever it holds yet: the server's private keys are in it. The
// default SQLite file in the data directory is where the key files were, and
// is reported only when it holds unsealed secrets.
func TestLogEncryptionWarnsOfUnsealedKeysOutsideTheDataDirectory(t *testing.T) {
	out := captureLog(t)
	logEncryption(nil, store.EncryptionReport{}, true)
	if got := out.String(); got != "" {
		t.Fatalf("the data directory's database with nothing unsealed: log = %q, want nothing", got)
	}
	logEncryption(nil, store.EncryptionReport{}, false)
	if got := out.String(); !strings.Contains(got, "outside its data directory") || !strings.Contains(got, "set encryption.provider") {
		t.Fatalf("a database outside the data directory: log = %q, want a warning naming encryption.provider", got)
	}
}
