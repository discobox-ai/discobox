package discovm

import (
	"archive/tar"
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/base32"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/discobox-ai/vm/pkg/machine"
	"golang.org/x/sync/singleflight"

	"github.com/discobox-ai/discobox/pool-agent/bundle"
	"github.com/discobox-ai/discobox/pool-agent/proxyagent"
	"github.com/discobox-ai/discobox/server/internal/model"
	sandbox "github.com/discobox-ai/discobox/server/internal/sandbox"
	"github.com/discobox-ai/discobox/server/providers/poolruntime"
)

// poolKeyTTL is how long a key issued for a pool lasts. A new one is placed
// by half its life (renewAt), so a reconcile that cannot renew it for days
// leaves the pool working on the old one.
const poolKeyTTL = 7 * 24 * time.Hour

// poolKeys is how a pool's machine authenticates its engine (ADR
// 26-11-11-080 §9, ADR 26-12-23-322), in the first of these ways its driver
// offers with the provider's key: in-machine,
// where the driver gives the machine a credential of its own, and nothing is
// placed; a key the driver issues for the pool, which expires and cannot
// itself issue keys (ADR 26-10-23-551 §4); or else a sentinel shaped as the
// driver's key, which the pool's proxy swaps for the provider's key only where
// the driver declares it sends it. The provider's own key is never
// placed on a pool's machine: a driver that offers none of these has its
// pools blocked.
type poolKeys struct {
	driver machine.Driver
	// inMachineField is the field of the driver's configuration that has
	// its machine authenticate as itself (inMachineField), or empty for a
	// driver that has none. Whether a key lets a machine do so is the
	// driver's Capabilities().InMachine, read after its check (checked).
	inMachineField string
	// check is whether the driver has passed its check, which the copies of
	// this value share.
	check *driverCheck
	// sends are where the driver sends a key of the provider's key's form,
	// under its configuration, on a driver whose pools may hold a sentinel
	// for it: one that issues no keys, or has an in-machine setting a key
	// may not allow (proxyagent.DriverKeySends, which the pool agent holds
	// its sentinel to as well). Empty is no sentinel, and noSends says why.
	sends   []machine.SecretSend
	noSends error
	// providerKey is the provider's own key, what a pool's proxy is handed
	// in a sentinel's place (resolve); never placed on a machine.
	providerKey string
	ttl         time.Duration
	now         func() time.Time
}

func newPoolKeys(driver machine.Driver, cfg settings) poolKeys {
	field, _ := inMachineField(driver.Name())
	k := poolKeys{
		driver:         driver,
		inMachineField: field,
		check:          &driverCheck{},
		providerKey:    cfg.key,
		ttl:            poolKeyTTL,
		now:            time.Now,
	}
	if field != "" || driver.Capabilities().Keys.Mode == machine.KeysNone {
		// A driver that declares no place a proxy could swap its key in
		// has its pools blocked (keyable).
		k.sends, k.noSends = proxyagent.DriverKeySends(driver.Name(), cfg.driverConfig, cfg.key)
	}
	return k
}

// keyWay is how one pool's machine authenticates.
type keyWay int

const (
	// wayInMachine is a machine that authenticates as itself.
	wayInMachine keyWay = iota + 1
	// waySentinel is a machine that holds a sentinel for the provider's key.
	waySentinel
	// wayIssued is a machine that holds a key the driver issued, or, on a
	// driver that issues none and has nowhere to swap its key, a pool that
	// is blocked (keyable, ensure).
	wayIssued
)

// way is how the driver's pools authenticate with the provider's key. On a
// driver with an in-machine setting it is true only after the driver's check
// has passed (checked): before that, the driver answers for a key it has not
// read.
func (k poolKeys) way() keyWay {
	caps := k.driver.Capabilities()
	switch {
	case k.inMachineField != "" && caps.InMachine:
		return wayInMachine
	case caps.Keys.Mode == machine.KeysNone && len(k.sends) > 0:
		return waySentinel
	default:
		return wayIssued
	}
}

