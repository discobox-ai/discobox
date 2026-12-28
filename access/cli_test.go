package access

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http/httptest"
	"os"
	"os/exec"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/discobox-ai/discobox/pkg/agentcreds"
)

// The CLI is driven by an LLM, so what is asserted here is the contract an
// agent depends on: ids it can copy from one call into the next without
// scraping prose, and failures it can branch on without matching wording.

type fakeService struct {
	credentials  []agentcreds.Credential
	gotRequest   agentcreds.RequestBody
	status       agentcreds.RequestStatus
	requestPolls []agentcreds.RequestStatus
	requestIDs   []string
	trustIDs     []string
	statusErr    error
	trusts       []agentcreds.Trust
	gotTrust     agentcreds.TrustRequestBody
	trustStatus  agentcreds.TrustRequestStatus
	trustPolls   []agentcreds.TrustRequestStatus
	gotAudit     agentcreds.AuditQuery
	exchanges    []agentcreds.AuditExchange
	environment  map[string]string
	// requestErr is what Request answers with, as a service refusing the ask.
	requestErr error
	gotList    agentcreds.ListQuery
}

func (f *fakeService) Environment(context.Context) (map[string]string, error) {
	return f.environment, nil
}

func (f *fakeService) List(_ context.Context, query agentcreds.ListQuery) ([]agentcreds.Credential, error) {
	f.gotList = query
	return f.credentials, nil
}

func (f *fakeService) Request(_ context.Context, body agentcreds.RequestBody) (agentcreds.RequestStatus, error) {
	f.gotRequest = body
	if f.requestErr != nil {
		return agentcreds.RequestStatus{}, f.requestErr
	}
	status := agentcreds.RequestStatus{RequestID: "sreq_1", Status: agentcreds.StatusPending}
	if body.Uses() {
		status.Use = &agentcreds.PartStatus{Status: agentcreds.StatusPending}
	}
	if body.Delegate != nil {
		status.Delegate = &agentcreds.PartStatus{Status: agentcreds.StatusPending}
	}
	return status, nil
}

func (f *fakeService) RequestStatus(_ context.Context, id string) (agentcreds.RequestStatus, error) {
	f.requestIDs = append(f.requestIDs, id)
	if f.statusErr != nil {
		return agentcreds.RequestStatus{}, f.statusErr
	}
	if len(f.requestPolls) > 0 {
		next := f.requestPolls[0]
		if len(f.requestPolls) > 1 {
			f.requestPolls = f.requestPolls[1:]
		}
		return next, nil
	}
	return f.status, nil
}

func (f *fakeService) Trusts(context.Context) ([]agentcreds.Trust, error) {
	return f.trusts, nil
}

func (f *fakeService) RequestTrust(_ context.Context, body agentcreds.TrustRequestBody) (agentcreds.TrustRequestStatus, error) {
	f.gotTrust = body
	return f.trustStatus, nil
}

func (f *fakeService) TrustRequestStatus(_ context.Context, id string) (agentcreds.TrustRequestStatus, error) {
	f.trustIDs = append(f.trustIDs, id)
	next := f.trustPolls[0]
	if len(f.trustPolls) > 1 {
		f.trustPolls = f.trustPolls[1:]
	}
	return next, nil
}

func (*fakeService) AuditSOCKS(context.Context, agentcreds.AuditQuery) ([]agentcreds.AuditSOCKSEvent, error) {
	return nil, nil
}

func (f *fakeService) AuditHTTP(_ context.Context, query agentcreds.AuditQuery) ([]agentcreds.AuditExchange, error) {
	f.gotAudit = query
	return f.exchanges, nil
}

// serve points the CLI at a real handler over HTTP, so these exercise the wire
// format rather than an in-process shortcut.
func serve(t *testing.T, svc agentcreds.Service) {
	t.Helper()
	server := httptest.NewServer(agentcreds.NewHandler(svc))
	t.Cleanup(server.Close)
	t.Setenv(agentcreds.URLEnv, server.URL)
}

// capture redirects the process streams for one command, which is what lets a
// test read exactly what an agent would.
func capture(t *testing.T, stdin string, run func() int) (stdout, stderr string, code int) {
	t.Helper()
	outR, outW, _ := os.Pipe()
	errR, errW, _ := os.Pipe()
	inR, inW, _ := os.Pipe()
	realOut, realErr, realIn := os.Stdout, os.Stderr, os.Stdin
	os.Stdout, os.Stderr, os.Stdin = outW, errW, inR
	go func() {
		_, _ = inW.WriteString(stdin)
		inW.Close()
	}()
	// Both streams drain while the command runs: a pipe buffer is small (4KiB
	// on Windows), and a command that writes past it would block forever.
	outC, errC := make(chan []byte, 1), make(chan []byte, 1)
	go func() { b, _ := io.ReadAll(outR); outC <- b }()
	go func() { b, _ := io.ReadAll(errR); errC <- b }()

	code = run()

	os.Stdout, os.Stderr, os.Stdin = realOut, realErr, realIn
	outW.Close()
	errW.Close()
	return string(<-outC), string(<-errC), code
}

// askFlags is a request as the flags spell it, with everything a request
// must name.
var askFlags = []string{"request", "--name", "github", "--env-var", "GITHUB_TOKEN", "--hosts", "api.github.com"}

func TestListJSONIsTheProtocolList(t *testing.T) {
	expires := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	credentials := []agentcreds.Credential{
		{Name: "github", EnvVar: "GITHUB_TOKEN", Hosts: []string{"api.github.com"}, Purpose: agentcreds.PurposeUse, ExpiresAt: &expires},
		{Name: "github", Hosts: []string{"github.com"}, Purpose: agentcreds.PurposeDelegate},
	}
	serve(t, &fakeService{credentials: credentials})

	stdout, _, code := capture(t, "", func() int { return Run([]string{"list", "--json"}) })
	if code != exitOK {
		t.Fatalf("exit = %d, want 0", code)
	}
	var got agentcreds.ListResponse
	if err := json.Unmarshal([]byte(stdout), &got); err != nil {
		t.Fatalf("stdout is not JSON (%v): %s", err, stdout)
	}
	if len(got.Credentials) != 2 || got.Credentials[0].EnvVar != "GITHUB_TOKEN" || got.Credentials[1].Purpose != agentcreds.PurposeDelegate {
		t.Fatalf("list = %#v, want the service's credentials", got)
	}
}

// The text list says where each credential is and how long it lasts, and a
// delegation says it is delivered nowhere.
func TestListSaysWhereEachCredentialIs(t *testing.T) {
	expires := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	serve(t, &fakeService{credentials: []agentcreds.Credential{
		{Name: "github", EnvVar: "GITHUB_TOKEN", Hosts: []string{"api.github.com", "github.com"}, ExpiresAt: &expires},
		{Name: "npm", Hosts: []string{"registry.npmjs.org"}, Purpose: agentcreds.PurposeDelegate},
	}})
	stdout, _, code := capture(t, "", func() int { return Run([]string{"list"}) })
	if code != exitOK {
		t.Fatalf("exit = %d", code)
	}
	for _, want := range []string{
		"github (GITHUB_TOKEN → api.github.com, github.com) [expires 2026-11-01T00:00:00Z]",
		"npm (delegate: give it to the discoboxes you create → registry.npmjs.org) [never expires]",
	} {
		if !strings.Contains(stdout, want) {
			t.Fatalf("stdout lacks %q:\n%s", want, stdout)
		}
	}
}

