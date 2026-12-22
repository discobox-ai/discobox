package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/adrg/xdg"
	"github.com/spf13/cobra"

	apiclientgen "github.com/discobox-ai/discobox/api/gen"
	apimodel "github.com/discobox-ai/discobox/api/model"
	"github.com/discobox-ai/discobox/internal/filelock"
	"github.com/discobox-ai/discobox/pkg/endpoint"
	idpkg "github.com/discobox-ai/x/id"
)

// A client has one primary server — what --server names — and any number of
// registered ones beside it (ADR 0116 §3). Listings span all of them, and an
// operation on a discobox goes to the server it is on.

// serversFile is where the registered servers are kept: the user's config
// directory, beside the server's own server.yaml. It is configuration rather
// than state — what is in it is the user's decision, and means something to
// them — which is the line <state> is drawn on.
func serversFile() string {
	return filepath.Join(xdg.ConfigHome, "discobox", "servers.json")
}

// serversLockName is held across a read-modify-write of the registry, beside
// the file it guards.
const serversLockName = "servers.lock"

// registryLockWait is how long one command waits for another's
// read-modify-write. Long enough that two overlapping registrations queue
// rather than fail, short enough that a lock left by a killed process does not
// look like a hang.
const registryLockWait = 5 * time.Second

// withServerRegistry runs change against the registry with the lock held
// across the read, the change, and the write, saving what change leaves
// behind when it reports it changed anything.
//
// Every writer goes through this because the loser of a race here is not a
// convenience: this file decides which servers exist. Load, edit and save as
// three separate steps means a second command that read the same file appends
// its own entry and renames its copy over the first, so a registration the
// user was told had succeeded is gone — and an `admin remote rm` in that window
// brings the removed server back. Registering is also the one write no user
// asks for, since any command handed an address does it, so two of them
// overlapping is ordinary rather than unlucky.
func withServerRegistry(change func(reg *serverRegistry) (bool, error)) error {
	path := serversFile()
	dir := filepath.Dir(path)
	if err := ensureStateDir(dir); err != nil {
		return err
	}
	lock, err := acquireFileLock(filepath.Join(dir, serversLockName), registryLockWait)
	if errors.Is(err, filelock.ErrBusy) {
		return errors.New("another discobox command is still changing the registered servers; try again")
	}
	if err != nil {
		return err
	}
	defer func() { _ = lock.Release() }()
	reg, err := loadServerRegistry()
	if err != nil {
		return err
	}
	changed, err := change(&reg)
	if err != nil || !changed {
		return err
	}
	return reg.save()
}

// registeredServer is one server the user registered: the name it is listed
// under, which is theirs to choose, the address it is reached at, and its peer
// ID as the server gave it when it was registered — empty only for a server
// from before every server had one (ADR 0117).
type registeredServer struct {
	Name    string `json:"name"`
	Address string `json:"address"`
	ID      string `json:"id,omitempty"`
}

type serverRegistry struct {
	// Primary is the address of the registered server that is the primary
	// when neither --server nor DISCOBOX_SERVER names one (ADR 0135); empty
	// is the local server. It is an address rather than a name so a rename
	// leaves it alone, and `admin remote rm` refuses the entry it points at.
	Primary string             `json:"primary,omitempty"`
	Servers []registeredServer `json:"servers"`
}

// loadServerRegistry reads the registered servers; no file is no servers.
//
// A file that does not parse is an error, unlike the CLI's state files, which
// cost only a convenience when they go bad: this is what somebody wrote down,
// and listing none of their servers would look like the servers had gone.
func loadServerRegistry() (serverRegistry, error) {
	path := serversFile()
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return serverRegistry{}, nil
	}
	if err != nil {
		return serverRegistry{}, err
	}
	var reg serverRegistry
	if err := json.Unmarshal(data, &reg); err != nil {
		return serverRegistry{}, fmt.Errorf("read %s: %w", path, err)
	}
	return reg, nil
}

func (r serverRegistry) save() error {
	return writeStateFile(serversFile(), r)
}

func (r serverRegistry) byName(name string) (int, bool) {
	for i, entry := range r.Servers {
		if entry.Name == name {
			return i, true
		}
	}
	return 0, false
}