// recordedWay is what a pool's record keeps of way (poolRuntimeState.Way): on
// a driver with an in-machine setting, in-machine or sentinel.
func (k poolKeys) recordedWay(way keyWay) string {
	switch {
	case k.inMachineField == "":
		return ""
	case way == wayInMachine:
		return model.PoolHostKeyInMachine
	case way == waySentinel:
		return model.PoolHostKeySentinel
	default:
		return ""
	}
}

// driverCheck is a driver's check having passed. A server keeps one driver per
// provider until the provider's row changes, so one pass stands for its key.
type driverCheck struct {
	passed atomic.Bool
	group  singleflight.Group
}

// checked runs the driver's check if it has not passed one, on a driver with
// an in-machine setting, whose capabilities depend on its key (ADR
// 26-12-23-322 §2). Callers that ask at once share one run.
func (k poolKeys) checked(ctx context.Context) error {
	if k.inMachineField == "" || k.check.passed.Load() {
		return nil
	}
	result := k.check.group.DoChan("", func() (any, error) {
		checkCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), machineLimitCheckTimeout)
		defer cancel()
		err := checkDriver(checkCtx, k.driver, sandbox.ErrPoolNotReachable)
		if err == nil {
			k.check.passed.Store(true)
		}
		return nil, err
	})
	select {
	case r := <-result:
		return r.Err
	case <-ctx.Done():
		return ctx.Err()
	}
}

// settle is how the pool's machine authenticates on this pass, by what its
// record says it was set up with and what its driver, checked, offers (ADR
// 26-12-23-322 §§1, 2, 5). found is whether the machine the record names is
// still there, and removing whether the caller is about to remove it. On an
// error the caller creates, moves and removes nothing: the pool is blocked, or
// only the check could say, and it has not passed.
func (k poolKeys) settle(ctx context.Context, pool *model.Pool, record poolRuntimeState, found, removing bool) (keyWay, error) {
	if k.inMachineField == "" {
		return k.way(), nil
	}
	placed := record.Key != nil && record.Key.Sentinel != ""
	sentinel := placed || (record.Key == nil && record.Way == model.PoolHostKeySentinel)
	inMachine := record.Key != nil && record.Key.InMachine
	// own is a pool set up to call as itself, or keyed by an older server
	// with a key only a member's session issues: any recorded machine that is
	// not a sentinel's, or a record that says in-machine. A machine with
	// nothing placed on it counts too, since a record from before Way was kept
	// says nothing else of it, and a sentinel is recorded from the moment its
	// machine is.
	own := !sentinel && (record.Instance != "" || record.Way == model.PoolHostKeyInMachine)
	if err := k.checked(ctx); err != nil {
		switch {
		case found && own:
			return wayInMachine, nil
		case found && placed && !removing:
			return waySentinel, nil
		}
		return 0, fmt.Errorf("pool %s: how its machine authenticates is not known until the provider's account passes its check: %w", pool.ID, err)
	}
	way := k.way()
	switch {
	case sentinel && way == wayInMachine, own && !found && way != wayInMachine:
		return 0, fmt.Errorf("pool %s is blocked: the %s provider's key is not of the kind the pool was made with: restore a key of that kind, or, to use this one, make a new pool", pool.ID, k.driver.Name())
	case (sentinel || inMachine) && way == wayIssued && k.driver.Capabilities().Keys.Mode == machine.KeysNone:
		// Its key file and record are left as they are.
		return 0, k.blocked(pool, machine.ErrNoKey)
	}
	return way, nil
}

// keyable refuses, before any machine is made for it, a pool whose machine
// no key could ever reach: the driver authenticates no machine in-machine,
// issues no keys at all (machine.KeysNone), and declares no place a sentinel
// could be swapped for its key. Such a machine would be made and billed, then
// blocked at its first key (ensure), and started again at every pass. A
// driver that issues keys but refuses one is found by ensure.
func (k poolKeys) keyable(pool *model.Pool, way keyWay) error {
	if way != wayIssued || k.driver.Capabilities().Keys.Mode != machine.KeysNone {
		return nil
	}
	return k.blocked(pool, machine.ErrNoKey)
}

