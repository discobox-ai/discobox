package access

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"sort"
	"strings"
	"time"

	"github.com/discobox-ai/discobox/pkg/agentcreds"
)

func runList(ctx context.Context, args []string) int {
	var structured, routes bool
	flags := flag.NewFlagSet(Name+" list", flag.ContinueOnError)
	flags.BoolVar(&structured, "json", false, "emit JSON")
	flags.BoolVar(&routes, "routes", false, "also show the routes each credential may be sent on")
	if !parse(flags, args) {
		return exitUsage
	}
	out := newEmitter(structured)

	credentials, err := newClient().List(ctx, agentcreds.ListQuery{Routes: routes})
	if err != nil {
		return out.report(err)
	}
	if credentials == nil {
		credentials = []agentcreds.Credential{}
	}
	out.emit(agentcreds.ListResponse{Credentials: credentials}, func(w io.Writer) {
		if len(credentials) == 0 {
			fmt.Fprintln(w, "No credentials are granted to this sandbox.")
			fmt.Fprintf(w, "Ask for one with: %s request --name NAME --env-var VAR --route ROUTE... --justification \"what for\"\n", Name)
			return
		}
		for _, credential := range credentials {
			writeCredential(w, credential, routes)
		}
	})
	return exitOK
}

// runEnv prints the variables credentials are delivered in now, as export
// lines a POSIX shell evaluates, sorted so the output is stable. Each value is
// single-quoted, a quote inside closed, escaped and reopened, so nothing in it
// is read by the shell.
func runEnv(ctx context.Context, args []string) int {
	var structured bool
	flags := flag.NewFlagSet(Name+" env", flag.ContinueOnError)
	flags.BoolVar(&structured, "json", false, "emit JSON")
	if !parse(flags, args) {
		return exitUsage
	}
	out := newEmitter(structured)
	if flags.NArg() > 0 {
		return usageError(out, "unexpected argument %q: env takes none", flags.Arg(0))
	}
	variables, err := newClient().Environment(ctx)
	if err != nil {
		return out.report(err)
	}
	if variables == nil {
		variables = map[string]string{}
	}
	out.emit(agentcreds.EnvironmentResponse{Variables: variables}, func(w io.Writer) {
		names := make([]string, 0, len(variables))
		for name := range variables {
			names = append(names, name)
		}
		sort.Strings(names)
		for _, name := range names {
			fmt.Fprintf(w, "export %s='%s'\n", name, strings.ReplaceAll(variables[name], "'", `'\''`))
		}
	})
	return exitOK
}

// writeCredential is one credential on one line: where it is delivered, where
// it may go, and how long it lasts. A delegation is delivered nowhere, so its
// line says what it is instead of naming a variable. With routes, the route
// lists it is held to follow, under the grant they are of.
func writeCredential(w io.Writer, credential agentcreds.Credential, routes bool) {
	delivered := credential.EnvVar
	if credential.SSHIdentity {
		delivered = "SSH key, used by the pool"
	}
	switch {
	case credential.Purpose == agentcreds.PurposeDelegate:
		delivered = "delegate: give it to the discoboxes you create"
	case credential.Raw == agentcreds.RawEnv:
		delivered = credential.EnvVar + ", the value itself"
		if credential.FileVar != "" {
			delivered += ", its file in " + credential.FileVar
		}
	case credential.Raw == agentcreds.RawFile:
		delivered = credential.EnvVar + ", the path of a file holding the value"
	}
	if len(credential.Grants) < 2 {
		fmt.Fprintf(w, "%s (%s → %s) %s\n", credential.Name, delivered, strings.Join(credential.Hosts, ", "), expiry(credential.ExpiresAt))
		if routes {
			lists := credential.RouteLists
			if len(credential.Grants) == 1 {
				lists = credential.Grants[0].RouteLists
			}
			writeRouteLists(w, "  ", lists)
		}
	} else {
		// Held to several grants (ADR 26-11-03-329 §6): each its own line, so
		// what goes when an addition lapses, and what stays, is read off it.
		fmt.Fprintf(w, "%s (%s), under %d grants:\n", credential.Name, delivered, len(credential.Grants))
		for _, grant := range credential.Grants {
			what := "  binding"
			if grant.Adds {
				what = "  added"
			}
			fmt.Fprintf(w, "%s → %s %s\n", what, strings.Join(grant.Hosts, ", "), expiry(grant.ExpiresAt))
			if routes {
				writeRouteLists(w, "    ", grant.RouteLists)
			}
		}
	}
	for _, rejection := range credential.Rejections {
		writeRejection(w, rejection)
	}
	if credential.Delivery == agentcreds.DeliveryPending {
		fmt.Fprintf(w, "  PENDING DELIVERY: granted, and not usable in this discobox yet: %s\n", credential.Awaiting)
	}
}