// byServer finds the entry for the server at address, however either was
// written (serverKey), or with the peer ID peerID when that is known: one
// server reached over http and over iroh is two addresses and one peer.
func (r serverRegistry) byServer(address, peerID string) (int, bool) {
	key := serverKey(address)
	for i, entry := range r.Servers {
		if serverKey(entry.Address) == key || samePeer(entry.ID, peerID) {
			return i, true
		}
	}
	return 0, false
}

// samePeer reports whether two written peer IDs are one, however each was
// spelled. An empty one is no peer and matches nothing.
func samePeer(a, b string) bool {
	a, b = endpoint.NormalizePeerID(a), endpoint.NormalizePeerID(b)
	return a != "" && a == b
}

// peerID is the server's peer ID in its written form, from its address when
// the address names one and from the server otherwise (serverIdentity); empty
// when it has none, or did not say in time. It is what a registration records.
func (a *App) peerID(ctx context.Context) string {
	ctx, cancel := context.WithTimeout(ctx, serverInfoTimeout)
	defer cancel()
	return a.serverIdentity(ctx).PeerID
}

// serverNameMaxLen is a DNS label's length: a name is something typed, and a
// server's hostname is what it usually starts from.
const serverNameMaxLen = 63

// validServerName reports why name cannot name a registered server. A name is
// what --server takes in place of an address, so it can never contain the
// "://" every address has, and it is kept to what a shell needs no quoting for.
func validServerName(name string) error {
	if name == "" {
		return fmt.Errorf("a server name is required")
	}
	if len(name) > serverNameMaxLen {
		return fmt.Errorf("server name %q is longer than %d characters", name, serverNameMaxLen)
	}
	for i, r := range name {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9':
		case (r == '-' || r == '.' || r == '_') && i > 0:
		default:
			return fmt.Errorf("server name %q may use lowercase letters and digits, and . _ - after the first character", name)
		}
	}
	return nil
}

// registrationName is the name a server is registered under when nobody chose
// one: the name it offers (ADR 0116 §2), made into one a name may be. A server
// that offers none, or none that survives, is named after its address.
func registrationName(offered, address string) string {
	if name := sanitizeServerName(offered); name != "" {
		return name
	}
	if name := sanitizeServerName(addressLabel(address)); name != "" {
		return name
	}
	return "server"
}

func sanitizeServerName(value string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(strings.TrimSpace(value)) {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9', r == '.', r == '_':
			b.WriteRune(r)
		case b.Len() > 0 && !strings.HasSuffix(b.String(), "-"):
			b.WriteByte('-')
		}
	}
	name := strings.Trim(b.String(), "-._")
	if len(name) > serverNameMaxLen {
		name = strings.TrimRight(name[:serverNameMaxLen], "-._")
	}
	return name
}

// uniqueServerName is base, or base with the first -2, -3… nothing registered
// is called yet.
func uniqueServerName(reg serverRegistry, base string) string {
	if _, taken := reg.byName(base); !taken {
		return base
	}
	for n := 2; ; n++ {
		suffix := fmt.Sprintf("-%d", n)
		candidate := base
		if len(candidate)+len(suffix) > serverNameMaxLen {
			candidate = strings.TrimRight(candidate[:serverNameMaxLen-len(suffix)], "-._")
		}
		candidate += suffix
		if _, taken := reg.byName(candidate); !taken {
			return candidate
		}
	}
}

// addressLabel is what a server is called when nothing names it: the part of
// its address a person would recognize it by.
func addressLabel(address string) string {
	parsed, err := endpoint.Parse(address)
	if err != nil {
		return strings.TrimSpace(address)
	}
	switch parsed.Scheme {
	case "unix", "npipe":
		return "local"
	case "iroh":
		if id, err := parsed.IrohID(); err == nil {
			return id.Short()
		}
	case endpoint.SchemeDiscobox:
		return parsed.Name
	case "http", "https":
		if u, err := url.Parse(parsed.Value); err == nil {
			return u.Hostname()
		}
	}
	return strings.TrimSpace(address)
}

// addressPeerID is the peer an address names, in its written form, or empty
// for an address that names its server some other way. It is what the primary
// can be compared against a registration by without asking anybody.
func addressPeerID(address string) string {
	parsed, err := endpoint.Parse(address)
	if err != nil || parsed.Scheme != "iroh" {
		return ""
	}
	id, err := parsed.IrohID()
	if err != nil {
		return ""
	}
	return id.String()
}