// blocked is the error of a pool whose machine its driver gives no key: the
// provider's own key is never placed there (ADR 26-11-11-080 §9).
func (k poolKeys) blocked(pool *model.Pool, err error) error {
	return fmt.Errorf("pool %s is blocked: %w", pool.ID, k.noWay(err))
}

// noWay is why no pool's machine can be given a key on this driver, for err.
func (k poolKeys) noWay(err error) error {
	if k.noSends != nil {
		err = fmt.Errorf("%w; %w", err, k.noSends)
	}
	return fmt.Errorf("the %s driver neither authenticates its machines in-machine, nor can issue one a key (%w), nor declares where it sends its key for the pool's proxy to swap a sentinel for it, and the provider's own key is never placed on a pool's machine", k.driver.Name(), err)
}

// poolKeyRecord is how a pool's machine authenticates, as the provider's
// record keeps it: never a secret.
type poolKeyRecord struct {
	// Issued is a key the driver issued for the pool. Neither it nor
	// InMachine is the provider's own key, which an older server placed:
	// it is taken off the machine.
	Issued bool `json:"issued"`
	// InMachine is a machine that authenticates as itself, given nothing.
	InMachine bool `json:"inMachine,omitempty"`
	// Sentinel is the sentinel placed for the driver's key, which the
	// pool's proxy swaps for the provider's key (ADR 26-11-11-080 §9). It
	// is no secret: a stand-in, which the server resolves only for this
	// pool, and only where the driver sends its key.
	Sentinel string `json:"sentinel,omitempty"`
	// ID and Name are the driver's for an issued key.
	ID       string        `json:"id,omitempty"`
	Name     string        `json:"name,omitempty"`
	Scope    machine.Scope `json:"scope,omitempty"`
	IssuedAt time.Time     `json:"issuedAt,omitzero"`
	Expires  time.Time     `json:"expires,omitzero"`
	// Fingerprint names the provider's own key an older server placed.
	Fingerprint string `json:"fingerprint,omitempty"`
}

// renewAt is when an issued key is replaced: half its life.
func (r poolKeyRecord) renewAt() time.Time {
	return r.IssuedAt.Add(r.Expires.Sub(r.IssuedAt) / 2)
}

// keyPrefix is how every key issued for the pool is named, so a provider that
// lost its record of one finds it by name to revoke it. A pool's scope is
// of fixed length, so no pool's prefix is another's.
func keyPrefix(pool *model.Pool) (string, error) {
	scope, err := machinePool(pool.ID)
	if err != nil {
		return "", err
	}
	return scope + "-", nil
}

// ensure gives the pool's machine what its engine authenticates with,
// through guest, and returns the record of it, beside any error: current
// when nothing changed, and nil when it holds nothing.
//
// On a pool that authenticates in-machine nothing is placed. A key an older
// server placed (the provider's own, or one issued) is left where it is, and
// its record with it, for the agent still running on it: retire takes it off
// once the in-machine placement has applied. Until then an issued key is
// still renewed, but a renewal that fails never holds the switch up. With no
// record nothing is known of what the machine holds (a new machine, or a
// record lost), so none is returned, and retire takes off whatever an older
// server may have left.
//
// Otherwise a key still in its first half-life is kept. One past it is
// replaced with a newly issued one, and the old is left to expire rather than
// revoked, so no call in flight meets a revoked key. A renewal that fails in
// any way — not issued, not issuable, not placed — leaves the pool on the key
// it holds while that still works, and is tried again on the next reconcile:
// a pool that works is never failed, and so repaired, over a key it does not
// need yet. A driver that cannot issue at all blocks the pool, saying why,
// and the provider's key an older server placed is taken off.
func (k poolKeys) ensure(ctx context.Context, pool *model.Pool, guest machine.Guest, current *poolKeyRecord, way keyWay) (*poolKeyRecord, error) {
	switch way {
	case wayInMachine:
		if current == nil || current.InMachine || !current.Issued {
			return current, nil
		}
		renewed, err := k.ensureIssued(ctx, pool, guest, current)
		if err != nil {
			slog.WarnContext(ctx, "the issued key of a pool moving to in-machine auth was not renewed", "pool", pool.ID, "key", current.ID, "error", err)
			return current, nil
		}
		return renewed, nil
	case waySentinel:
		return k.ensureSentinel(ctx, pool, guest, current)
	default:
		return k.ensureIssued(ctx, pool, guest, current)
	}
}