// writeRouteLists are the route lists one grant or delegation is held to, each
// route on a line of its own in the typed form a request names it in. Lists
// the service did not report are said to be so, never shown as none: a service
// that predates the question ignores it.
func writeRouteLists(w io.Writer, indent string, lists []agentcreds.RouteList) {
	if len(lists) == 0 {
		fmt.Fprintf(w, "%sroutes not reported: the credentials service is older than this command, or there are too many to list\n", indent)
		return
	}
	if len(lists) > 1 {
		fmt.Fprintf(w, "%sa request must match a route in each of these %d lists:\n", indent, len(lists))
	}
	for _, list := range lists {
		whose := list.Source
		switch list.Source {
		case agentcreds.RouteSourceSecret:
			whose = "the credential's own routes"
		case agentcreds.RouteSourceConstraint:
			whose = "a further limit on the credential"
		case agentcreds.RouteSourceBinding:
			whose = "the routes granted here"
		case agentcreds.RouteSourceParent:
			whose = "the delegation it was handed on under"
		}
		if len(list.Routes) == 0 {
			fmt.Fprintf(w, "%s%s: none, so nothing is allowed\n", indent, whose)
			continue
		}
		fmt.Fprintf(w, "%s%s:\n", indent, whose)
		for _, route := range list.Routes {
			fmt.Fprintf(w, "%s  %s\n", indent, route)
		}
	}
}

// writeRejection is a host refusing the credential, under the credential's
// line: held is not the same as working, and the agent is the one that would
// otherwise find out by retrying (#1745). It is advice, not a verdict: the
// refusal was seen in the project, by whichever discobox sent it there, so it
// says so, and what to do once the agent's own requests are refused too.
func writeRejection(w io.Writer, rejection agentcreds.CredentialRejection) {
	why := rejection.Reason
	switch rejection.Reason {
	case agentcreds.RejectionUnrefreshable:
		why = "nothing to renew it by"
	case agentcreds.RejectionRefreshFailed:
		why = "renewing it was refused"
	case agentcreds.RejectionRejectedAfterRefresh:
		why = "refused again after renewing"
	}
	fmt.Fprintf(w, "  REFUSED by %s (seen in this project, last %s, since %s): %s; if your requests there get 401 too, retrying will not help: a person has to replace it\n",
		rejection.Host, rejection.LastRejectedAt.UTC().Format(time.RFC3339), rejection.FirstRejectedAt.UTC().Format(time.RFC3339), why)
}

// expiry says how long a credential lasts, including that it lasts forever:
// the approver picks the lifetime, not the agent, so an agent that asked for
// an hour and was given forever would otherwise go on believing its own ask
// and request the same credential again once the hour had passed.
func expiry(expiresAt *time.Time) string {
	if expiresAt == nil {
		return "[never expires]"
	}
	return fmt.Sprintf("[expires %s]", expiresAt.Format(time.RFC3339))
}