// serverKey is what makes two addresses one server however each was written:
// the endpoint they parse to. A peer is its ID whatever its dashes and case,
// an https server its URL, a socket its path.
func serverKey(address string) string {
	parsed, err := endpoint.Parse(address)
	if err != nil {
		return strings.TrimSpace(address)
	}
	value := parsed.Value
	if parsed.Scheme != "unix" && parsed.Scheme != "npipe" {
		value = strings.ToLower(strings.TrimRight(value, "/"))
	}
	return parsed.Scheme + " " + value
}

// resolveServerName settles which server is the primary. --server and
// DISCOBOX_SERVER name it when chosen says one of them was given, as an address,
// a registered server's name (ADR 0116 §3), or the name `discobox admin api
// serve` lists the unregistered primary under (unregisteredPrimaryName);
// otherwise it is the primary `discobox admin remote primary` recorded, and the
// local server when none was (ADR 0135). An address always has a scheme and a
// name never can, so which one was written is never a guess. A registered name
// wins over the primary's label, as the listing already says: the primary is
// then "_primary".
func (a *App) resolveServerName(chosen bool) error {
	value := strings.TrimSpace(a.serverURL)
	if chosen && (value == "" || strings.Contains(value, "://")) {
		return nil
	}
	reg, err := loadServerRegistry()
	if err != nil {
		return err
	}
	if !chosen {
		a.serverURL = reg.unchosenPrimary()
		return nil
	}
	if i, ok := reg.byName(value); ok {
		a.serverURL = reg.Servers[i].Address
		return nil
	}
	primary := reg.unchosenPrimary()
	if name, ok := reg.unregisteredPrimaryName(primary); ok && name == value {
		a.serverURL = primary
		return nil
	}
	return fmt.Errorf("--server %q is neither an address nor a registered server; `discobox admin remote` lists the registered ones", value)
}

// unchosenPrimary is the primary a command run without --server or
// DISCOBOX_SERVER reaches: the one `discobox admin remote primary` recorded,
// and the local server when none was.
func (r serverRegistry) unchosenPrimary() string {
	if r.Primary != "" {
		return r.Primary
	}
	return endpoint.DefaultEndpoint()
}

// unregisteredPrimaryName is the name `discobox admin api serve` lists the
// primary at address under when nobody registered it: its address label, or
// "_primary" when a registered server already has that name, since registered
// names cannot start with an underscore. ok is false when the primary is
// registered, and then goes by its registered name. Registration is judged as
// the API's listing judges it (apiServerKey), so the two never disagree on whether it is registered.
func (r serverRegistry) unregisteredPrimaryName(address string) (string, bool) {
	if r.serverSet(address, apiServerKey)[0].registered {
		return "", false
	}
	name := addressLabel(address)
	if _, collision := r.byName(name); collision {
		return "_primary", true
	}
	return name, true
}

// serverChosen reports whether this invocation names its server itself, with
// --server or DISCOBOX_SERVER, rather than leaving it to the recorded primary.
func serverChosen(cmd *cobra.Command) bool {
	if flag := cmd.Flags().Lookup("server"); flag != nil && flag.Changed {
		return true
	}
	return strings.TrimSpace(os.Getenv(serverEnv)) != ""
}

// server is one server this invocation lists discoboxes from: the primary, or
// one the user registered.
type server struct {
	// name is what the server is listed as: its registered name, or for a
	// primary nobody registered, the name it offers once it has been asked,
	// and its address until then.
	name       string
	address    string
	primary    bool
	registered bool
	// id is the server's peer ID as registered, or as a primary nobody
	// registered gave it when asked; empty when unknown or it has none.
	id string
	// app is this invocation aimed at the server. Every path a command takes
	// to "the server" reads the App it runs on — the API client, the git
	// transport, the terminals, the ssh ProxyCommand — so aiming one is all it
	// takes to act on a discobox there.
	app *App
}

// servers is every server this invocation lists: the primary first, then the
// registered ones in the order they were registered, with a primary that is
// also registered listed once, under its registered name. It is read once per
// invocation, so every listing in it agrees on which servers there are.
func (a *App) servers() ([]*server, error) {
	a.serversOnce.Do(func() {
		a.serverSet, a.serverSetErr = a.loadServers()
	})
	return a.serverSet, a.serverSetErr
}