// ensureSentinel is ensure on a pool that holds a sentinel for the driver's
// key: one placed is kept, for the pool's life. With none recorded, the
// sentinel the machine's key file already holds is taken as the record (a
// record lost: the running agent keeps the sentinel it registered with its
// proxy); with none there, or the provider's own key an older server placed,
// a new one is placed over it.
func (k poolKeys) ensureSentinel(ctx context.Context, pool *model.Pool, guest machine.Guest, current *poolKeyRecord) (*poolKeyRecord, error) {
	if current != nil && current.Sentinel != "" {
		return current, nil
	}
	if current == nil {
		if held, ok := k.heldSentinel(ctx, guest); ok {
			return &poolKeyRecord{Sentinel: held}, nil
		}
	}
	sentinel, err := k.newSentinel()
	if err != nil {
		return current, err
	}
	data, err := json.Marshal(machine.Key{Driver: k.driver.Name(), Name: proxyagent.EngineSentinelKeyName, Secret: sentinel}) //nolint:gosec // G117: a sentinel, no secret, in the key file the pool's engine reads
	if err != nil {
		return current, err
	}
	if err := poolruntime.PlaceBoxFiles(ctx, guest, poolruntime.BoxFile{Path: bundle.ProvisioningKeyFile, Data: data}); err != nil {
		return current, fmt.Errorf("place pool %s's key sentinel: %w", pool.ID, err)
	}
	return &poolKeyRecord{Sentinel: sentinel}, nil
}

// heldSentinel is the sentinel the machine's key file holds: one this server
// placed, by its name and its exact shape (newSentinel's). Anything else —
// the provider's key an older server placed, a key a person put there — is
// no sentinel, and is replaced, never kept on the disk as one.
func (k poolKeys) heldSentinel(ctx context.Context, guest machine.Guest) (string, bool) {
	data, err := readKeyFile(ctx, guest)
	if err != nil {
		return "", false
	}
	var key machine.Key
	if json.Unmarshal(data, &key) != nil || key.Driver != k.driver.Name() || key.Name != proxyagent.EngineSentinelKeyName || !k.sentinelShaped(key.Secret) {
		return "", false
	}
	return key.Secret, true
}

// sentinelShaped reports whether s is what newSentinel makes: the driver's
// placeholder prefix, or none, then sentinelRandom's characters.
func (k poolKeys) sentinelShaped(s string) bool {
	body := s
	if secret, ok := secretOf(k.driver.Name()); ok {
		if prefix, _, found := strings.Cut(secret.Placeholder, "..."); found && prefix != "" {
			body = strings.TrimPrefix(s, prefix)
		}
	}
	if len(body) != sentinelRandomLen || !k.sentinelFound(s) {
		return false
	}
	for _, r := range body {
		if (r < 'a' || r > 'z') && (r < '2' || r > '7') {
			return false
		}
	}
	return true
}

// sentinelRandomLen is the length of a sentinel's random characters: 20
// random bytes in lower-case base32, unpadded.
const sentinelRandomLen = 32

// readKeyFile is the machine's provisioning key file, as it stands.
func readKeyFile(ctx context.Context, guest machine.Guest) ([]byte, error) {
	archive, err := guest.CopyFrom(ctx, bundle.ProvisioningKeyFile)
	if err != nil {
		return nil, err
	}
	defer archive.Close()
	tr := tar.NewReader(archive)
	if _, err := tr.Next(); err != nil {
		return nil, err
	}
	return io.ReadAll(io.LimitReader(tr, 64<<10))
}