// requestInput is the JSON body `request --json` reads from stdin. It is the
// protocol's RequestBody plus the two fields that describe how the CLI should
// behave rather than what to ask for, so one document says everything.
//
// The top-level destinations (hosts, routes, policies) and envVar are the use
// part; delegate is the delegate part (ADR 26-11-02-022 §1). A policy names a
// file and its arguments: the CLI reads the file and sends its document.
//
// GrantTTLSeconds and TimeoutSeconds sit side by side and mean different
// things: the first is how long the agent asks to keep the credential, the
// second how long this process waits for somebody to answer.
type requestInput struct {
	SSHIdentity     bool           `json:"sshIdentity,omitempty"`
	Name            string         `json:"name"`
	EnvVar          string         `json:"envVar"`
	Add             bool           `json:"add,omitempty"`
	Hosts           []string       `json:"hosts,omitempty"`
	Routes          []string       `json:"routes,omitempty"`
	Policies        []policyInput  `json:"policies,omitempty"`
	Delegate        *delegateInput `json:"delegate,omitempty"`
	Justification   string         `json:"justification,omitempty"`
	GrantTTLSeconds int64          `json:"grantTTLSeconds,omitempty"`
	Wait            bool           `json:"wait,omitempty"`
	TimeoutSeconds  int            `json:"timeoutSeconds,omitempty"`
	// DeliveryTimeoutSeconds is --delivery-timeout.
	DeliveryTimeoutSeconds int `json:"deliveryTimeoutSeconds,omitempty"`
}

// policyInput is one policy file and its arguments, as an agent names it.
type policyInput struct {
	File string            `json:"file"`
	Args map[string]string `json:"args,omitempty"`
}

// delegateInput is the delegate part: routes or policies, and no variable.
type delegateInput struct {
	Routes   []string      `json:"routes,omitempty"`
	Policies []policyInput `json:"policies,omitempty"`
}