func (a *App) loadServers() ([]*server, error) {
	reg, err := loadServerRegistry()
	if err != nil {
		return nil, err
	}
	set := reg.serverSet(a.serverURL, serverKey)
	set[0].app = a
	for _, entry := range set[1:] {
		entry.app = a.forServer(entry.address)
	}
	return set, nil
}

// serverSet lists the primary first and collapses its registration into that
// entry. The address's peer ID can match a registration without a network call.
func (r serverRegistry) serverSet(address string, addressKey func(string) string) []*server {
	primary := &server{name: addressLabel(address), address: address, primary: true}
	set := []*server{primary}
	key, peer := addressKey(address), addressPeerID(address)
	for _, entry := range r.Servers {
		if addressKey(entry.Address) == key || samePeer(entry.ID, peer) {
			primary.name, primary.registered, primary.id = entry.Name, true, entry.ID
			continue
		}
		set = append(set, &server{name: entry.Name, address: entry.Address, registered: true, id: entry.ID})
	}
	return set
}

// serverNamed is the server in set listed as name. Callers pass the registered
// servers: their names are unique, and the primary's may be anything it offers.
func serverNamed(set []*server, name string) (*server, bool) {
	for _, s := range set {
		if s.name == name {
			return s, true
		}
	}
	return nil, false
}

// forServer is this invocation aimed at another server: the same transport
// settings, source directory and output, a different --server.
//
// It is never started — only the primary may be (ADR 0116 §3) — it works in
// the server's default project, since a project ID names a project on one
// server only, and it does not carry --token, which was given for the primary.
func (a *App) forServer(address string) *App {
	primary := a
	if a.madeFrom != nil {
		primary = a.madeFrom
	}
	return &App{
		madeFrom:      primary,
		serverURL:     address,
		irohRelayURLs: a.irohRelayURLs,
		irohLogLevel:  a.irohLogLevel,
		projectID:     defaultProjectAlias,
		output:        a.output,
		quiet:         a.quiet,
		debug:         a.debug,
		autoStart:     autoStartServerFalse,
		errOut:        a.errOut,
		leaderKey:     a.leaderKey,
		resumeToken:   a.resumeToken,

		sandboxConfigPath: a.sandboxConfigPath,
	}
}

// serverInfoTimeout bounds asking a server what it is called. The name is a
// label, so a server slow to give one is named after its address rather than
// waited on.
const serverInfoTimeout = 5 * time.Second

// offeredName is the name a server offers for itself (ADR 0116 §2), or empty
// when it offers none: no hostname, a version that predates GET /server, or
// no answer in time. Nothing depends on it but a default.
func offeredName(ctx context.Context, client *apiclientgen.Client) string {
	ctx, cancel := context.WithTimeout(ctx, serverInfoTimeout)
	defer cancel()
	res, err := client.GetServerInfo(ctx)
	if err != nil {
		return ""
	}
	info, err := expectResponse[apimodel.ServerInfo](res)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(info.Name.Or(""))
}

// registeredServerTimeout is how long anything that spans servers waits on a
// registered one that is sending nothing (ADR 0116 §4). The primary is waited
// on as it always was; a registered server silent for this long is reported and
// left out, rather than holding every other server's discoboxes back with it.
// A variable only so tests can shorten it.
var registeredServerTimeout = 10 * time.Second

// registeredServerTotalTimeout is the most a registered server may take over
// its whole answer, however steadily it sends. Without it, a server that sends
// a little at a time and is never silent for registeredServerTimeout would hold
// every other server's discoboxes back for as long as it kept sending. It is
// minutes, far beyond what a large listing on a slow link takes (169 discoboxes
// over iroh took seconds). A variable only so tests can shorten it.
var registeredServerTotalTimeout = 3 * time.Minute

// bounded is ctx for listing this server. For one that is not the primary it
// ends once the server has sent nothing for registeredServerTimeout, or once
// registeredServerTotalTimeout has passed, whichever comes first.
func (s *server) bounded(ctx context.Context) (context.Context, context.CancelFunc) {
	if s.primary {
		return ctx, func() {}
	}
	total := registeredServerTotalTimeout
	ctx, cancelTotal := context.WithTimeoutCause(ctx, total, serverLimit{limit: total})
	ctx, cancelSilence := withSilenceLimit(ctx, registeredServerTimeout)
	return ctx, func() {
		cancelSilence()
		cancelTotal()
	}
}