// newSentinel is a sentinel for the driver's key: shaped as one (its
// placeholder's prefix, archil's "key-", then random characters), where that
// shape survives the driver's own rewriting of the key at every place it
// sends it, so the proxy finds it there; or else the random characters
// alone.
func (k poolKeys) newSentinel() (string, error) {
	var raw [20]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", err
	}
	random := strings.ToLower(base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(raw[:]))
	if secret, ok := secretOf(k.driver.Name()); ok {
		if prefix, _, found := strings.Cut(secret.Placeholder, "..."); found && prefix != "" {
			shaped := prefix + random
			if k.sentinelFound(shaped) {
				return shaped, nil
			}
		}
	}
	if !k.sentinelFound(random) {
		return "", fmt.Errorf("the %s driver rewrites its key where it sends it, so no sentinel survives for the pool's proxy to find", k.driver.Name())
	}
	return random, nil
}

// sentinelFound reports whether sentinel stands whole at every place the
// driver sends its key, as the driver puts it there.
func (k poolKeys) sentinelFound(sentinel string) bool {
	for _, send := range k.sends {
		if !strings.Contains(sentAs(send, sentinel), sentinel) {
			return false
		}
	}
	return true
}

// sentAs is a key as the driver puts it at a place it sends it: in a header,
// after its value prefix and less its trimmed prefix; in a JSON field, as it
// is.
func sentAs(send machine.SecretSend, key string) string {
	if send.Header == "" {
		return key
	}
	return send.ValuePrefix + strings.TrimPrefix(key, send.TrimPrefix)
}

// resolve is what a pool's proxy puts in the place of the sentinel its
// machine holds, at a place the driver sends its key to host (ADR
// 26-11-11-080 §9): the provider's key, as the driver would put it there in
// place of the sentinel, so the request the proxy sends is the one the driver
// would send with the key itself. It is answered only for the sentinel the
// pool's record holds, and for a host the driver sends its key to. On a driver
// with an in-machine setting it is answered only once the driver has passed
// its check and says the key lets no machine call as itself, so a key that
// does never reaches a pool machine. A check that fails is an error the proxy
// asks again on, never a refusal (ADR 26-12-23-322 §2).
func (k poolKeys) resolve(ctx context.Context, record *poolKeyRecord, sentinel, host string) (string, error) {
	if len(k.sends) == 0 || (k.inMachineField == "" && k.way() != waySentinel) {
		return "", fmt.Errorf("%w: the %s driver's pools hold no sentinel", sandbox.ErrDriverKeyRefused, k.driver.Name())
	}
	if record == nil || record.Sentinel == "" || subtle.ConstantTimeCompare([]byte(record.Sentinel), []byte(sentinel)) != 1 {
		return "", fmt.Errorf("%w: not the sentinel this pool's machine holds", sandbox.ErrDriverKeyRefused)
	}
	if k.providerKey == "" {
		return "", fmt.Errorf("the %s provider has %w", k.driver.Name(), errNoKey)
	}
	if err := k.checked(ctx); err != nil {
		return "", err
	}
	if k.way() != waySentinel {
		return "", fmt.Errorf("%w: the %s provider's key is not one a pool holds a sentinel for", sandbox.ErrDriverKeyRefused, k.driver.Name())
	}
	host = strings.ToLower(strings.TrimSuffix(host, "."))
	value, found := "", false
	for _, send := range k.sends {
		if !slices.ContainsFunc(send.Hosts, func(hostPort string) bool {
			h, _, err := net.SplitHostPort(hostPort)
			return err == nil && strings.EqualFold(h, host)
		}) {
			continue
		}
		placed, err := inPlaceOf(send, sentinel, k.providerKey)
		if err != nil {
			return "", err
		}
		if found && placed != value {
			return "", fmt.Errorf("the %s driver sends its key to %s in more than one form, and a sentinel has one value", k.driver.Name(), host)
		}
		value, found = placed, true
	}
	if !found {
		return "", fmt.Errorf("%w: the %s driver never sends its key to %s", sandbox.ErrDriverKeyRefused, k.driver.Name(), host)
	}
	return value, nil
}