func runRequest(ctx context.Context, args []string) int {
	var (
		input          requestInput
		hosts          hostList
		routes         routeList
		delegateRoutes routeList
		policies       policyScopes
		structured     bool
		timeout        time.Duration
		delivery       time.Duration
		ttl            time.Duration
	)
	flags := flag.NewFlagSet(Name+" request", flag.ContinueOnError)
	flags.BoolVar(&structured, "json", false, "read the request as JSON on stdin and emit JSON")
	flags.StringVar(&input.Name, "name", "", "credential name (e.g. github)")
	flags.StringVar(&input.EnvVar, "env-var", "", "environment variable to deliver it in, to use it")
	flags.BoolVar(&input.SSHIdentity, "ssh", false, "request an SSH key, which the pool authenticates with when this discobox's SSH reaches one of the hosts")
	flags.BoolVar(&input.Add, "add", false, "ask for these routes in addition to what you hold, for their own lifetime, leaving what you hold as it is; without it the request is your whole use of the credential")
	flags.Var(&hosts, "hosts", "exact hosts you will send it to, comma-separated or repeated; *.example.com is the hosts beneath example.com")
	flags.Var(&routes, "route", "a route you will send it on, "+routeSyntax+"; repeat for more")
	flags.Var(policyFlag{&policies, false}, "policy", "a credential policy file naming the routes you will send it on; repeat for more")
	flags.Var(routeListFlag{&delegateRoutes}, "delegate-route", "a route the discoboxes you create may send it on, "+routeSyntax+"; repeat for more")
	flags.Var(policyFlag{&policies, true}, "delegate-policy", "a credential policy file naming the routes the discoboxes you create may send it on; repeat for more")
	flags.Var(policyArgFlag{&policies}, "policy-arg", "NAME=VALUE, an argument of the --policy or --delegate-policy before it")
	flags.StringVar(&input.Justification, "justification", "", "why you need it: the task and its target")
	flags.DurationVar(&ttl, "ttl", 0, "how long you ask to keep it (e.g. 30m, 4h); the approver may choose otherwise")
	flags.BoolVar(&input.Wait, "wait", false, "block until the request is answered")
	flags.DurationVar(&timeout, "timeout", time.Hour, "how long --wait waits before giving up")
	flags.DurationVar(&delivery, "delivery-timeout", agentcreds.DefaultDeliveryTimeout, "how long --wait waits, once granted, for the credential to be usable here")
	if !parse(flags, args) {
		return exitUsage
	}
	out := newEmitter(structured)
	if rest := flags.Args(); len(rest) > 0 {
		return usageError(out, "unexpected argument %q: name the credential with --name, its variable with --env-var and where it goes with --route, --hosts or --policy", rest[0])
	}

	if structured {
		// The body replaces the flags rather than merging with them: two
		// sources for one field is a silent-precedence bug waiting to be
		// reported as "it ignored my justification".
		decoded, err := readRequestBody(os.Stdin)
		if err != nil {
			return usageError(out, "%v", err)
		}
		input = decoded
		if input.TimeoutSeconds > 0 {
			timeout = time.Duration(input.TimeoutSeconds) * time.Second
		}
		if input.DeliveryTimeoutSeconds > 0 {
			delivery = time.Duration(input.DeliveryTimeoutSeconds) * time.Second
		}
	} else {
		input.Hosts, input.Routes, input.Policies = hosts, routes, policies.use
		if len(delegateRoutes) > 0 || len(policies.delegate) > 0 {
			input.Delegate = &delegateInput{Routes: delegateRoutes, Policies: policies.delegate}
		}
		// Refused here rather than rounded: a lifetime truncated to zero
		// seconds would go out as no ask at all.
		if ttl < 0 || ttl%time.Second != 0 {
			return usageError(out, "--ttl %s is not a lifetime: give a positive whole number of seconds, such as 30m or 96h", ttl)
		}
		input.GrantTTLSeconds = int64(ttl / time.Second)
	}
	if msg := input.check(); msg != "" {
		return usageError(out, "%s", msg)
	}
	if delivery <= 0 || input.DeliveryTimeoutSeconds < 0 {
		return usageError(out, "--delivery-timeout must be positive")
	}
	// Bounded on both sides, because what is asked for becomes the answer a
	// human is shown already chosen. Refused here rather than trimmed to fit:
	// an ask silently cut to thirty days is one nobody agreed to.
	if input.GrantTTLSeconds < 0 || input.GrantTTLSeconds > agentcreds.MaxGrantTTLSeconds {
		return usageError(out, "a lifetime to ask for runs from 1 second to %d (thirty days); leave it out to ask for nothing in particular", int64(agentcreds.MaxGrantTTLSeconds))
	}

	body := agentcreds.RequestBody{
		Name:            input.Name,
		SSHIdentity:     input.SSHIdentity,
		EnvVar:          input.EnvVar,
		Add:             input.Add,
		Hosts:           input.Hosts,
		Routes:          input.Routes,
		Justification:   input.Justification,
		GrantTTLSeconds: input.GrantTTLSeconds,
	}
	var err error
	if body.Policies, err = readPolicies(input.Policies); err != nil {
		return usageError(out, "%v", err)
	}
	if input.Delegate != nil {
		body.Delegate = &agentcreds.DelegatePart{Routes: input.Delegate.Routes}
		if body.Delegate.Policies, err = readPolicies(input.Delegate.Policies); err != nil {
			return usageError(out, "%v", err)
		}
	}
	// The documents together may outgrow what the service reads in one
	// body, though each is within MaxPolicyBytes: refuse here, naming the
	// limit, rather than leave the service to refuse a body it cannot read.
	if encoded, err := json.Marshal(body); err != nil {
		return usageError(out, "%v", err)
	} else if len(encoded) > agentcreds.MaxBodyBytes {
		return usageError(out, "the request with its policy documents is %d bytes; a request may be at most %d (MaxBodyBytes): name fewer or smaller policy files", len(encoded), agentcreds.MaxBodyBytes)
	}

	client := newClient()
	status, err := client.Request(ctx, body)
	if err != nil {
		return out.report(err)
	}
	if input.Wait && !status.Settled() {
		waitCtx, cancel := context.WithTimeout(ctx, timeout)
		defer cancel()
		out.pending("request", status.RequestID, true)
		settled, err := client.WaitForRequest(waitCtx, status, 2*time.Second, delivery)
		if err != nil {
			return out.report(err)
		}
		status = settled
	}
	return out.requestWaited(status, input.Wait)
}