// boundedBy is ctx limited to limit in all, for work that is not a listing.
// The primary is never bounded here either, since a command waits on its own
// server as long as it always did.
func (s *server) boundedBy(ctx context.Context, limit time.Duration) (context.Context, context.CancelFunc) {
	if s.primary {
		return ctx, func() {}
	}
	return context.WithTimeout(ctx, limit)
}

// serverSandbox is a discobox and the server it was listed from.
type serverSandbox struct {
	server  *server
	sandbox apimodel.Sandbox
}

// unansweredServer is a registered server a listing asked and could not list:
// one that did not answer, or one newer than this CLI that answered with what
// the CLI cannot read (newerServer). Either way its discoboxes are missing
// from the listing rather than gone.
type unansweredServer struct {
	server *server
	err    error
}

// note says why this server's discoboxes are missing from what the caller
// shows, for a caller saying they are not listed or not offered (missing). A
// server newer than this CLI answered, and is said as that.
func (u unansweredServer) note(note noteFunc, missing string) {
	var newer *newerServer
	if errors.As(u.err, &newer) {
		note("%s's discoboxes are not %s: %v", u.server.name, missing, newer)
		return
	}
	note("%s, so its discoboxes are not %s: %v", notAnswered([]unansweredServer{u}), missing, u.err)
}

// stillSending reports whether err is a server that was still sending when its
// total time ran out: it answered, but not in time, which is a different thing
// to say than that it did not answer.
func stillSending(err error) bool {
	var limit serverLimit
	return errors.As(err, &limit) && !limit.silent
}

// notAnswered says which servers could not be listed, by name, for a message:
// "beta did not answer; gamma was still sending when the time ran out". Every
// message about a registered server that could not be listed words it here, so
// that none of them says a server that was still sending did not answer.
func notAnswered(unlisted []unansweredServer) string {
	var silent, sending []string
	for _, s := range unlisted {
		if stillSending(s.err) {
			sending = append(sending, s.server.name)
		} else {
			silent = append(silent, s.server.name)
		}
	}
	var said []string
	if len(silent) > 0 {
		said = append(said, strings.Join(silent, ", ")+" did not answer")
	}
	if len(sending) > 0 {
		verb := " was"
		if len(sending) > 1 {
			verb = " were"
		}
		said = append(said, strings.Join(sending, ", ")+verb+" still sending when the time ran out")
	}
	return strings.Join(said, "; ")
}

// unansweredWhy is why the servers could not be listed, for a message: the
// ones that did not answer, or answered too slowly, by name (notAnswered), and
// each one newer than this CLI as its newerServer says it, with both versions
// and the upgrade.
func unansweredWhy(unlisted []unansweredServer) string {
	var missed []unansweredServer
	var why []string
	for _, s := range unlisted {
		var newer *newerServer
		if errors.As(s.err, &newer) {
			why = append(why, newer.Error())
			continue
		}
		missed = append(missed, s)
	}
	if len(missed) > 0 {
		why = append([]string{notAnswered(missed)}, why...)
	}
	return strings.Join(why, "; ")
}