// A value handed over in its variable is listed with the variable env names
// its file in, as the service says (FileVar); with none, env names no file
// for it, and the list must not send the agent to another credential's
// variable (ADR 26-12-01-794).
func TestListNamesARawValuesFileVariableAsTheServiceSays(t *testing.T) {
	serve(t, &fakeService{credentials: []agentcreds.Credential{
		{Name: "archil", EnvVar: "ARCHIL_API_KEY", Hosts: []string{"api.archil.com"}, Raw: agentcreds.RawEnv, FileVar: "ARCHIL_API_KEY_FILE"},
		{Name: "pg", EnvVar: "PG", Hosts: []string{"db.example.com"}, Raw: agentcreds.RawEnv},
		{Name: "pg-file", EnvVar: "PG_FILE", Hosts: []string{"db.example.com"}},
	}})
	stdout, _, code := capture(t, "", func() int { return Run([]string{"list"}) })
	if code != exitOK {
		t.Fatalf("exit = %d", code)
	}
	for _, want := range []string{
		"archil (ARCHIL_API_KEY, the value itself, its file in ARCHIL_API_KEY_FILE → api.archil.com)",
		"pg (PG, the value itself → db.example.com)",
	} {
		if !strings.Contains(stdout, want) {
			t.Fatalf("stdout lacks %q:\n%s", want, stdout)
		}
	}
}

// A credential an upstream refuses says so in the list, with when it was last
// refused (#1745), in the text and in the JSON.
func TestListSaysWhichCredentialsAreRefused(t *testing.T) {
	first := time.Date(2026, 11, 24, 10, 0, 0, 0, time.UTC)
	last := time.Date(2026, 11, 24, 11, 30, 0, 0, time.UTC)
	serve(t, &fakeService{credentials: []agentcreds.Credential{
		{Name: "github", EnvVar: "GITHUB_TOKEN", Hosts: []string{"api.github.com"}, Rejections: []agentcreds.CredentialRejection{
			{Host: "api.github.com", Reason: agentcreds.RejectionUnrefreshable, FirstRejectedAt: first, LastRejectedAt: last},
		}},
		{Name: "npm", EnvVar: "NPM_TOKEN", Hosts: []string{"registry.npmjs.org"}},
	}})
	stdout, _, code := capture(t, "", func() int { return Run([]string{"list"}) })
	if code != exitOK {
		t.Fatalf("exit = %d", code)
	}
	want := "github (GITHUB_TOKEN → api.github.com) [never expires]\n" +
		"  REFUSED by api.github.com (seen in this project, last 2026-11-24T11:30:00Z, since 2026-11-24T10:00:00Z): nothing to renew it by; if your requests there get 401 too, retrying will not help: a person has to replace it\n" +
		"npm (NPM_TOKEN → registry.npmjs.org) [never expires]\n"
	if stdout != want {
		t.Fatalf("stdout:\n%s\nwant:\n%s", stdout, want)
	}

	stdout, _, code = capture(t, "", func() int { return Run([]string{"list", "--json"}) })
	var got agentcreds.ListResponse
	if code != exitOK || json.Unmarshal([]byte(stdout), &got) != nil {
		t.Fatalf("exit = %d, stdout %s", code, stdout)
	}
	if r := got.Credentials[0].Rejections; len(r) != 1 || r[0].Host != "api.github.com" || !r[0].LastRejectedAt.Equal(last) || got.Credentials[1].Rejections != nil {
		t.Fatalf("list = %+v, want github refused at api.github.com last at %s and npm not", got, last)
	}
	if !strings.Contains(stdout, `"lastRejectedAt":"2026-11-24T11:30:00Z"`) {
		t.Fatalf("JSON lacks lastRejectedAt: %s", stdout)
	}
}

func TestListWithNothingSaysHowToAsk(t *testing.T) {
	serve(t, &fakeService{})
	stdout, _, code := capture(t, "", func() int { return Run([]string{"list"}) })
	if code != exitOK || !strings.Contains(stdout, "No credentials are granted") || !strings.Contains(stdout, "request --name NAME --env-var VAR --route") {
		t.Fatalf("exit = %d, stdout %q", code, stdout)
	}
}

func TestRequestJSONPreservesShellHostileText(t *testing.T) {
	svc := &fakeService{}
	serve(t, svc)

	justification := `the user's task says "open a PR" & $(do not expand) 'this'`
	body, err := json.Marshal(requestInput{
		Name:          "github",
		EnvVar:        "GITHUB_TOKEN",
		Hosts:         []string{"api.github.com"},
		Justification: justification,
	})
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}

	stdout, _, code := capture(t, string(body), func() int { return Run([]string{"request", "--json"}) })
	if code != exitOK {
		t.Fatalf("exit = %d, want 0: %s", code, stdout)
	}
	if svc.gotRequest.Justification != justification {
		t.Fatalf("justification = %q, want it unchanged", svc.gotRequest.Justification)
	}
}

// The flags carry the same ask the JSON body does.
func TestRequestFlagsCarryTheAsk(t *testing.T) {
	svc := &fakeService{}
	serve(t, svc)
	stdout, stderr, code := capture(t, "", func() int {
		return Run(append(askFlags, "--justification", "open a PR into main of acme/web", "--ttl", "4h"))
	})
	if code != exitOK || !strings.HasPrefix(stdout, "sreq_1 pending") {
		t.Fatalf("exit = %d, stdout %q, stderr %s", code, stdout, stderr)
	}
	want := agentcreds.RequestBody{Name: "github", EnvVar: "GITHUB_TOKEN", Hosts: []string{"api.github.com"},
		Justification: "open a PR into main of acme/web", GrantTTLSeconds: 4 * 3600}
	if fmt.Sprint(svc.gotRequest) != fmt.Sprint(want) {
		t.Fatalf("request = %#v, want %#v", svc.gotRequest, want)
	}
}

// A request names what it needs, where it goes, and the variable to put it
// in; one missing any is refused before anything is sent.
func TestRequestRefusesAnIncompleteAsk(t *testing.T) {
	svc := &fakeService{}
	serve(t, svc)
	for _, args := range [][]string{
		{"request", "--env-var", "GITHUB_TOKEN", "--hosts", "api.github.com"},
		{"request", "--name", "github", "--hosts", "api.github.com"},
		{"request", "--name", "github", "--env-var", "GITHUB_TOKEN"},
		// A positional is what a well-known ID used to be.
		{"request", "com.github.api", "--name", "github", "--env-var", "GITHUB_TOKEN", "--hosts", "api.github.com"},
	} {
		if _, _, code := capture(t, "", func() int { return Run(args) }); code != exitUsage {
			t.Fatalf("%q: exit = %d, want a usage error", args, code)
		}
	}
	if svc.gotRequest.Name != "" {
		t.Fatalf("request = %#v, want nothing sent", svc.gotRequest)
	}
}