// check refuses, before anything is sent, a request that is not one: no
// name, no part, a part with nowhere to send it, a use with no variable or a
// delegation with one, or policies beside inline routes on one part. Each
// refusal names the flag and the JSON key that fixes it.
func (input requestInput) check() string {
	uses := input.SSHIdentity || input.EnvVar != "" || len(input.Hosts) > 0 || len(input.Routes) > 0 || len(input.Policies) > 0
	switch {
	case strings.TrimSpace(input.Name) == "":
		return "name the credential you need with --name (\"name\" in --json), such as github"
	case !uses && input.Delegate == nil:
		return "ask to use it (--env-var with --route, --hosts or --policy) or to delegate it to the discoboxes you create (--delegate-route or --delegate-policy; \"delegate\" in --json), or both"
	case input.SSHIdentity && input.EnvVar != "":
		return "an SSH key is used by the pool, never delivered in a variable; omit --env-var"
	case uses && !input.SSHIdentity && strings.TrimSpace(input.EnvVar) == "":
		return "name the variable to deliver it in with --env-var (\"envVar\" in --json), such as GITHUB_TOKEN; a request only to delegate it names no destination of its own"
	case uses && len(input.Hosts) == 0 && len(input.Routes) == 0 && len(input.Policies) == 0:
		return "name where you will send it with --route (\"routes\" in --json), such as 'GET api.github.com/repos/acme/web/**', --hosts (\"hosts\") or --policy (\"policies\")"
	case input.Add && !uses:
		return "--add (\"add\" in --json) asks for the routes you will use it on in addition to what you hold: name them with --env-var and --route, --hosts or --policy"
	case len(input.Policies) > 0 && (len(input.Hosts) > 0 || len(input.Routes) > 0):
		return "--policy names the routes itself: leave out --route and --hosts (\"routes\" and \"hosts\" in --json) beside it"
	case input.Delegate != nil && len(input.Delegate.Routes) == 0 && len(input.Delegate.Policies) == 0:
		return "name where the discoboxes you create may send it with --delegate-route or --delegate-policy (\"routes\" or \"policies\" in \"delegate\")"
	case input.Delegate != nil && len(input.Delegate.Routes) > 0 && len(input.Delegate.Policies) > 0:
		return "--delegate-policy names the routes itself: leave out --delegate-route beside it (\"routes\" or \"policies\" in \"delegate\", not both)"
	}
	return ""
}

// readPolicies reads each policy's file and carries its document as it was
// read: keys, their order and values untouched, only its whitespace
// compacted on the wire. The client never resolves one: that needs a route parser this
// module does not have (ADR 0031), and the service is the one that decides
// what a document means (ADR 26-11-02-022 §2). What it does check is for the
// agent's sake — the file exists, is one JSON object of at most
// MaxPolicyBytes, and repeats no key, so the service and the agent read the
// same document.
func readPolicies(inputs []policyInput) ([]agentcreds.Policy, error) {
	var out []agentcreds.Policy
	for _, input := range inputs {
		if strings.TrimSpace(input.File) == "" {
			return nil, errors.New(`a policy names its file ("file" in --json)`)
		}
		document, err := readPolicyFile(input.File)
		if err != nil {
			return nil, fmt.Errorf("policy %s: %w", input.File, err)
		}
		out = append(out, agentcreds.Policy{File: input.File, Args: input.Args, Document: document})
	}
	return out, nil
}

