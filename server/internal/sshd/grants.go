package sshd

import (
	"context"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"golang.org/x/crypto/ssh"

	"github.com/discobox-ai/discobox/server/internal/store"
)

// defaultRecheckInterval is how often the grants open connections were
// admitted by are checked again. Deleting a project's key through the API
// asks for a check at once (Recheck); the interval bounds what never passes
// through that path — a line removed from authorized_keys, a project deleted
// with its keys — and a connection that registered just after the check its
// revocation asked for. It is the interval an enrolled iroh peer's requests
// get (ADR 26-12-10-585 §2, ADR 26-12-10-628 §3).
const defaultRecheckInterval = 15 * time.Second

// recheckTimeout bounds one grant's check, so a database that stopped
// answering delays the next round rather than ending it.
const recheckTimeout = 10 * time.Second

// grant is what admitted a connection, as PublicKeyCallback recorded it: a
// file grant by its key's fingerprint, a project grant by its project and
// key ID. It is comparable, so connections admitted by one grant share one
// check.
type grant struct {
	kind        string
	fingerprint string
	projectID   string
	keyID       string
}

// heldConn is one open connection, ended by closing it.
type heldConn struct {
	grant grant
	end   func()
}

type GrantsOptions struct {
	// DataDir holds authorized_keys, the file layer.
	DataDir string
	// Keys is the project layer. Build it on the current-read store, which
	// sees a delete at once, not the read pool, which may lag one.
	Keys *store.Store
	// RecheckInterval overrides defaultRecheckInterval; zero keeps it.
	RecheckInterval time.Duration
}

// Grants keeps the SSH connections the server holds open, by the grant that
// admitted each, and ends a connection once its grant is gone (ADR
// 26-12-10-628). It is a value of its own, built before the services, because
// the SSH keys service that asks it for a re-check is built before the SSH
// server that holds the connections.
type Grants struct {
	dataDir  string
	keys     *store.Store
	interval time.Duration

	mu sync.Mutex
	// held is every open connection, and enforcing whether the goroutine
	// re-checking them runs. It runs only while something is held.
	held      map[*heldConn]struct{}
	enforcing bool
	recheck   chan struct{}
}

func NewGrants(opts GrantsOptions) *Grants {
	interval := opts.RecheckInterval
	if interval <= 0 {
		interval = defaultRecheckInterval
	}
	return &Grants{
		dataDir:  opts.DataDir,
		keys:     opts.Keys,
		interval: interval,
		held:     make(map[*heldConn]struct{}),
		recheck:  make(chan struct{}, 1),
	}
}

// hold registers an open connection admitted by g, which end closes, and
// returns the release the connection calls when it ends.
func (gs *Grants) hold(g grant, end func()) (release func()) {
	conn := &heldConn{grant: g, end: end}
	gs.mu.Lock()
	gs.held[conn] = struct{}{}
	if !gs.enforcing {
		gs.enforcing = true
		go gs.enforce()
	}
	gs.mu.Unlock()
	return func() {
		gs.mu.Lock()
		delete(gs.held, conn)
		gs.mu.Unlock()
	}
}

// Recheck asks for every open connection's grant to be checked again now,
// rather than at the next interval. It does not wait for the check. A caller
// that has just removed a key calls it.
func (gs *Grants) Recheck() {
	select {
	case gs.recheck <- struct{}{}:
	default:
		// A check is already asked for; it reads the keys after this
		// caller changed them.
	}
}

// enforce re-checks the grants of the open connections, on Recheck and every
// interval, and ends each connection whose grant is gone. It returns once
// nothing is held; the next hold starts it again.
func (gs *Grants) enforce() {
	ticker := time.NewTicker(gs.interval)
	defer ticker.Stop()
	for {
		select {
		case <-ticker.C:
		case <-gs.recheck:
		}
		gs.mu.Lock()
		if len(gs.held) == 0 {
			gs.enforcing = false
			gs.mu.Unlock()
			return
		}
		grants := make(map[grant]struct{})
		for conn := range gs.held {
			grants[conn.grant] = struct{}{}
		}
		gs.mu.Unlock()
		gs.recheckGrants(grants)
	}
}

// recheckGrants ends the connections of every grant in grants that is gone.
func (gs *Grants) recheckGrants(grants map[grant]struct{}) {
	// authorized_keys is read at most once per round, whatever the number of
	// file grants.
	fileKeys := sync.OnceValues(func() (map[string]ssh.PublicKey, error) {
		return LoadAuthorizedKeys(gs.dataDir)
	})
	gone := make(map[grant]struct{})
	for g := range grants {
		held, err := gs.stillHeld(g, fileKeys)
		if err != nil {
			slog.Warn("ssh: could not re-check the grant of open connections; ending none", "grant", g.kind, "error", err)
			continue
		}
		if !held {
			gone[g] = struct{}{}
		}
	}
	if len(gone) == 0 {
		return
	}
	var ended []*heldConn
	gs.mu.Lock()
	for conn := range gs.held {
		if _, ok := gone[conn.grant]; ok {
			delete(gs.held, conn)
			ended = append(ended, conn)
		}
	}
	gs.mu.Unlock()
	for _, conn := range ended {
		conn.end()
	}
	if len(ended) > 0 {
		slog.Info("ssh: ended connections whose key was removed", "connections", len(ended))
	}
}

// stillHeld reports whether g still admits. An error is a check that cannot
// answer — authorized_keys unreadable, a store that errors or does not reply
// — and ends nothing: the key's next handshake is refused all the same, and
// tearing down every open session over a blip is not what removing a key
// asked for (ADR 26-12-10-628 §4).
func (gs *Grants) stillHeld(g grant, fileKeys func() (map[string]ssh.PublicKey, error)) (bool, error) {
	switch g.kind {
	case grantFile:
		keys, err := fileKeys()
		if err != nil {
			return false, err
		}
		_, ok := keys[g.fingerprint]
		return ok, nil
	case grantProject:
		ctx, cancel := context.WithTimeout(context.Background(), recheckTimeout)
		defer cancel()
		keys, err := gs.keys.ListSSHKeys(ctx, g.projectID)
		if err != nil {
			return false, err
		}
		for _, k := range keys {
			if k.ID == g.keyID {
				return true, nil
			}
		}
		return false, nil
	default:
		return false, fmt.Errorf("unknown grant %q", g.kind)
	}
}