// The lifetime an agent asks for reaches the service from either form of the
// command. One the flag cannot say in whole seconds is refused rather than
// truncated, since zero seconds would go out as no ask at all.
func TestRequestCarriesTheLifetimeAskedFor(t *testing.T) {
	svc := &fakeService{}
	serve(t, svc)

	body := `{"name":"github","envVar":"GITHUB_TOKEN","hosts":["api.github.com"],"grantTTLSeconds":14400}`
	if _, stderr, code := capture(t, body, func() int { return Run([]string{"request", "--json"}) }); code != exitOK {
		t.Fatalf("exit = %d, want 0: %s", code, stderr)
	}
	if svc.gotRequest.GrantTTLSeconds != 14400 {
		t.Fatalf("grantTTLSeconds = %d, want the 14400 the JSON asked for", svc.gotRequest.GrantTTLSeconds)
	}

	svc.gotRequest = agentcreds.RequestBody{}
	if _, stderr, code := capture(t, "", func() int { return Run(append(askFlags, "--ttl", "30m")) }); code != exitOK {
		t.Fatalf("exit = %d, want 0: %s", code, stderr)
	}
	if svc.gotRequest.GrantTTLSeconds != 1800 {
		t.Fatalf("grantTTLSeconds = %d, want the 30m --ttl asked for", svc.gotRequest.GrantTTLSeconds)
	}

	svc.gotRequest = agentcreds.RequestBody{}
	if _, _, code := capture(t, "", func() int { return Run(append(askFlags, "--ttl", "1500ms")) }); code != exitUsage {
		t.Fatalf("exit = %d, want a usage error for a lifetime in fractions of a second", code)
	}
	negative := `{"name":"github","envVar":"GITHUB_TOKEN","hosts":["api.github.com"],"grantTTLSeconds":-1}`
	if _, _, code := capture(t, negative, func() int { return Run([]string{"request", "--json"}) }); code != exitUsage {
		t.Fatalf("exit = %d, want a usage error for a negative lifetime", code)
	}
	// The ceiling matters more than the floor: an ask nobody bounded is how a
	// human ends up one keystroke from a credential that outlives the work, and
	// one big enough to overflow a duration reads as forever.
	tooLong := fmt.Sprintf(`{"name":"github","envVar":"GITHUB_TOKEN","hosts":["api.github.com"],"grantTTLSeconds":%d}`, int64(agentcreds.MaxGrantTTLSeconds)+1)
	if _, stderr, code := capture(t, tooLong, func() int { return Run([]string{"request", "--json"}) }); code != exitUsage {
		t.Fatalf("exit = %d, want a usage error for an ask over the ceiling: %s", code, stderr)
	}
	if _, _, code := capture(t, "", func() int { return Run(append(askFlags, "--ttl", "720h1s")) }); code != exitUsage {
		t.Fatalf("exit = %d, want --ttl over thirty days refused", code)
	}
	if svc.gotRequest.Name != "" {
		t.Fatalf("request = %#v, want nothing sent for a lifetime that was refused", svc.gotRequest)
	}
}

// An ask to delegate a credential reaches the service as the delegate part,
// from either form of the command, and needs no variable (ADR 26-11-02-022
// §1).
func TestRequestCarriesAnAskToDelegate(t *testing.T) {
	svc := &fakeService{}
	serve(t, svc)

	body := `{"name":"github","delegate":{"routes":["GET api.github.com/repos/acme/web/**"]}}`
	if _, stderr, code := capture(t, body, func() int { return Run([]string{"request", "--json"}) }); code != exitOK {
		t.Fatalf("exit = %d, want 0: %s", code, stderr)
	}
	if svc.gotRequest.Uses() || svc.gotRequest.Delegate == nil || !slices.Equal(svc.gotRequest.Delegate.Routes, []string{"GET api.github.com/repos/acme/web/**"}) {
		t.Fatalf("request = %#v, want only a delegate part", svc.gotRequest)
	}

	svc.gotRequest = agentcreds.RequestBody{}
	delegateFlags := []string{"request", "--name", "github", "--delegate-route", "GET api.github.com/repos/acme/web/**"}
	if _, stderr, code := capture(t, "", func() int { return Run(delegateFlags) }); code != exitOK {
		t.Fatalf("exit = %d, want 0: %s", code, stderr)
	}
	if svc.gotRequest.Uses() || svc.gotRequest.Delegate == nil || len(svc.gotRequest.Delegate.Routes) != 1 {
		t.Fatalf("request = %#v, want --delegate-route to ask to delegate", svc.gotRequest)
	}
}

// One request asks to use a credential and to delegate it, each part with
// its own routes, so a person answers both on one screen.
func TestRequestAsksToUseAndDelegateAtOnce(t *testing.T) {
	svc := &fakeService{}
	serve(t, svc)
	args := append(slices.Clone(askFlags), "--delegate-route", "POST api.github.com/repos/acme/web/pulls")
	if _, stderr, code := capture(t, "", func() int { return Run(args) }); code != exitOK {
		t.Fatalf("exit = %d: %s", code, stderr)
	}
	got := svc.gotRequest
	if got.EnvVar != "GITHUB_TOKEN" || !slices.Equal(got.Hosts, []string{"api.github.com"}) || got.Delegate == nil || !slices.Equal(got.Delegate.Routes, []string{"POST api.github.com/repos/acme/web/pulls"}) {
		t.Fatalf("request = %#v, want both parts with their own routes", got)
	}
}

// --delegate and a purpose are gone: one is refused as an unknown flag, the
// other as an unknown field, so an agent following an old example learns at
// once rather than asking for the wrong thing.
func TestTheOldAskToDelegateIsRefused(t *testing.T) {
	svc := &fakeService{}
	serve(t, svc)
	if _, _, code := capture(t, "", func() int { return Run(append(slices.Clone(askFlags), "--delegate")) }); code != exitUsage {
		t.Fatalf("--delegate: exit = %d, want a usage error", code)
	}
	body := `{"name":"github","hosts":["github.com"],"purpose":"delegate"}`
	_, stderr, code := capture(t, body, func() int { return Run([]string{"request", "--json"}) })
	if code != exitUsage || !strings.Contains(stderr, "purpose") {
		t.Fatalf("purpose: exit = %d, stderr %s", code, stderr)
	}
	if svc.gotRequest.Name != "" {
		t.Fatalf("request = %#v, want nothing sent", svc.gotRequest)
	}
}

func compact(t *testing.T, document string) string {
	t.Helper()
	var b bytes.Buffer
	if err := json.Compact(&b, []byte(document)); err != nil {
		t.Fatal(err)
	}
	return b.String()
}