func readPolicyFile(path string) (json.RawMessage, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, agentcreds.MaxPolicyBytes+1))
	if err != nil {
		return nil, err
	}
	if len(data) > agentcreds.MaxPolicyBytes {
		return nil, fmt.Errorf("the file is over %d KiB, the most a request carries", agentcreds.MaxPolicyBytes>>10)
	}
	if err := checkObject(data); err != nil {
		return nil, err
	}
	return json.RawMessage(data), nil
}

// checkObject reports whether data is exactly one JSON object that repeats
// no key at any depth. encoding/json alone keeps the last of a repeated key,
// so a duplicated argument or field would otherwise be reduced to its last
// value without a word.
func checkObject(data []byte) error {
	d := json.NewDecoder(bytes.NewReader(data))
	d.UseNumber()
	tok, err := d.Token()
	if err != nil {
		return fmt.Errorf("not JSON: %w", err)
	}
	if tok != json.Delim('{') {
		return errors.New("not a JSON object")
	}
	if err := walkObject(d, "$", 0); err != nil {
		return err
	}
	if _, err := d.Token(); err != io.EOF {
		return errors.New("more than one JSON value")
	}
	return nil
}

func walkObject(d *json.Decoder, path string, depth int) error {
	if depth > 64 {
		return fmt.Errorf("%s: nested more than 64 deep", path)
	}
	seen := map[string]bool{}
	for d.More() {
		tok, err := d.Token()
		if err != nil {
			return fmt.Errorf("%s: %w", path, err)
		}
		key, _ := tok.(string)
		if seen[key] {
			return fmt.Errorf("%s: the key %q is repeated", path, key)
		}
		seen[key] = true
		if err := walkValue(d, fmt.Sprintf("%s.%s", path, key), depth+1); err != nil {
			return err
		}
	}
	_, err := d.Token()
	return err
}

func walkValue(d *json.Decoder, path string, depth int) error {
	tok, err := d.Token()
	if err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}
	switch tok {
	case json.Delim('{'):
		return walkObject(d, path, depth)
	case json.Delim('['):
		if depth > 64 {
			return fmt.Errorf("%s: nested more than 64 deep", path)
		}
		for i := 0; d.More(); i++ {
			if err := walkValue(d, fmt.Sprintf("%s[%d]", path, i), depth+1); err != nil {
				return err
			}
		}
		_, err := d.Token()
		return err
	}
	return nil
}

// policyScopes is the policies the flags name, in order, each part's apart,
// and which one a --policy-arg belongs to: the nearest --policy or
// --delegate-policy before it (the rule `secret bind` keeps, ADR 26-10-30-584
// §4). The flag package calls Set in command-line order, which is what makes
// "the one before it" mean what it says.
type policyScopes struct {
	use, delegate []policyInput
	last          *[]policyInput
}

type policyFlag struct {
	scopes   *policyScopes
	delegate bool
}

func (f policyFlag) String() string { return "" }

func (f policyFlag) Set(value string) error {
	if strings.TrimSpace(value) == "" {
		return errors.New("name the policy file")
	}
	list := &f.scopes.use
	if f.delegate {
		list = &f.scopes.delegate
	}
	*list = append(*list, policyInput{File: value, Args: map[string]string{}})
	f.scopes.last = list
	return nil
}

type policyArgFlag struct{ scopes *policyScopes }

func (f policyArgFlag) String() string { return "" }

func (f policyArgFlag) Set(value string) error {
	if f.scopes.last == nil {
		return fmt.Errorf("%q belongs to a --policy or --delegate-policy, so give it after one", value)
	}
	name, arg, ok := strings.Cut(value, "=")
	if !ok || strings.TrimSpace(name) == "" {
		return fmt.Errorf("%q is not NAME=VALUE", value)
	}
	list := *f.scopes.last
	policy := list[len(list)-1]
	if _, repeated := policy.Args[name]; repeated {
		return fmt.Errorf("%s is given twice for %s", name, policy.File)
	}
	policy.Args[name] = arg
	return nil
}