// listEveryServer is `discobox ls` across every server: the primary's
// discoboxes in --project, each registered server's in its default project,
// asked concurrently and narrowed to filter. The primary failing fails the
// listing, as it always did. A registered server failing is returned as
// unreachable beside everything the others listed.
//
// A filter naming a server asks that one alone, and its failing fails the
// listing: there is nothing else to list beside it. A registered server is
// known by its name before anything is asked; any other name can only be the
// primary's, which a primary nobody registered says once it answers, so the
// name is held against what it answered. A primary that offers the name a
// registered server already has is two rows the SERVER column cannot tell
// apart: the name goes to the registered one, and the primary's address still
// names the primary.
//
// A discobox listed by two servers is one server registered under two
// addresses — IDs are random, so it cannot be two discoboxes — and is listed
// once, from whichever comes first: the primary, or the one registered first.
func (a *App) listEveryServer(ctx context.Context, filter sandboxFilter) ([]serverSandbox, []unansweredServer, error) {
	set, err := a.servers()
	if err != nil {
		return nil, nil, err
	}
	if filter.server != "" {
		unknown := func() error {
			names := make([]string, len(set))
			for i, s := range set {
				names[i] = s.name
			}
			return fmt.Errorf("no server named %q; the servers are %s", filter.server, strings.Join(names, ", "))
		}
		asked := set[0]
		if s, ok := serverNamed(set[1:], filter.server); ok {
			asked = s
		}
		// A primary nobody registered is listed under the name it offers,
		// and its address until it has: either names it. A registered one
		// has its name already, so a name that is not it is refused before
		// anything is asked — and whether or not the primary is up.
		address := asked.name
		if asked.primary && asked.registered && filter.server != address {
			return nil, nil, unknown()
		}
		sandboxes, err := asked.listSandboxes(ctx, filter, true)
		if err != nil {
			return nil, nil, err
		}
		if filter.server != asked.name && filter.server != address {
			return nil, nil, unknown()
		}
		listed := make([]serverSandbox, 0, len(sandboxes))
		for _, sandbox := range sandboxes {
			listed = append(listed, serverSandbox{server: asked, sandbox: sandbox})
		}
		return listed, nil, nil
	}
	type result struct {
		sandboxes []apimodel.Sandbox
		err       error
	}
	results := make([]result, len(set))
	var wg sync.WaitGroup
	for i, s := range set {
		wg.Add(1)
		go func() {
			defer wg.Done()
			results[i].sandboxes, results[i].err = s.listSandboxes(ctx, filter, len(set) > 1)
		}()
	}
	wg.Wait()

	var listed []serverSandbox
	var unreachable []unansweredServer
	seen := map[string]bool{}
	for i, s := range set {
		if err := results[i].err; err != nil {
			if s.primary {
				return nil, nil, err
			}
			unreachable = append(unreachable, unansweredServer{server: s, err: err})
			continue
		}
		for _, sandbox := range results[i].sandboxes {
			if seen[sandbox.ID] {
				continue
			}
			seen[sandbox.ID] = true
			listed = append(listed, serverSandbox{server: s, sandbox: sandbox})
		}
	}
	return listed, unreachable, nil
}

// listSandboxes is one server's part of a listing. named asks a primary
// nobody registered what it is called, which is only worth a round trip once
// there is more than one server to tell apart.
func (s *server) listSandboxes(ctx context.Context, filter sandboxFilter, named bool) ([]apimodel.Sandbox, error) {
	ctx, cancel := s.bounded(ctx)
	defer cancel()
	projectID, client, err := s.projectClient(ctx)
	if err != nil {
		return nil, err
	}
	sandboxes, err := s.app.listProjectSandboxes(ctx, client, projectID, filter)
	if err != nil {
		return nil, s.app.explainUndecodable(ctx, s.called(), err)
	}
	if named && s.primary && !s.registered {
		if name := offeredName(ctx, client); name != "" {
			s.name = name
		}
	}
	return sandboxes, nil
}

// called is the server as a message names it: its name, except for a primary
// nobody registered, whose name until it has offered one is its address.
func (s *server) called() string {
	if s.primary && !s.registered {
		return "the server"
	}
	return s.name
}

// projectClient is what a request to this server needs: the project it works
// in and a client for its endpoint, which is resolved first so a server that
// cannot be reached says so here rather than on the request.
func (s *server) projectClient(ctx context.Context) (string, *apiclientgen.Client, error) {
	if _, err := s.app.resolveServerAddress(ctx); err != nil {
		return "", nil, err
	}
	projectID, err := s.app.projectIDValue()
	if err != nil {
		return "", nil, err
	}
	client, err := s.app.apiClient()
	if err != nil {
		return "", nil, err
	}
	return projectID, client, nil
}