func writePolicy(t *testing.T, dir, name, body string) string {
	t.Helper()
	path := dir + "/" + name
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

const issuesPolicy = `{
  "version": 1,
  "description": "Open issues in one repository",
  "parameters": {"owner": {"type": "pathSegment"}, "repo": {"type": "pathSegment"}},
  "routes": [{"hosts": ["api.github.com"], "methods": ["POST"], "paths": ["/repos/${owner}/${repo}/issues"]}]
}
`

// A policy file is sent as it was read, beside the arguments that follow its
// flag: each --policy-arg belongs to the --policy or --delegate-policy before
// it (ADR 26-11-02-022 §2). The client resolves nothing.
func TestRequestCarriesPolicyFilesWithTheirOwnArguments(t *testing.T) {
	svc := &fakeService{}
	serve(t, svc)
	dir := t.TempDir()
	issues := writePolicy(t, dir, "issues.json", issuesPolicy)
	args := []string{"request", "--name", "github", "--env-var", "GH_TOKEN",
		"--policy", issues, "--policy-arg", "owner=acme", "--policy-arg", "repo=web",
		"--delegate-policy", issues, "--policy-arg", "owner=acme", "--policy-arg", "repo=vm",
		"--policy", issues, "--policy-arg", "owner=acme", "--policy-arg", "repo=docs"}
	if _, stderr, code := capture(t, "", func() int { return Run(args) }); code != exitOK {
		t.Fatalf("exit = %d: %s", code, stderr)
	}
	got := svc.gotRequest
	if len(got.Policies) != 2 || got.Delegate == nil || len(got.Delegate.Policies) != 1 {
		t.Fatalf("request = %#v, want two use policies and one delegate policy", got)
	}
	for i, want := range []string{"web", "docs"} {
		if p := got.Policies[i]; p.File != issues || p.Args["repo"] != want || p.Args["owner"] != "acme" {
			t.Fatalf("use policy %d = %#v, want repo %s", i, p, want)
		}
	}
	if p := got.Delegate.Policies[0]; p.Args["repo"] != "vm" || len(p.Args) != 2 {
		t.Fatalf("delegate policy = %#v, want only its own arguments", p)
	}
	// The wire carries the document as JSON, which encoding/json compacts;
	// keys, their order and any repeated one are kept as they were read.
	if string(got.Policies[0].Document) != compact(t, issuesPolicy) {
		t.Fatalf("document = %q, want the file's document unchanged", got.Policies[0].Document)
	}
}

// The JSON form names policies by file too, and the CLI reads them.
func TestRequestJSONReadsItsPolicyFiles(t *testing.T) {
	svc := &fakeService{}
	serve(t, svc)
	dir := t.TempDir()
	issues := writePolicy(t, dir, "issues.json", issuesPolicy)
	body := fmt.Sprintf(`{"name":"github","delegate":{"policies":[{"file":%q,"args":{"owner":"acme","repo":"web"}}]}}`, issues)
	if _, stderr, code := capture(t, body, func() int { return Run([]string{"request", "--json"}) }); code != exitOK {
		t.Fatalf("exit = %d: %s", code, stderr)
	}
	if got := svc.gotRequest.Delegate; got == nil || len(got.Policies) != 1 || string(got.Policies[0].Document) != compact(t, issuesPolicy) || got.Policies[0].Args["repo"] != "web" {
		t.Fatalf("request = %#v", svc.gotRequest)
	}
}

// What the CLI can see wrong with a policy is refused before anything is
// sent, naming the file or the flag that fixes it.
func TestRequestRefusesABadPolicy(t *testing.T) {
	svc := &fakeService{}
	serve(t, svc)
	dir := t.TempDir()
	issues := writePolicy(t, dir, "issues.json", issuesPolicy)
	big := writePolicy(t, dir, "big.json", `{"version":1,"description":"`+strings.Repeat("x", agentcreds.MaxPolicyBytes)+`"}`)
	twice := writePolicy(t, dir, "twice.json", `{"version":1,"routes":[{"hosts":["a.example"],"hosts":["b.example"]}]}`)
	list := writePolicy(t, dir, "list.json", `[{"version":1}]`)
	two := writePolicy(t, dir, "two.json", `{"version":1} {"version":1}`)
	base := []string{"request", "--name", "github", "--env-var", "GH_TOKEN"}
	for name, tc := range map[string]struct {
		args []string
		want string
	}{
		"too large":         {[]string{"--policy", big}, "big.json"},
		"repeated key":      {[]string{"--policy", twice}, `"hosts" is repeated`},
		"not an object":     {[]string{"--policy", list}, "not a JSON object"},
		"two values":        {[]string{"--policy", two}, "more than one JSON value"},
		"missing":           {[]string{"--policy", dir + "/missing.json"}, "missing.json"},
		"arg before policy": {[]string{"--policy-arg", "owner=acme", "--policy", issues}, "give it after one"},
		"repeated arg":      {[]string{"--policy", issues, "--policy-arg", "repo=a", "--policy-arg", "repo=b"}, "given twice"},
		"beside routes":     {[]string{"--policy", issues, "--route", "api.github.com"}, "leave out --route"},
		"delegate beside":   {[]string{"--hosts", "h", "--delegate-policy", issues, "--delegate-route", "api.github.com"}, "leave out --delegate-route"},
	} {
		svc.gotRequest = agentcreds.RequestBody{}
		_, stderr, code := capture(t, "", func() int { return Run(append(slices.Clone(base), tc.args...)) })
		if code != exitUsage || !strings.Contains(stderr, tc.want) {
			t.Errorf("%s: exit = %d, stderr %q, want a usage error naming %q", name, code, stderr, tc.want)
		}
		if svc.gotRequest.Name != "" {
			t.Errorf("%s: request sent, want nothing", name)
		}
	}
}

func TestRequestSendsMoreThan32Policies(t *testing.T) {
	svc := &fakeService{}
	serve(t, svc)
	file := writePolicy(t, t.TempDir(), "issues.json", issuesPolicy)
	args := []string{"request", "--name", "github", "--env-var", "GH_TOKEN"}
	for range 20 {
		args = append(args, "--policy", file, "--delegate-policy", file)
	}
	if _, stderr, code := capture(t, "", func() int { return Run(args) }); code != 0 {
		t.Fatalf("request: exit = %d, stderr %q", code, stderr)
	}
	if len(svc.gotRequest.Policies) != 20 || svc.gotRequest.Delegate == nil || len(svc.gotRequest.Delegate.Policies) != 20 {
		t.Fatalf("request = %+v, want 20 policies per part", svc.gotRequest)
	}
}

// A JSON body that repeats a key is refused rather than read as its last
// value, at any depth: a duplicated argument must never be reduced silently.
func TestRequestJSONRefusesARepeatedKey(t *testing.T) {
	svc := &fakeService{}
	serve(t, svc)
	for name, body := range map[string]string{
		"top level": `{"name":"github","name":"other","envVar":"T","hosts":["h"]}`,
		"argument":  `{"name":"github","delegate":{"policies":[{"file":"p.json","args":{"repo":"a","repo":"b"}}]}}`,
	} {
		_, stderr, code := capture(t, body, func() int { return Run([]string{"request", "--json"}) })
		if code != exitUsage || !strings.Contains(stderr, "repeated") {
			t.Errorf("%s: exit = %d, stderr %s", name, code, stderr)
		}
	}
	if svc.gotRequest.Name != "" {
		t.Fatalf("request = %#v, want nothing sent", svc.gotRequest)
	}
}

// What a request no longer carries — uses, a policy, a well-known ID — is
// refused as any unknown field is, so an agent working from an old example
// learns at once rather than from a person asking what it wanted.
func TestRequestJSONRejectsUnknownFields(t *testing.T) {
	serve(t, &fakeService{})

	for field, body := range map[string]string{
		"reason":     `{"name":"github","envVar":"T","hosts":["h"],"reason":"oops"}`,
		"uses":       `{"name":"github","envVar":"T","hosts":["h"],"uses":[{"description":"Open a PR"}]}`,
		"statements": `{"name":"github","envVar":"T","hosts":["h"],"statements":["allow read on anything in anywhere"]}`,
		"id":         `{"id":"com.github.api"}`,
	} {
		_, stderr, code := capture(t, body, func() int { return Run([]string{"request", "--json"}) })
		if code != exitUsage {
			t.Fatalf("%s: exit = %d, want a usage failure", field, code)
		}
		var envelope errorEnvelope
		if err := json.Unmarshal([]byte(stderr), &envelope); err != nil {
			t.Fatalf("%s: stderr is not a JSON envelope (%v): %s", field, err, stderr)
		}
		if envelope.Error.Code != agentcreds.CodeInvalid || !strings.Contains(envelope.Error.Message, field) {
			t.Fatalf("%s: error = %#v, want invalid naming the field", field, envelope.Error)
		}
	}
}

// A refusal from the service surfaces with the protocol's stable code, and
// its message without the code repeated as a prefix.
func TestDenialFromTheServiceIsReportedAsAStableCode(t *testing.T) {
	serve(t, &fakeService{statusErr: fmt.Errorf("%w: not this sandbox's request", agentcreds.ErrDenied)})

	_, stderr, code := capture(t, "", func() int {
		return Run([]string{"wait", "--json", "--timeout", "5s", "request", "sreq_9"})
	})
	if code != exitError {
		t.Fatalf("exit = %d, want 1", code)
	}
	var envelope errorEnvelope
	if err := json.Unmarshal([]byte(lastLine(stderr)), &envelope); err != nil {
		t.Fatalf("stderr does not end in a JSON envelope (%v): %s", err, stderr)
	}
	if envelope.Error.Code != agentcreds.CodeDenied {
		t.Fatalf("code = %q, want %q", envelope.Error.Code, agentcreds.CodeDenied)
	}
	if strings.HasPrefix(envelope.Error.Message, "denied: ") {
		t.Fatalf("message = %q, want the detail without the sentinel prefix", envelope.Error.Message)
	}
}

func lastLine(s string) string {
	lines := strings.Split(strings.TrimSpace(s), "\n")
	return lines[len(lines)-1]
}

// A granted request says what the agent now holds, as the approver chose it,
// and where it is in its variable: a new exec or terminal, and a running
// harness only through env.
func TestWaitReportsWhatWasGranted(t *testing.T) {
	expires := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	granted := &agentcreds.Credential{Name: "github", EnvVar: "GITHUB_TOKEN", Hosts: []string{"api.github.com"}, ExpiresAt: &expires}
	serve(t, &fakeService{requestPolls: []agentcreds.RequestStatus{
		{RequestID: "sreq_1", Status: agentcreds.StatusPending},
		{RequestID: "sreq_1", Status: agentcreds.StatusGranted, Use: &agentcreds.PartStatus{Status: agentcreds.StatusGranted, Credential: granted}},
	}})
	stdout, stderr, code := capture(t, "", func() int { return Run(append(askFlags, "--wait", "--timeout", "10s")) })
	if code != exitOK {
		t.Fatalf("exit = %d, stderr %s", code, stderr)
	}
	for _, want := range []string{
		"sreq_1 granted",
		"use: granted",
		"github (GITHUB_TOKEN → api.github.com) [expires 2026-11-01T00:00:00Z]",
		`in GITHUB_TOKEN in a new discobox exec or terminal; a running harness and the commands it runs take it up with eval "$(discobox-access env)"`,
	} {
		if !strings.Contains(stdout, want) {
			t.Fatalf("stdout lacks %q:\n%s", want, stdout)
		}
	}
}

// A request a person granted the value itself says so, and where the value
// is, rather than promising a placeholder (ADR 26-10-27-840 §2).
func TestWaitSaysAGrantIsTheValueItself(t *testing.T) {
	granted := &agentcreds.Credential{Name: "aws", EnvVar: "AWS_KEY_FILE", Hosts: []string{"amazonaws.com"}, Raw: agentcreds.RawFile}
	serve(t, &fakeService{requestPolls: []agentcreds.RequestStatus{
		{RequestID: "sreq_1", Status: agentcreds.StatusGranted, Use: &agentcreds.PartStatus{Status: agentcreds.StatusGranted, Credential: granted}},
	}})
	stdout, stderr, code := capture(t, "", func() int { return Run(append(askFlags, "--wait", "--timeout", "10s")) })
	if code != exitOK {
		t.Fatalf("exit = %d, stderr %s", code, stderr)
	}
	for _, want := range []string{"AWS_KEY_FILE, the path of a file holding the value", "the value itself was handed over: AWS_KEY_FILE holds the path of a file with it"} {
		if !strings.Contains(stdout, want) {
			t.Fatalf("stdout lacks %q:\n%s", want, stdout)
		}
	}
}

// A value a person handed over in its variable is set only when the sandbox
// agent starts an exec or terminal; a running harness's tool calls inherit the
// harness's own environment and never see it. The grant message must not
// promise it reaches "every command you start", and must say what to do
// instead in the current session: read its file, named in VAR_FILE by env
// (ADR 26-12-01-794).
func TestAGrantOfTheValueInItsVariableSaysARunningHarnessDoesNotGetIt(t *testing.T) {
	granted := &agentcreds.Credential{Name: "archil", EnvVar: "ARCHIL_API_KEY", Hosts: []string{"api.archil.com"}, Raw: agentcreds.RawEnv, FileVar: "ARCHIL_API_KEY_FILE"}
	serve(t, &fakeService{requestPolls: []agentcreds.RequestStatus{
		{RequestID: "sreq_1", Status: agentcreds.StatusGranted, Use: &agentcreds.PartStatus{Status: agentcreds.StatusGranted, Credential: granted}},
	}})
	stdout, stderr, code := capture(t, "", func() int { return Run(append(askFlags, "--wait", "--timeout", "10s")) })
	if code != exitOK {
		t.Fatalf("exit = %d, stderr %s", code, stderr)
	}
	if strings.Contains(stdout, "for every command you start") {
		t.Fatalf("a raw env grant promises it reaches every command the agent starts, which a running harness's commands never do:\n%s", stdout)
	}
	for _, want := range []string{
		"archil (ARCHIL_API_KEY, the value itself, its file in ARCHIL_API_KEY_FILE → api.archil.com)",
		"never in a running harness",
		`eval "$(discobox-access env)" sets ARCHIL_API_KEY_FILE to the path of a file holding it`,
	} {
		if !strings.Contains(stdout, want) {
			t.Fatalf("stdout lacks %q:\n%s", want, stdout)
		}
	}
}

// A value handed over in its variable whose file env names nowhere — another
// credential holds VAR_FILE, or the service predates it — says what to do
// instead, and does not name a variable env will not set.
func TestAGrantOfTheValueWithNoFileVariableSaysWhatToDoInstead(t *testing.T) {
	granted := &agentcreds.Credential{Name: "pg", EnvVar: "PG", Hosts: []string{"db.example.com"}, Raw: agentcreds.RawEnv}
	serve(t, &fakeService{requestPolls: []agentcreds.RequestStatus{
		{RequestID: "sreq_1", Status: agentcreds.StatusGranted, Use: &agentcreds.PartStatus{Status: agentcreds.StatusGranted, Credential: granted}},
	}})
	stdout, stderr, code := capture(t, "", func() int { return Run(append(askFlags, "--wait", "--timeout", "10s")) })
	if code != exitOK {
		t.Fatalf("exit = %d, stderr %s", code, stderr)
	}
	if strings.Contains(stdout, "PG_FILE") {
		t.Fatalf("a grant names PG_FILE, which env does not set for it:\n%s", stdout)
	}
	if !strings.Contains(stdout, "have whoever granted it restart the harness, or bind it to you in a file instead") {
		t.Fatalf("a grant with no file variable does not say what to do instead:\n%s", stdout)
	}
}

func TestWaitOnADeniedRequestExitsNonZero(t *testing.T) {
	serve(t, &fakeService{status: agentcreds.RequestStatus{RequestID: "sreq_1", Status: agentcreds.StatusDenied}})

	body := `{"name":"github","envVar":"GITHUB_TOKEN","hosts":["api.github.com"],"wait":true,"timeoutSeconds":5}`
	_, _, code := capture(t, body, func() int { return Run([]string{"request", "--json"}) })
	if code == exitOK {
		t.Fatal("a denied request exited 0")
	}
}

// A request with one part granted and the other denied delivers the granted
// one, says so, and still exits non-zero: zero means every part asked for
// was granted (ADR 26-11-02-022 §4).
func TestAPartlyDeniedRequestExitsNonZero(t *testing.T) {
	granted := &agentcreds.Credential{Name: "github", EnvVar: "GH_TOKEN", Hosts: []string{"api.github.com"}}
	serve(t, &fakeService{status: agentcreds.RequestStatus{
		RequestID: "sreq_1", Status: agentcreds.StatusGranted,
		Use:      &agentcreds.PartStatus{Status: agentcreds.StatusGranted, Credential: granted},
		Delegate: &agentcreds.PartStatus{Status: agentcreds.StatusDenied},
	}})
	args := append(slices.Clone(askFlags), "--delegate-route", "api.github.com", "--wait", "--timeout", "5s")
	stdout, stderr, code := capture(t, "", func() int { return Run(args) })
	if code != exitError {
		t.Fatalf("exit = %d, want 1: %s", code, stderr)
	}
	for _, want := range []string{"use: granted", "delegate: denied", "in GH_TOKEN in a new discobox exec or terminal"} {
		if !strings.Contains(stdout, want) {
			t.Fatalf("stdout lacks %q:\n%s", want, stdout)
		}
	}
}

// run and facts are gone with the judge (ADR 26-10-27-880): a granted
// credential is already in its variable, so there is nothing to wrap.
func TestUnknownCommandIsAUsageError(t *testing.T) {
	for _, command := range []string{"summon", "run", "facts"} {
		if _, _, code := capture(t, "", func() int { return Run([]string{command}) }); code != exitUsage {
			t.Fatalf("%s: exit = %d, want %d", command, code, exitUsage)
		}
	}
}

// A credential sent to several sites is one request: --hosts takes them
// comma-separated, repeated, or both, and --json takes them as a list
// (ADR 26-10-02-393).
func TestRequestNamesSeveralHosts(t *testing.T) {
	svc := &fakeService{}
	serve(t, svc)

	for _, args := range [][]string{
		{"--hosts", "api.github.com,githubcopilot.com"},
		{"--hosts", "api.github.com", "--hosts", "githubcopilot.com"},
		{"--hosts", " api.github.com, ", "--hosts", "githubcopilot.com"},
	} {
		svc.gotRequest = agentcreds.RequestBody{}
		full := append([]string{"request", "--name", "github", "--env-var", "GH_TOKEN"}, args...)
		if _, stderr, code := capture(t, "", func() int { return Run(full) }); code != exitOK {
			t.Fatalf("%q: exit = %d, want 0: %s", args, code, stderr)
		}
		if got := strings.Join(svc.gotRequest.Hosts, ","); got != "api.github.com,githubcopilot.com" {
			t.Fatalf("%q: hosts = %q, want both, in order", args, got)
		}
	}

	svc.gotRequest = agentcreds.RequestBody{}
	body := `{"name":"github","envVar":"GH_TOKEN","hosts":["api.github.com","githubcopilot.com"]}`
	if _, stderr, code := capture(t, body, func() int { return Run([]string{"request", "--json"}) }); code != exitOK {
		t.Fatalf("exit = %d, want 0: %s", code, stderr)
	}
	if got := strings.Join(svc.gotRequest.Hosts, ","); got != "api.github.com,githubcopilot.com" {
		t.Fatalf("hosts = %q, want both as written", got)
	}
}

// A request asks for routes: --route takes one each, a comma being the
// route's own, and --json takes them as a list, each sent as written.
func TestRequestAsksForRoutes(t *testing.T) {
	svc := &fakeService{}
	serve(t, svc)

	routes := []string{"GET,HEAD api.github.com/repos/acme/web/**,/user", "api.github.com/graphql graphql=mutation:createPullRequest,addComment"}
	full := []string{"request", "--name", "github", "--env-var", "GH_TOKEN", "--route", routes[0], "--route", routes[1]}
	if _, stderr, code := capture(t, "", func() int { return Run(full) }); code != exitOK {
		t.Fatalf("exit = %d, want 0: %s", code, stderr)
	}
	if !slices.Equal(svc.gotRequest.Routes, routes) || svc.gotRequest.Hosts != nil {
		t.Fatalf("request = %#v, want the routes as written and no hosts", svc.gotRequest)
	}

	svc.gotRequest = agentcreds.RequestBody{}
	body := `{"name":"github","envVar":"GH_TOKEN","routes":["GET api.github.com/repos/acme/web/**"],"hosts":["uploads.github.com"]}`
	if _, stderr, code := capture(t, body, func() int { return Run([]string{"request", "--json"}) }); code != exitOK {
		t.Fatalf("exit = %d, want 0: %s", code, stderr)
	}
	if !slices.Equal(svc.gotRequest.Routes, []string{"GET api.github.com/repos/acme/web/**"}) || !slices.Equal(svc.gotRequest.Hosts, []string{"uploads.github.com"}) {
		t.Fatalf("request = %#v, want routes and hosts both", svc.gotRequest)
	}

	// A route that does not parse is the service's to refuse — this client
	// has no parser of its own (ADR 0031) — and its refusal reaches the agent
	// whole, naming the route, with the code it branches on.
	bad := "api.github.com graphql"
	svc.requestErr = fmt.Errorf("%w: route %q: graphql=OPS needs a comma list", agentcreds.ErrInvalid, bad)
	body = `{"name":"github","envVar":"GH_TOKEN","routes":["` + bad + `"]}`
	_, stderr, code := capture(t, body, func() int { return Run([]string{"request", "--json"}) })
	if code != exitError || !strings.Contains(stderr, `"code":"invalid"`) || !strings.Contains(stderr, bad) {
		t.Fatalf("exit = %d, stderr %q; want the service's invalid, naming the route", code, stderr)
	}
	_, stderr, code = capture(t, "", func() int {
		return Run([]string{"request", "--name", "github", "--env-var", "GH_TOKEN", "--route", bad})
	})
	if code != exitError || !strings.Contains(stderr, bad) {
		t.Fatalf("exit = %d, stderr %q; want the service's refusal, naming the route", code, stderr)
	}
}

// env prints what a shell evaluates to take up credentials granted after it
// started: one export per variable, sorted, each value quoted so the shell
// reads none of it.
func TestEnvPrintsExportsAShellEvaluates(t *testing.T) {
	svc := &fakeService{environment: map[string]string{
		"GH_TOKEN":  "ghp_sentinel",
		"NPM_TOKEN": "it's $(odd)",
	}}
	serve(t, svc)
	stdout, stderr, code := capture(t, "", func() int { return Run([]string{"env"}) })
	if code != exitOK {
		t.Fatalf("exit = %d: %s", code, stderr)
	}
	want := "export GH_TOKEN='ghp_sentinel'\nexport NPM_TOKEN='it'\\''s $(odd)'\n"
	if stdout != want {
		t.Fatalf("env =\n%s\nwant\n%s", stdout, want)
	}
	out, err := exec.CommandContext(t.Context(), "sh", "-c", stdout+`printf %s "$NPM_TOKEN"`).Output() //nolint:gosec // The test evaluates what env printed: that is what it checks.
	if err != nil || string(out) != "it's $(odd)" {
		t.Fatalf("a shell read the export as %q, %v; want the value unchanged", out, err)
	}
	stdout, _, code = capture(t, "", func() int { return Run([]string{"env", "--json"}) })
	var got agentcreds.EnvironmentResponse
	if code != exitOK || json.Unmarshal([]byte(stdout), &got) != nil || !reflect.DeepEqual(got.Variables, svc.environment) {
		t.Fatalf("env --json = %q (exit %d), want the variables", stdout, code)
	}
	if _, _, code := capture(t, "", func() int { return Run([]string{"env", "GH_TOKEN"}) }); code != exitUsage {
		t.Fatalf("exit = %d, want a usage error for an argument", code)
	}
}

// `request --wait` that runs out of time before the answer exits exitPending,
// never 0: a script that asks and then runs on `&&` must not go on unapproved.
// A request that never waited still exits 0 with the request pending.
func TestRequestWaitThatRunsOutIsPending(t *testing.T) {
	serve(t, &fakeService{status: agentcreds.RequestStatus{RequestID: "sreq_1", Status: agentcreds.StatusPending}})
	stdout, stderr, code := capture(t, "", func() int { return Run(append(askFlags, "--wait", "--timeout", "20ms")) })
	if code != exitPending || !strings.Contains(stdout, "sreq_1 pending") || !strings.Contains(stderr, "wait --json request 'sreq_1'") {
		t.Fatalf("exit %d, stdout %q, stderr %q; want exit %d, the request pending and how to resume", code, stdout, stderr, exitPending)
	}
	if _, _, code := capture(t, "", func() int { return Run(askFlags) }); code != exitOK {
		t.Fatalf("request without --wait exit = %d, want 0", code)
	}
}

// The outage this wait is for: the request is created, then every poll fails.
// The request is still open, as its creation said, so `request --wait` ends
// pending with the resume command and exit 3, not as a failure.
func TestRequestWaitThroughAnOutageIsPending(t *testing.T) {
	serve(t, &fakeService{statusErr: errors.New("the relay dropped the call")})
	stdout, stderr, code := capture(t, "", func() int { return Run(append(askFlags, "--wait", "--timeout", "50ms")) })
	if code != exitPending || !strings.Contains(stdout, "sreq_1 pending") || !strings.Contains(stderr, "wait --json request 'sreq_1'") {
		t.Fatalf("exit %d, stdout %q, stderr %q; want exit %d, the request pending and how to resume", code, stdout, stderr, exitPending)
	}
}

// Documents each within MaxPolicyBytes may still together outgrow the body
// the service reads: refused here, naming the limit, and nothing is sent.
func TestRequestRefusesPoliciesThatOutgrowTheBody(t *testing.T) {
	svc := &fakeService{}
	serve(t, svc)
	dir := t.TempDir()
	doc := `{"version":1,"description":"` + strings.Repeat("x", agentcreds.MaxPolicyBytes-200) + `","routes":[{"hosts":["a.example"]}]}`
	args := []string{"request", "--name", "github", "--env-var", "GH_TOKEN"}
	for i := range 20 {
		args = append(args, "--policy", writePolicy(t, dir, fmt.Sprintf("p%d.json", i), doc))
	}
	_, stderr, code := capture(t, "", func() int { return Run(args) })
	if code != exitUsage || !strings.Contains(stderr, "MaxBodyBytes") {
		t.Fatalf("exit = %d, stderr %q; want a usage error naming MaxBodyBytes", code, stderr)
	}
	if svc.gotRequest.Name != "" {
		t.Fatal("request sent, want nothing")
	}
}

// --add asks for the use part's routes in addition to what the box holds
// (ADR 26-11-03-329 §4), from the flags and from --json alike; without a use
// part there is nothing to add, and it is refused before anything is sent.
func TestRequestCarriesAnAskToAdd(t *testing.T) {
	svc := &fakeService{}
	serve(t, svc)
	if _, stderr, code := capture(t, "", func() int { return Run(append(slices.Clone(askFlags), "--add")) }); code != exitOK {
		t.Fatalf("exit = %d: %s", code, stderr)
	}
	if !svc.gotRequest.Add || svc.gotRequest.EnvVar != "GITHUB_TOKEN" {
		t.Fatalf("request = %#v, want its use part asked as an addition", svc.gotRequest)
	}
	svc.gotRequest = agentcreds.RequestBody{}
	body := `{"name":"github","envVar":"GITHUB_TOKEN","routes":["POST api.github.com/repos/acme/web/pulls"],"add":true}`
	if _, stderr, code := capture(t, body, func() int { return Run([]string{"request", "--json"}) }); code != exitOK {
		t.Fatalf("exit = %d: %s", code, stderr)
	}
	if !svc.gotRequest.Add {
		t.Fatalf("request = %#v, want \"add\" carried", svc.gotRequest)
	}
	svc.gotRequest = agentcreds.RequestBody{}
	_, stderr, code := capture(t, "", func() int {
		return Run([]string{"request", "--name", "github", "--add", "--delegate-route", "GET api.github.com/**"})
	})
	if code != exitUsage || !strings.Contains(stderr, "--add") || svc.gotRequest.Name != "" {
		t.Fatalf("an ask to add with no use part: exit = %d, stderr %s, sent %#v", code, stderr, svc.gotRequest)
	}
}

// A credential held under several grants lists each on its own line, so
// what goes when an addition lapses, and what stays, is read off it.
func TestListSaysEachGrantACredentialIsHeldTo(t *testing.T) {
	expires := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	serve(t, &fakeService{credentials: []agentcreds.Credential{{
		Name: "github", EnvVar: "GITHUB_TOKEN", Hosts: []string{"api.github.com", "uploads.github.com"},
		Grants: []agentcreds.CredentialGrant{
			{Hosts: []string{"api.github.com"}},
			{Hosts: []string{"uploads.github.com"}, Adds: true, ExpiresAt: &expires},
		},
	}}})
	stdout, _, code := capture(t, "", func() int { return Run([]string{"list"}) })
	if code != exitOK {
		t.Fatalf("exit = %d", code)
	}
	for _, want := range []string{
		"github (GITHUB_TOKEN), under 2 grants:",
		"  binding → api.github.com [never expires]",
		"  added → uploads.github.com [expires 2026-11-01T00:00:00Z]",
	} {
		if !strings.Contains(stdout, want) {
			t.Fatalf("stdout lacks %q:\n%s", want, stdout)
		}
	}
}

// A granted use part says how it was granted, so an agent that asked to add
// and was given a replacement knows what it no longer holds (ADR 26-11-03-329
// §4).
func TestWaitSaysHowTheUsePartWasGranted(t *testing.T) {
	granted := &agentcreds.Credential{Name: "github", EnvVar: "GITHUB_TOKEN", Hosts: []string{"api.github.com"}}
	for grantedAs, want := range map[string]string{
		agentcreds.GrantedAsAdd:     "granted as an addition: what you held in GITHUB_TOKEN stays as it was",
		agentcreds.GrantedAsReplace: "granted as a replacement: this is now your whole use of it in GITHUB_TOKEN",
	} {
		serve(t, &fakeService{requestPolls: []agentcreds.RequestStatus{
			{RequestID: "sreq_1", Status: agentcreds.StatusGranted, Use: &agentcreds.PartStatus{Status: agentcreds.StatusGranted, Credential: granted, GrantedAs: grantedAs}},
		}})
		stdout, stderr, code := capture(t, "", func() int { return Run(append(slices.Clone(askFlags), "--add", "--wait", "--timeout", "10s")) })
		if code != exitOK || !strings.Contains(stdout, want) {
			t.Fatalf("%s: exit = %d, stderr %s, stdout lacks %q:\n%s", grantedAs, code, stderr, want, stdout)
		}
	}
}

// delivering is a request granted by a person and not usable here yet.
func delivering(credential agentcreds.Credential) agentcreds.RequestStatus {
	credential.Undelivered("the pool's egress proxy has not taken up this grant yet")
	return agentcreds.RequestStatus{RequestID: "sreq_1", Status: agentcreds.StatusDelivering, Use: &agentcreds.PartStatus{Status: agentcreds.StatusDelivering, Credential: &credential}}
}

// `request --wait` waits through delivering, and exits 0 only once what was
// granted is usable here (ADR 26-12-04-514 §1).
func TestRequestWaitExitsZeroOnlyOnceDelivered(t *testing.T) {
	credential := agentcreds.Credential{Name: "github", EnvVar: "GITHUB_TOKEN", Hosts: []string{"api.github.com"}}
	svc := &fakeService{requestPolls: []agentcreds.RequestStatus{
		delivering(credential),
		{RequestID: "sreq_1", Status: agentcreds.StatusGranted, Use: &agentcreds.PartStatus{Status: agentcreds.StatusGranted, Credential: &credential}},
	}}
	serve(t, svc)
	stdout, stderr, code := capture(t, "", func() int { return Run(append(askFlags, "--wait", "--timeout", "30s")) })
	if code != exitOK || !strings.Contains(stdout, "sreq_1 granted") || strings.Contains(stdout, "PENDING DELIVERY") {
		t.Fatalf("exit %d, stdout %q, stderr %q; want granted once delivered", code, stdout, stderr)
	}
	if len(svc.requestIDs) != 2 {
		t.Fatalf("polled %d times, want through delivering to granted", len(svc.requestIDs))
	}
}

// A delivery stuck past --delivery-timeout ends the wait with the request
// printed delivering, what it waits on, that the grant stands, and exit 4:
// neither approval (0) nor an unanswered request to resume (3) (ADR
// 26-12-04-514 §4).
func TestRequestWaitWithAStuckDeliveryExitsUndelivered(t *testing.T) {
	stuck := delivering(agentcreds.Credential{Name: "github", EnvVar: "GITHUB_TOKEN", Hosts: []string{"api.github.com"}})
	serve(t, &fakeService{status: stuck})
	stdout, stderr, code := capture(t, "", func() int {
		return Run(append(askFlags, "--wait", "--timeout", "30s", "--delivery-timeout", "10ms"))
	})
	if code != exitUndelivered {
		t.Fatalf("exit = %d, want %d; stdout %q, stderr %q", code, exitUndelivered, stdout, stderr)
	}
	for _, want := range []string{"sreq_1 delivering", "use: delivering", "PENDING DELIVERY", "has not taken up this grant yet"} {
		if !strings.Contains(stdout, want) {
			t.Fatalf("stdout lacks %q:\n%s", want, stdout)
		}
	}
	if strings.Contains(stdout, "for every command you start from now on") {
		t.Fatalf("an undelivered grant is promised in its variable:\n%s", stdout)
	}
	for _, want := range []string{"Granted, but not usable in this discobox yet", "Do not ask for it again", "wait --json request 'sreq_1'"} {
		if !strings.Contains(stderr, want) {
			t.Fatalf("stderr lacks %q:\n%s", want, stderr)
		}
	}

	// The same as JSON: the status on stdout, the progress on stderr.
	stdout, stderr, code = capture(t, "", func() int {
		return Run([]string{"wait", "--json", "--timeout", "30s", "--delivery-timeout", "10ms", "request", "sreq_1"})
	})
	var status agentcreds.RequestStatus
	if err := json.Unmarshal([]byte(stdout), &status); err != nil || code != exitUndelivered || status.Use.Credential.Delivery != agentcreds.DeliveryPending {
		t.Fatalf("exit %d, stdout %q (%v)", code, stdout, err)
	}
	if !strings.Contains(stderr, `"status":"delivering"`) {
		t.Fatalf("stderr = %q, want a delivering progress envelope", stderr)
	}
}

// A part denied beside one still delivering is answered: the wait exits 1,
// as for any denied part, not 4, which would tell the agent its grant
// stands.
func TestRequestWaitWithADeniedPartBesideADeliveryExitsDenied(t *testing.T) {
	stuck := delivering(agentcreds.Credential{Name: "github", EnvVar: "GITHUB_TOKEN", Hosts: []string{"api.github.com"}})
	stuck.Delegate = &agentcreds.PartStatus{Status: agentcreds.StatusDenied}
	serve(t, &fakeService{status: stuck})
	stdout, stderr, code := capture(t, "", func() int {
		return Run([]string{"wait", "--timeout", "30s", "--delivery-timeout", "10ms", "request", "sreq_1"})
	})
	if code != exitError || !strings.Contains(stdout, "delegate: denied") || strings.Contains(stderr, "Do not ask for it again") {
		t.Fatalf("exit = %d, want %d; stdout %q, stderr %q", code, exitError, stdout, stderr)
	}
}

// --delivery-timeout is a lifetime to wait, refused when it is none.
func TestRequestRefusesANonPositiveDeliveryTimeout(t *testing.T) {
	serve(t, &fakeService{})
	if _, _, code := capture(t, "", func() int { return Run(append(askFlags, "--wait", "--delivery-timeout", "0s")) }); code != exitUsage {
		t.Fatalf("exit = %d, want %d", code, exitUsage)
	}
}

// list and env show a credential granted and not delivered as its own
// state: pending delivery, with what it waits on (ADR 26-12-04-514 §3).
func TestListSaysACredentialIsPendingDelivery(t *testing.T) {
	credential := agentcreds.Credential{Name: "github", EnvVar: "GITHUB_TOKEN", Hosts: []string{"api.github.com"}}
	credential.Undelivered("this discobox has not fetched the value from its pool yet")
	serve(t, &fakeService{credentials: []agentcreds.Credential{credential}})
	stdout, stderr, code := capture(t, "", func() int { return Run([]string{"list"}) })
	if code != exitOK || !strings.Contains(stdout, "PENDING DELIVERY: granted, and not usable in this discobox yet: this discobox has not fetched the value") {
		t.Fatalf("exit %d, stdout %q, stderr %q", code, stdout, stderr)
	}
}

// list --routes shows every list each grant is held to, whose each is, and
// that all of them must allow a request; a list that allows nothing and lists
// the service did not report read differently.
func TestListRoutesShowsWhatEachGrantIsHeldTo(t *testing.T) {
	svc := &fakeService{credentials: []agentcreds.Credential{
		{Name: "github", EnvVar: "GH_TOKEN", Hosts: []string{"api.github.com"}, Grants: []agentcreds.CredentialGrant{
			{Hosts: []string{"api.github.com"}, RouteLists: []agentcreds.RouteList{
				{Source: agentcreds.RouteSourceSecret, Routes: []string{"api.github.com"}},
				{Source: agentcreds.RouteSourceBinding, Routes: []string{"GET api.github.com/repos/acme/web/**", "api.github.com/graphql graphql=query"}},
			}},
			{Hosts: []string{"api.github.com"}, Adds: true, RouteLists: []agentcreds.RouteList{
				{Source: agentcreds.RouteSourceConstraint, Routes: []string{}},
			}},
		}},
		{Name: "npm", EnvVar: "NPM_TOKEN", Hosts: []string{"registry.npmjs.org"}, Grants: []agentcreds.CredentialGrant{{Hosts: []string{"registry.npmjs.org"}}}},
		{Name: "aws", Hosts: []string{"amazonaws.com"}, Purpose: agentcreds.PurposeDelegate, RouteLists: []agentcreds.RouteList{
			{Source: agentcreds.RouteSourceSecret, Routes: []string{"amazonaws.com"}},
		}},
	}}
	serve(t, svc)
	stdout, _, code := capture(t, "", func() int { return Run([]string{"list", "--routes"}) })
	if code != exitOK || !svc.gotList.Routes {
		t.Fatalf("exit = %d, asked %+v; want routes asked for", code, svc.gotList)
	}
	want := `github (GH_TOKEN), under 2 grants:
  binding → api.github.com [never expires]
    a request must match a route in each of these 2 lists:
    the credential's own routes:
      api.github.com
    the routes granted here:
      GET api.github.com/repos/acme/web/**
      api.github.com/graphql graphql=query
  added → api.github.com [never expires]
    a further limit on the credential: none, so nothing is allowed
npm (NPM_TOKEN → registry.npmjs.org) [never expires]
  routes not reported: the credentials service is older than this command, or there are too many to list
aws (delegate: give it to the discoboxes you create → amazonaws.com) [never expires]
  the credential's own routes:
    amazonaws.com
`
	if stdout != want {
		t.Fatalf("stdout =\n%s\nwant\n%s", stdout, want)
	}

	stdout, _, code = capture(t, "", func() int { return Run([]string{"list", "--routes", "--json"}) })
	var got agentcreds.ListResponse
	if err := json.Unmarshal([]byte(stdout), &got); code != exitOK || err != nil || !reflect.DeepEqual(got.Credentials, svc.credentials) {
		t.Fatalf("exit = %d, JSON = %s (%v); want the service's credentials", code, stdout, err)
	}
}

// The plain list asks for no routes and prints none.
func TestListWithoutRoutesNeitherAsksForNorPrintsThem(t *testing.T) {
	svc := &fakeService{credentials: []agentcreds.Credential{
		{Name: "github", EnvVar: "GH_TOKEN", Hosts: []string{"api.github.com"}, Grants: []agentcreds.CredentialGrant{{Hosts: []string{"api.github.com"}}}},
	}}
	serve(t, svc)
	stdout, _, code := capture(t, "", func() int { return Run([]string{"list"}) })
	if want := "github (GH_TOKEN → api.github.com) [never expires]\n"; code != exitOK || svc.gotList.Routes || stdout != want {
		t.Fatalf("exit = %d, asked %+v, stdout = %q, want %q", code, svc.gotList, stdout, want)
	}
	stdout, _, code = capture(t, "", func() int { return Run([]string{"list", "--json"}) })
	if want := `{"credentials":[{"name":"github","envVar":"GH_TOKEN","hosts":["api.github.com"],"grants":[{"hosts":["api.github.com"]}]}]}` + "\n"; code != exitOK || svc.gotList.Routes || stdout != want {
		t.Fatalf("exit = %d, asked %+v, stdout = %q, want %q", code, svc.gotList, stdout, want)
	}
}
