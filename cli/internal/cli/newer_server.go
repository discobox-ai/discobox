package cli

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/ogen-go/ogen/ogenerrors"
	"github.com/ogen-go/ogen/validate"
	"golang.org/x/mod/semver"

	"github.com/discobox-ai/discobox/pkg/version"
)

// newerServer is a server that answered with something this CLI could not
// read because the server is newer than the CLI. Response decoding is strict
// on purpose (ADR 0118): a field added since this CLI was built fails the
// decode rather than being dropped, except in the few types cli/DESIGN.md names
// (ADR 27-01-01-612 §4). That is a server that answered, and the
// one thing that fixes it is upgrading the CLI, so it is said as that rather
// than as a server that did not answer.
type newerServer struct {
	// server is the server as a message names it.
	server string
	// version is what the server reports on its health endpoint, "" when it
	// did not say.
	version string
	// client is this CLI's version.
	client string
	// err is the decode failure itself, printed only under --debug.
	err   error
	debug bool
}

func (e *newerServer) Error() string {
	server := e.server
	if e.version != "" {
		server += " (" + e.version + ")"
	}
	msg := fmt.Sprintf("this CLI (%s) is older than %s and cannot read its answer; upgrade the CLI", e.client, server)
	if e.debug {
		msg += ": " + e.err.Error()
	}
	return msg
}

func (e *newerServer) Unwrap() error { return e.err }

// explainUndecodable turns a response this App's server sent and the CLI
// could not read into a newerServer, when that is what it is: the decode names
// a field this CLI does not know, or the server reports a newer version than
// the CLI's. Not reading it is either of ogen's two failures on a response:
// the body does not decode (DecodeBodyError: a field this CLI does not
// declare), or it decodes and does not validate (validate.Error: an enum value
// this CLI does not know). The generated client validates no request, so a
// validate.Error here is always the server's answer.
//
// Anything else, a failure from a server that is not newer included, comes
// back as it was. So does one from a server that does not answer its health
// endpoint as a Discobox server does: whatever sent the response, it is not
// known to be a newer one. name is the server as a message names it. An error
// that already is a newerServer is returned as it is, so a caller can pass
// on whatever it got.
//
// The server is asked its version only once a response has failed to be
// read, so a request that succeeds costs nothing more.
func (a *App) explainUndecodable(ctx context.Context, name string, err error) error {
	var (
		decode    *ogenerrors.DecodeBodyError
		invalid   *validate.Error
		explained *newerServer
	)
	if errors.As(err, &explained) || (!errors.As(err, &decode) && !errors.As(err, &invalid)) {
		return err
	}
	client := version.String()
	answered, reported, _ := a.serverVersion(ctx)
	if !answered {
		return err
	}
	// The version is the server's own text, and it is printed to the
	// terminal.
	reported = terminalSafe(strings.TrimSpace(reported))
	if !serverIsNewer(err, client, reported) {
		return err
	}
	return &newerServer{server: name, version: reported, client: client, err: err, debug: a.debug}
}

// serverIsNewer is explainUndecodable's test. Two release versions settle it
// either way: a server that is not newer than the CLI sent something else
// wrong. Otherwise — a development build on either side, or a server that
// answered its health endpoint without a version — a field this CLI does not
// know is the sign, since only a newer server sends one.
func serverIsNewer(err error, client, server string) bool {
	if semver.IsValid(client) && semver.IsValid(server) {
		return semver.Compare(server, client) > 0
	}
	return strings.Contains(err.Error(), "unexpected field")
}