// findSandbox looks for a discobox by ID, or by a prefix unique among this
// server's, the way `discobox attach` takes one. found is false when the
// server has no such discobox, which is a different answer from not being
// able to ask.
func (s *server) findSandbox(ctx context.Context, value string) (projectID, sandboxID string, client *apiclientgen.Client, found bool, err error) {
	ctx, cancel := s.bounded(ctx)
	defer cancel()
	projectID, client, err = s.projectClient(ctx)
	if err != nil {
		return "", "", nil, false, err
	}
	res, err := client.ListSandboxes(ctx, apiclientgen.ListSandboxesParams{ProjectId: projectID, View: apiclientgen.NewOptListSandboxesView(apiclientgen.ListSandboxesViewSummary)})
	if err != nil {
		return "", "", nil, false, s.app.explainUndecodable(ctx, s.called(), err)
	}
	body, err := expectResponse[apimodel.ListSandboxesBody](res)
	if err != nil {
		return "", "", nil, false, err
	}
	ids := make([]string, 0, len(body.GetSandboxes()))
	for _, sandbox := range body.GetSandboxes() {
		ids = append(ids, sandbox.ID)
	}
	matches := matchSandboxIDs(value, ids)
	switch len(matches) {
	case 0:
		return projectID, "", client, false, nil
	case 1:
		return projectID, matches[0], client, true, nil
	default:
		return "", "", nil, false, &ambiguousShortID{server: s.name, value: value, matches: matches}
	}
}

// ambiguousShortID is a server that answered and found more than one discobox
// for a short ID. It is not a server that could not be reached, and the
// difference matters once more than one server is asked (ADR 0116 §4): the
// matching IDs are the answer the caller needs to tell them apart, and filing
// this with the transport failures throws them away.
type ambiguousShortID struct {
	server  string
	value   string
	matches []string
}

func (e *ambiguousShortID) Error() string {
	return fmt.Sprintf("short discobox ID %q is ambiguous on %s; matches %s", e.value, e.server, strings.Join(e.matches, ", "))
}

// matchSandboxIDs is what value names among ids: itself when it is a whole ID
// or not shaped like a prefix, and every ID it is a unique prefix of
// otherwise — resolveShortID's reading, answering "none" rather than failing.
// The hostname spelling ("sbx-…") reads as the ID it is, as it does wherever
// else a discobox ID is resolved.
func matchSandboxIDs(value string, ids []string) []string {
	value = idpkg.Canonical(idpkg.PrefixSandbox, value)
	if isResolvableShortID(value) {
		return idpkg.ResolveShort(value, ids)
	}
	for _, id := range ids {
		if id == value {
			return []string{id}
		}
	}
	return nil
}

// findOnEveryServer resolves a discobox ID across servers (ADR 0116 §4): the
// primary first, as with one server, and the registered servers only when the
// primary has no such discobox, so an ID copied from `discobox ls` works
// whichever server listed it. It answers with the server rather than its App,
// so a caller comparing where two discoboxes are can name both.
func (a *App) findOnEveryServer(ctx context.Context, set []*server, value string) (*server, string, string, *apiclientgen.Client, error) {
	value, err := parseIDArg(value, "discobox ID")
	if err != nil {
		return nil, "", "", nil, err
	}
	projectID, sandboxID, client, found, err := set[0].findSandbox(ctx, value)
	if err != nil {
		return nil, "", "", nil, err
	}
	if found {
		return set[0], projectID, sandboxID, client, nil
	}

	type hit struct {
		server             *server
		projectID, sandbox string
		client             *apiclientgen.Client
	}
	var (
		mu        sync.Mutex
		hits      []hit
		missed    []unansweredServer
		newer     []error
		ambiguous []error
		wg        sync.WaitGroup
	)
	for _, s := range set[1:] {
		wg.Add(1)
		go func() {
			defer wg.Done()
			projectID, sandboxID, client, found, err := s.findSandbox(ctx, value)
			mu.Lock()
			defer mu.Unlock()
			switch {
			case err != nil:
				var short *ambiguousShortID
				if errors.As(err, &short) {
					ambiguous = append(ambiguous, err)
					break
				}
				// A server newer than this CLI answered; what it said is
				// what this CLI cannot read, and that is the reason to give.
				var tooNew *newerServer
				if errors.As(err, &tooNew) {
					newer = append(newer, err)
					break
				}
				missed = append(missed, unansweredServer{server: s, err: err})
			case found:
				hits = append(hits, hit{server: s, projectID: projectID, sandbox: sandboxID, client: client})
			}
		}()
	}
	wg.Wait()
	// A server that found more than one discobox answered, and one such answer
	// settles the argument whatever the others found: the ID is short enough to
	// mean two discoboxes. Its matches are what says which, so they are what is
	// reported rather than the server's name under "did not answer".
	if len(ambiguous) > 0 {
		return nil, "", "", nil, errors.Join(ambiguous...)
	}
	switch len(hits) {
	case 1:
		return hits[0].server, hits[0].projectID, hits[0].sandbox, hits[0].client, nil
	case 0:
		if len(newer) > 0 {
			msg := fmt.Sprintf("no discobox matches %q on any server this CLI could read", value)
			if len(missed) > 0 {
				msg += "; " + notAnswered(missed)
			}
			return nil, "", "", nil, fmt.Errorf("%s; %w", msg, errors.Join(newer...))
		}
		if len(missed) > 0 {
			return nil, "", "", nil, fmt.Errorf("no discobox matches %q on any server that answered; %s", value, notAnswered(missed))
		}
		return nil, "", "", nil, listedOnNoServer{value: value}
	default:
		names := make([]string, 0, len(hits))
		for _, h := range hits {
			names = append(names, h.server.name)
		}
		return nil, "", "", nil, fmt.Errorf("%q matches a discobox on more than one server (%s); name it by its address, discobox://<server>/<discobox>", value, strings.Join(names, ", "))
	}
}