// routeListFlag is a routeList as a flag of its own, for --delegate-route.
type routeListFlag struct{ list *routeList }

func (f routeListFlag) String() string {
	if f.list == nil {
		return ""
	}
	return f.list.String()
}
func (f routeListFlag) Set(value string) error { return f.list.Set(value) }

// waited is a status's exit code, except that a wait which ended with the
// request still unanswered exits exitPending.
func waited(code int, stillPending bool) int {
	if stillPending && code == exitOK {
		return exitPending
	}
	return code
}

// requestWaited prints a request's status and is its exit code: a wait that
// ended with the request unanswered exits exitPending, and one that ended
// with it granted and still delivering says so and exits exitUndelivered
// (ADR 26-12-04-514 §4). Neither is zero: a shell-driven agent reads zero as
// having what it asked for, here, now.
func (out *emitter) requestWaited(status agentcreds.RequestStatus, waitedFor bool) int {
	code := out.requestStatus(status)
	if !waitedFor || code != exitOK {
		return code
	}
	switch status.Status {
	case agentcreds.StatusPending:
		return exitPending
	case agentcreds.StatusDelivering:
		out.undelivered(status)
		return exitUndelivered
	}
	return code
}

func (out *emitter) requestStatus(status agentcreds.RequestStatus) int {
	out.emit(status, func(w io.Writer) {
		fmt.Fprintf(w, "%s %s\n", status.RequestID, status.Status)
		writeDenialMessage(w, status.Message)
		for _, part := range []struct {
			name   string
			status *agentcreds.PartStatus
		}{{"use", status.Use}, {"delegate", status.Delegate}} {
			if part.status == nil {
				continue
			}
			fmt.Fprintf(w, "  %s: %s\n", part.name, part.status.Status)
			credential := part.status.Credential
			if credential == nil {
				continue
			}
			fmt.Fprint(w, "    ")
			writeCredential(w, *credential, false)
			switch {
			case credential.Purpose == agentcreds.PurposeDelegate:
			case part.status.Status == agentcreds.StatusDelivering:
			case credential.SSHIdentity:
				fmt.Fprintln(w, "    (the pool signs in with it when your SSH reaches its hosts)")
			case credential.Raw == agentcreds.RawFile:
				fmt.Fprintf(w, "    (the value itself was handed over: %[1]s holds the path of a file with it, in a new discobox exec or terminal within seconds; a running harness and the commands it runs take it up with eval \"$(%[2]s env)\". Send it only where it is meant to go)\n", credential.EnvVar, Name)
			case credential.Raw == agentcreds.RawEnv && credential.FileVar != "":
				fmt.Fprintf(w, "    (the value itself was handed over: it is in %[1]s only in a new discobox exec or terminal, never in a running harness or the commands it runs. In this session, eval \"$(%[3]s env)\" sets %[2]s to the path of a file holding it, within seconds; read it from there. Send it only where it is meant to go)\n", credential.EnvVar, credential.FileVar, Name)
			case credential.Raw == agentcreds.RawEnv:
				fmt.Fprintf(w, "    (the value itself was handed over: it is in %[1]s only in a new discobox exec or terminal, never in a running harness or the commands it runs, and env names no file for it here. To use it in this session, have whoever granted it restart the harness, or bind it to you in a file instead: how a value is handed over is theirs to choose, so say so in a new request's justification. Send it only where it is meant to go)\n", credential.EnvVar)
			default:
				fmt.Fprintf(w, "    (in %[1]s in a new discobox exec or terminal; a running harness and the commands it runs take it up with eval \"$(%[2]s env)\")\n", credential.EnvVar, Name)
			}
			if credential.SSHIdentity {
				continue
			}
			switch part.status.GrantedAs {
			case agentcreds.GrantedAsAdd:
				fmt.Fprintf(w, "    (granted as an addition: what you held in %s stays as it was, and only this goes when it lapses)\n", credential.EnvVar)
			case agentcreds.GrantedAsReplace:
				fmt.Fprintf(w, "    (granted as a replacement: this is now your whole use of it in %s; what you held there and did not ask for again is gone)\n", credential.EnvVar)
			}
		}
	})
	if status.Status == agentcreds.StatusPending {
		out.pending("request", status.RequestID, false)
	}
	// A request that settled with any part denied is a completed call, not a
	// failed one, but it exits non-zero: a shell-driven agent reads zero as
	// having what it asked for (ADR 26-11-02-022 §4). Whatever part was
	// granted is delivered all the same, and printed above. Only --wait can
	// observe this, since without it every request is still pending. A
	// request still delivering what it granted is answered all the same: a
	// part denied beside it is denied now, whatever delivery does.
	if status.Settled() && !status.Complete() || status.Status == agentcreds.StatusDelivering && partDenied(status) {
		return exitError
	}
	return exitOK
}