// inPlaceOf is what replaces sentinel where send carries it so the result is
// key as the driver would send it there: the sentinel stands within the
// driver's form of it (sentAs), and what is around it there must be around
// the key's form too.
func inPlaceOf(send machine.SecretSend, sentinel, key string) (string, error) {
	withSentinel, withKey := sentAs(send, sentinel), sentAs(send, key)
	at := strings.Index(withSentinel, sentinel)
	if at < 0 {
		return "", errors.New("the sentinel does not stand whole where the driver sends its key")
	}
	before, after := withSentinel[:at], withSentinel[at+len(sentinel):]
	if !strings.HasPrefix(withKey, before) || !strings.HasSuffix(withKey, after) || len(withKey) < len(before)+len(after) {
		return "", errors.New("the provider's key does not take the form the driver gives its sentinel")
	}
	return withKey[len(before) : len(withKey)-len(after)], nil
}

// ensureIssued is ensure for a key the driver issues the pool.
func (k poolKeys) ensureIssued(ctx context.Context, pool *model.Pool, guest machine.Guest, current *poolKeyRecord) (*poolKeyRecord, error) {
	now := k.now()
	if current != nil && current.Issued && now.Before(current.renewAt()) {
		return current, nil
	}
	// keep answers a renewal that failed: the key held stays while it works.
	keep := func(err error) (*poolKeyRecord, error) {
		if current != nil && current.Issued && now.Before(current.Expires) {
			slog.WarnContext(ctx, "keeping the pool's provisioning key until it expires: its renewal failed", "pool", pool.ID, "key", current.ID, "expires", current.Expires, "error", err)
			return current, nil
		}
		return current, err
	}
	prefix, err := keyPrefix(pool)
	if err != nil {
		return nil, err
	}
	name := prefix + strconv.FormatInt(now.Unix(), 36)
	issued, err := k.driver.IssueKey(ctx, machine.IssueRequest{Name: name, TTL: k.ttl})
	switch {
	case err == nil:
	case errors.Is(err, machine.ErrCannotIssue) || errors.Is(err, machine.ErrNoKey):
		blocked := k.blocked(pool, err)
		if current != nil && !current.Issued {
			// The provider's key an older server placed leaves the
			// machine, whatever else follows.
			if rerr := removeProvisioningKey(ctx, guest); rerr != nil {
				return current, errors.Join(blocked, fmt.Errorf("remove the provider's key from pool %s's machine: %w", pool.ID, rerr))
			}
			return nil, blocked
		}
		return keep(blocked)
	default:
		return keep(fmt.Errorf("issue pool %s's provisioning key: %w", pool.ID, notReachable(err)))
	}
	record := poolKeyRecord{Issued: true, ID: issued.ID, Name: issued.Name, Scope: issued.Scope, IssuedAt: now, Expires: issued.Expires}
	data, err := json.Marshal(issued) //nolint:gosec // G117: the key file the pool's engine reads, placed root's alone
	if err != nil {
		return nil, err
	}
	if err := poolruntime.PlaceBoxFiles(ctx, guest, poolruntime.BoxFile{Path: bundle.ProvisioningKeyFile, Data: data}); err != nil {
		// A key that never reached the machine is nobody's: take it back.
		if rerr := k.driver.RevokeKey(context.WithoutCancel(ctx), issued); rerr != nil {
			slog.WarnContext(ctx, "an issued key that was not placed is left to expire", "pool", pool.ID, "key", issued.ID, "error", rerr)
		}
		return keep(fmt.Errorf("place pool %s's provisioning key: %w", pool.ID, err))
	}
	k.sweepExpired(ctx, pool, prefix)
	return &record, nil
}

// retire ends the key an older server placed on a pool whose machine now
// authenticates in-machine, and returns the record that says so: called once
// the placement that turns in-machine auth on has applied, so the agent that
// still read the key file ran on it until it was replaced (ADR 26-11-11-080
// §9). The file is taken off the machine, and every key issued for the pool
// is revoked, found by name, so one read from the machine's disk stops
// working now rather than when it expires. With no record, both are done all
// the same: a record lost says nothing of what an older server placed. A step
// that fails keeps the record as it was, and the next reconcile does it again.
func (k poolKeys) retire(ctx context.Context, pool *model.Pool, guest machine.Guest, current *poolKeyRecord, way keyWay) (*poolKeyRecord, error) {
	if way != wayInMachine || (current != nil && current.InMachine) {
		return current, nil
	}
	if err := removeProvisioningKey(ctx, guest); err != nil {
		return current, fmt.Errorf("take any key an older server placed off pool %s's machine: %w", pool.ID, err)
	}
	if err := k.revokeAll(ctx, pool, current); err != nil {
		return current, err
	}
	return &poolKeyRecord{InMachine: true}, nil
}

