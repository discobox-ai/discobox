package cli

import (
	"regexp"
	"testing"
)

// noServer is an address nothing listens on.
const noServer = "http://127.0.0.1:1"

func TestVersion(t *testing.T) {
	t.Parallel()
	t.Run("Asking for the version prints the client's and the server's, however it is asked", func(t *testing.T) {
		t.Parallel()
		client, server := versions(t)
		want := "client version " + client + "\nserver version " + server + "\n"
		for _, spelling := range []string{"version", "--version", "-v"} {
			res := try(t, spelling)
			if res.code != 0 {
				t.Fatalf("exit code = %d, want 0", res.code)
			}
			if res.stdout != want {
				t.Fatalf("stdout = %q, want %q", res.stdout, want)
			}
			if res.stderr != "" {
				t.Fatalf("stderr = %q, want nothing", res.stderr)
			}
		}
	})

	t.Run("Asking for the version with --client leaves the server's out", func(t *testing.T) {
		t.Parallel()
		client, _ := versions(t)
		if got, want := run(t, "version", "--client"), "client version "+client+"\n"; got != want {
			t.Fatalf("stdout = %q, want %q", got, want)
		}
		var listed map[string]*string
		parseJSON(t, run(t, "version", "--client", "-o", "json"), &listed)
		if len(listed) != 1 || listed["client"] == nil || *listed["client"] != client {
			t.Fatalf("JSON = %v, want only client, %q", listed, client)
		}
	})

	t.Run("Asking for the version of a server that is not there says it is unavailable and succeeds", func(t *testing.T) {
		t.Parallel()
		client, _ := versions(t)
		if got, want := run(t, "version", "--server", noServer), "client version "+client+"\nserver version unavailable\n"; got != want {
			t.Fatalf("stdout = %q, want %q", got, want)
		}
		var listed map[string]*string
		parseJSON(t, run(t, "version", "--server", noServer, "-o", "json"), &listed)
		if server, ok := listed["server"]; !ok || server != nil {
			t.Fatalf("JSON = %v, want server to be null", listed)
		}
		if listed["client"] == nil || *listed["client"] != client {
			t.Fatalf("JSON = %v, want client to be %q", listed, client)
		}
	})

	t.Run("Asking for the version with an argument or an unknown flag is refused", func(t *testing.T) {
		t.Parallel()
		checkRefused(t, try(t, "version", "extra"), "unknown command \"extra\" for \"discobox version\"\n")
		checkRefused(t, try(t, "version", "--nope"), "unknown flag: --nope\n")
	})
}

// aVersion is a release such as v0.21.0-rc.2, or a build's commit.
var aVersion = regexp.MustCompile(`^(v?[0-9]+\.[0-9]+\.[0-9]+\S*|[0-9a-f]{7,}\S*)$`)

// versions are the client's version and the server's, as `discobox version -o
// json` writes them.
func versions(t *testing.T) (client, server string) {
	t.Helper()
	var listed struct {
		Client string `json:"client"`
		Server string `json:"server"`
	}
	parseJSON(t, run(t, "version", "-o", "json"), &listed)
	for _, version := range []string{listed.Client, listed.Server} {
		if !aVersion.MatchString(version) {
			t.Fatalf("client = %q, server = %q, want two versions", listed.Client, listed.Server)
		}
	}
	return listed.Client, listed.Server
}