// partDenied reports whether a person denied any part of the request.
func partDenied(status agentcreds.RequestStatus) bool {
	for _, part := range []*agentcreds.PartStatus{status.Use, status.Delegate} {
		if part != nil && part.Status == agentcreds.StatusDenied {
			return true
		}
	}
	return false
}

// readRequestBody decodes the JSON request, rejecting unknown fields so a
// misspelled key fails loudly instead of being silently dropped — a mistake an
// agent would otherwise only discover from a human asking why the request had
// no justification. A field a request no longer carries (uses, a policy, a
// well-known ID) is refused the same way.
func readRequestBody(stdin *os.File) (requestInput, error) {
	if info, err := stdin.Stat(); err == nil && info.Mode()&os.ModeCharDevice != 0 {
		return requestInput{}, errors.New("--json reads the request from stdin, but stdin is a terminal; pipe a JSON body or use flags")
	}
	data, err := io.ReadAll(io.LimitReader(stdin, 1<<20))
	if err != nil {
		return requestInput{}, fmt.Errorf("read request body: %w", err)
	}
	// A repeated key is refused before decoding, which would keep only the
	// last: a duplicated argument must never be reduced to its last value.
	if err := checkObject(data); err != nil {
		return requestInput{}, fmt.Errorf("parse request body: %w", err)
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	var input requestInput
	if err := decoder.Decode(&input); err != nil {
		return requestInput{}, fmt.Errorf("parse request body: %w", err)
	}
	return input, nil
}

// routeList is --route: one route per flag, since a comma belongs to the
// route, between its methods, hosts, paths, fields or tools. A route is sent
// as written and read by the service, which refuses one that does not parse
// as invalid, naming it: this module depends only on agentcreds (ADR 0031),
// so it has no parser of its own to check one with.
type routeList []string

func (r *routeList) String() string { return strings.Join(*r, "; ") }

func (r *routeList) Set(value string) error {
	if value = strings.TrimSpace(value); value != "" {
		*r = append(*r, value)
	}
	return nil
}

// routeSyntax is a route's typed form, a copy of secretroute.Syntax: this
// module cannot import secretroute (ADR 0031), so the CLI's conventions test
// checks that this file holds secretroute.Syntax verbatim.
const routeSyntax = "[METHODS ]HOSTS[PATHS][ graphql=OPS[:FIELDS]][ mcp=TOOLS][ body=PLACES][ ws=PLACES][ ssh=auth[:PORTS]][ git=fetch,push]"

// hostList is --hosts: comma-separated, repeatable, or both, with empties
// dropped, so --hosts a,b and --hosts a --hosts b ask for the same thing.
type hostList []string

func (h *hostList) String() string { return strings.Join(*h, ",") }

func (h *hostList) Set(value string) error {
	for _, host := range strings.Split(value, ",") {
		if host = strings.TrimSpace(host); host != "" {
			*h = append(*h, host)
		}
	}
	return nil
}