// removeProvisioningKey takes the provisioning key off a pool's machine.
func removeProvisioningKey(ctx context.Context, guest machine.Guest) error {
	var stderr strings.Builder
	code, err := machine.Run(ctx, guest, machine.ExecRequest{Argv: []string{"rm", "-f", bundle.ProvisioningKeyFile}}, nil, io.Discard, &stderr)
	if err == nil && code != 0 {
		err = fmt.Errorf("rm exited with status %d: %s", code, strings.TrimSpace(stderr.String()))
	}
	return err
}

// sweepExpired revokes the pool's keys that have expired, which work no more,
// so they do not pile up at the driver across renewals. It is best effort.
func (k poolKeys) sweepExpired(ctx context.Context, pool *model.Pool, prefix string) {
	keys, err := k.driver.IssuedKeys(ctx, "")
	if err != nil {
		slog.WarnContext(ctx, "the pool's expired keys were not listed", "pool", pool.ID, "error", err)
		return
	}
	now := k.now()
	for _, key := range keys {
		if strings.HasPrefix(key.Name, prefix) && !key.Expires.IsZero() && !now.Before(key.Expires) {
			if err := k.driver.RevokeKey(ctx, key); err != nil {
				slog.WarnContext(ctx, "the pool's expired key was not revoked", "pool", pool.ID, "key", key.ID, "error", err)
			}
		}
	}
}

// revokeAll revokes every key issued for the pool, found by name, when it is
// deleted or its machine replaced (ADR 26-10-23-551 §4). A driver that issues
// none has none to revoke; nor has a provider whose key the driver will not
// list keys for, unless the pool's record says one was issued, which is then
// an error to retry rather than a key left behind.
func (k poolKeys) revokeAll(ctx context.Context, pool *model.Pool, recorded *poolKeyRecord) error {
	if k.driver.Capabilities().Keys.Mode != machine.KeysIssue {
		return nil
	}
	prefix, err := keyPrefix(pool)
	if err != nil {
		return err
	}
	keys, err := k.driver.IssuedKeys(ctx, "")
	if err != nil {
		refused := errors.Is(err, machine.ErrUnauthorized) || errors.Is(err, machine.ErrCannotIssue) || errors.Is(err, machine.ErrNoKey)
		if refused && (recorded == nil || !recorded.Issued) {
			return nil
		}
		return fmt.Errorf("list pool %s's keys to revoke them: %w", pool.ID, notReachable(err))
	}
	var errs []error
	for _, key := range keys {
		if strings.HasPrefix(key.Name, prefix) {
			if err := k.driver.RevokeKey(ctx, key); err != nil {
				errs = append(errs, fmt.Errorf("revoke pool %s's key %s: %w", pool.ID, key.ID, notReachable(err)))
			}
		}
	}
	return errors.Join(errs...)
}

// hostCredential is what the pool shows of the key its machine holds (ADR
// 26-10-23-551 §4), and the driver's own token beside it: a machine that is
// not isolated keeps what isolation strips, and the pool's machine is not.
func (k poolKeys) hostCredential(record *poolKeyRecord) *model.PoolHostCredential {
	credential := &model.PoolHostCredential{MachineToken: k.driver.Capabilities().Bare == machine.BareStrip}
	if record != nil {
		credential.Key, credential.Scope, credential.KeyID = model.PoolHostKeyProvider, string(record.Scope), record.ID
		if record.InMachine {
			credential.Key = model.PoolHostKeyInMachine
		}
		if record.Sentinel != "" {
			credential.Key = model.PoolHostKeySentinel
		}
		if record.Issued {
			credential.Key = model.PoolHostKeyIssued
			if !record.Expires.IsZero() {
				expires := record.Expires
				credential.ExpiresAt = &expires
			}
		}
	}
	if *credential == (model.PoolHostCredential{}) {
		return nil
	}
	return credential
}