// listedOnNoServer is findOnEveryServer's answer when every server answered
// and none lists the discobox.
type listedOnNoServer struct{ value string }

func (e listedOnNoServer) Error() string {
	return fmt.Sprintf("no discobox matches %q on any server", e.value)
}

// selectAddressedSandbox resolves a discobox's address: the server it names,
// and the discobox on it. A server reached this way that is neither the
// primary nor registered is registered, once the discobox has been found on
// it (ADR 0116 §6) — so a mistyped address leaves nothing behind.
func (a *App) selectAddressedSandbox(cmd *cobra.Command, address endpoint.SandboxAddress) (*App, string, string, *apiclientgen.Client, error) {
	ctx := cmd.Context()
	if address.Local() {
		// discobox:///<discobox> is the reader's server, which for a command is
		// its primary: that one server, and no search of the others, which is
		// what makes it an address rather than a bare ID (ADR 26-11-03-113 §2).
		// The primary is never registered by being reached.
		address.Server = a.serverURL
	}
	set, err := a.servers()
	if err != nil {
		return nil, "", "", nil, err
	}
	target := &server{name: addressLabel(address.Server), address: address.Server, app: a.forServer(address.Server)}
	key := serverKey(address.Server)
	for _, s := range set {
		if serverKey(s.address) == key {
			target = s
			break
		}
	}
	projectID, sandboxID, client, found, err := target.findSandbox(ctx, address.Sandbox)
	if err != nil {
		return nil, "", "", nil, err
	}
	if !found {
		return nil, "", "", nil, fmt.Errorf("%s has no discobox %q", address.Server, address.Sandbox)
	}
	if !target.primary && !target.registered {
		note := printedNotes(cmd.ErrOrStderr())
		// Registering is the convenience; the discobox is what was asked for,
		// and a config directory that cannot be written is no reason to
		// refuse it.
		if name, added, err := registerServer(ctx, target, client); err != nil {
			note("Could not register %s: %v", address.Server, err)
		} else if added {
			note("Registered server %s at %s; `discobox ls` lists its discoboxes now", name, address.Server)
		}
	}
	return target.app, projectID, sandboxID, client, nil
}

// registerServer adds s to the registered servers under the name it offers,
// made unique among the ones registered already, with the peer ID it gives.
// added is false when the server is registered already — by another command
// first, or under another address carrying the same peer ID.
func registerServer(ctx context.Context, s *server, client *apiclientgen.Client) (name string, added bool, err error) {
	offered := offeredName(ctx, client)
	peerID := s.app.peerID(ctx)
	// What the server had to be asked is asked before the lock: the registry is
	// held only for as long as it takes to read, edit and write it.
	if err := withServerRegistry(func(reg *serverRegistry) (bool, error) {
		if i, ok := reg.byServer(s.address, peerID); ok {
			s.name, s.registered = reg.Servers[i].Name, true
			name, added = s.name, false
			return false, nil
		}
		name = uniqueServerName(*reg, registrationName(offered, s.address))
		s.id = peerID
		reg.Servers = append(reg.Servers, registeredServer{Name: name, Address: s.address, ID: peerID})
		s.name, s.registered = name, true
		added = true
		return true, nil
	}); err != nil {
		return "", false, err
	}
	return name, added, nil
}
