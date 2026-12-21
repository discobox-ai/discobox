package cli

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/spf13/cobra"

	apiclientgen "github.com/discobox-ai/discobox/api/gen"
	apimodel "github.com/discobox-ai/discobox/api/model"
	"github.com/discobox-ai/discobox/pkg/execcaller"
)

// callerKinds are the kinds --caller completes. Any other value is an ID or a
// credential, or a kind a newer server records.
var callerKinds = []string{
	execcaller.KindUser, execcaller.KindPerson, execcaller.KindWorkload, execcaller.KindSandbox,
	execcaller.KindServer, execcaller.KindAgent, execcaller.Unknown,
}

const callerFlagHelp = `Only %s this caller: a kind (user, person, workload, sandbox, server, agent), an ID or a credential as listed, or "unknown" for those with no recorded caller`

func addCallerFlag(cmd *cobra.Command, caller *string, help string) {
	cmd.Flags().StringVar(caller, "caller", "", help)
	_ = cmd.RegisterFlagCompletionFunc("caller", cobra.FixedCompletions(callerKinds, cobra.ShellCompDirectiveNoFileComp))
}

// callerFlag is the filter --caller asks for, empty for none. A flag given an
// empty value is refused: a script whose variable came out empty would
// otherwise be shown everybody's.
func callerFlag(cmd *cobra.Command, value string) (string, error) {
	value = strings.TrimSpace(value)
	if value == "" && cmd.Flags().Changed("caller") {
		return "", errors.New("--caller needs a value: a kind, an ID, a credential, or unknown")
	}
	return value, nil
}

// checkCallerFilter refuses an answer to a filtered request that does not say
// it was filtered. A discobox's agent, or a server, from before the filter
// ignores it and answers with everybody's, which must never be shown as the
// caller's (ADR 26-12-21-903 §5).
func checkCallerFilter(asked, answered string) error {
	if asked == "" || asked == answered {
		return nil
	}
	return errors.New("the discobox's agent or the server is too old to filter by caller; leave out --caller to list everyone's")
}

// callerNames is the names a reader sees beside the IDs an exec's caller is
// recorded by. The record holds no name (ADR 26-12-21-903 §3), so each is
// looked up in a listing the reader may make themselves. A lookup that fails,
// or finds nothing, leaves the ID as it is and never fails what is being read.
//
// It keeps what it found, so a followed trail asks again only for an ID it has
// not met. It is not for concurrent use. A nil one knows no names.
type callerNames struct {
	client    *apiclientgen.Client
	projectID string
	// asked is every ID looked up, found or not, and names those found.
	asked map[string]bool
	names map[string]string
}

func newCallerNames(client *apiclientgen.Client, projectID string) *callerNames {
	return &callerNames{client: client, projectID: projectID, asked: map[string]bool{}, names: map[string]string{}}
}

// callerNamesTimeout bounds one lookup, which only decorates an answer already
// in hand.
const callerNamesTimeout = 5 * time.Second

// resolve looks up the names of callers it has not looked up before, each kind
// by the one listing that has them all.
func (n *callerNames) resolve(ctx context.Context, callers []apimodel.SandboxExecCaller) {
	var boxes, keys, peers bool
	unmet := func(id string) bool {
		if id == "" || n.asked[id] {
			return false
		}
		n.asked[id] = true
		return true
	}
	for _, caller := range callers {
		if caller.Kind == execcaller.KindSandbox && unmet(caller.ID.Or("")) {
			boxes = true
		}
		credential := caller.Credential.Or("")
		if _, ok := execcaller.SSHKey(credential); ok && unmet(credential) {
			keys = true
		}
		if _, ok := execcaller.PeerID(credential); ok && unmet(credential) {
			peers = true
		}
	}
	if !boxes && !keys && !peers {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, callerNamesTimeout)
	defer cancel()
	if boxes {
		res, err := n.client.ListSandboxes(ctx, apiclientgen.ListSandboxesParams{ProjectId: n.projectID, View: apiclientgen.NewOptListSandboxesView(apiclientgen.ListSandboxesViewSummary)})
		if err == nil {
			if body, err := expectResponse[apimodel.ListSandboxesBody](res); err == nil {
				for _, box := range body.GetSandboxes() {
					n.names[box.ID] = sandboxName(box)
				}
			}
		}
	}
	if keys {
		res, err := n.client.ListSSHKeys(ctx, apiclientgen.ListSSHKeysParams{ProjectId: n.projectID})
		if err == nil {
			if body, err := expectResponse[apimodel.ListSSHKeysBody](res); err == nil {
				for _, key := range body.GetSshKeys() {
					n.names[execcaller.SSHKeyCredential(key.ID)] = key.Name.Or(key.Comment.Or(""))
				}
			}
		}
	}
	if peers {
		res, err := n.client.ListPeers(ctx)
		if err == nil {
			if body, err := expectResponse[apimodel.ListPeersBody](res); err == nil {
				for _, peer := range body.GetPeers() {
					n.names[execcaller.PeerCredential(peer.ID)] = peer.Name.Or("")
				}
			}
		}
	}
}

// name is value with the name found for it, if any: "sbx_1 (build)". Both are
// escaped, since a discobox records the one and may choose the other.
func (n *callerNames) name(value string) string {
	label := terminalSafe(value)
	if n != nil && n.names[value] != "" {
		label += " (" + terminalSafe(n.names[value]) + ")"
	}
	return label
}

// label is a caller in a listing: its kind, its ID with the name the reader
// may look up, what it was authenticated by, and what the operation was for.
// The ID and the credential are written as --caller takes them. A
// discobox with no name to show, one deleted since among them, is followed by
// the user it acted for. Nobody recorded is "unknown".
func (n *callerNames) label(caller apiclientgen.OptSandboxExecCaller) string {
	return n.describe(caller, false)
}

// detail is label with the user a discobox acted for always named.
func (n *callerNames) detail(caller apiclientgen.OptSandboxExecCaller) string {
	return n.describe(caller, true)
}

func (n *callerNames) describe(opt apiclientgen.OptSandboxExecCaller, full bool) string {
	caller, ok := opt.Get()
	if !ok || caller.Kind == "" {
		return execcaller.Unknown
	}
	label := terminalSafe(caller.Kind)
	id := caller.ID.Or("")
	if id != "" {
		label += " " + n.name(id)
	}
	if user := caller.User.Or(""); user != "" && (full || n == nil || n.names[id] == "") {
		label += " for " + terminalSafe(user)
	}
	if credential := caller.Credential.Or(""); credential != "" {
		label += " via " + n.name(credential)
	}
	if reason := caller.Reason.Or(""); reason != "" {
		label += " (" + terminalSafe(reason) + ")"
	}
	return label
}

// execCallers and eventCallers are the callers a listing's records name.
func execCallers(execs []apimodel.SandboxExec) []apimodel.SandboxExecCaller {
	return recordedCallers(execs, func(exec apimodel.SandboxExec) apiclientgen.OptSandboxExecCaller { return exec.Caller })
}

func eventCallers(events []apimodel.SandboxExecEvent) []apimodel.SandboxExecCaller {
	return recordedCallers(events, func(event apimodel.SandboxExecEvent) apiclientgen.OptSandboxExecCaller { return event.Caller })
}

func recordedCallers[T any](records []T, of func(T) apiclientgen.OptSandboxExecCaller) []apimodel.SandboxExecCaller {
	callers := make([]apimodel.SandboxExecCaller, 0, len(records))
	for _, record := range records {
		if caller, ok := of(record).Get(); ok {
			callers = append(callers, caller)
		}
	}
	return callers
}
