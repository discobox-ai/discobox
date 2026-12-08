package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/discobox-ai/discobox/internal/filelock"
	"github.com/discobox-ai/discobox/pkg/endpoint"
	"github.com/discobox-ai/discobox/pkg/health"
)

// singletonLockName is the lock file inside the data directory. The data
// directory, not the listen endpoint, is the singleton boundary: the database
// is the resource two servers actually corrupt each other over. Endpoint-scoped
// locking would let a second server started with a different
// DISCOBOX_SERVER_LISTEN run against the same database, which is precisely the
// case that produced dueling pool reconcilers.
const singletonLockName = "server.lock"

// singletonWaitInterval is how long to wait between attempts to take the lock
// from an incumbent server.
const singletonWaitInterval = time.Second

// singletonStoppingAllowance bounds the wait for a holder that has said it is
// stopping, with no shutdown handoff known to this server (which keeps
// health.LockWait): Run's HTTP drain (10s), its services' shutdown (30s), the
// providers' close after it, which takes no deadline (a libkrun pool VM's stop
// alone can take a minute), and a margin for the database and listener cleanup
// and a loaded host. A holder still stopping past it is stuck. A variable so a
// test can wait one out.
var singletonStoppingAllowance = 3 * time.Minute

// singletonHold is this process's hold on the data directory's lock and the
// record beside it.
type singletonHold struct {
	mu        sync.Mutex
	lock      *filelock.Lock
	record    string
	endpoints []string
	released  bool
}

// markStopping says, in the holder record, that this server is stopping. Run
// calls it before its listeners close: from then until the lock is released
// the server can no longer answer, and a server starting in that window reads
// the record to tell a holder that is on its way out (wait for it) from one
// that cannot be reached (refuse it). Idempotent, and a no-op once released.
func (h *singletonHold) markStopping() {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.released {
		return
	}
	if err := publishSingleton(h.record, singletonRecord{PID: os.Getpid(), Endpoints: h.endpoints, Stopping: true}); err != nil {
		log.Printf("record that the server is stopping: %v", err)
	}
}

// release removes the record and then unlocks. Idempotent.
func (h *singletonHold) release() {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.released {
		return
	}
	h.released = true
	_ = os.Remove(h.record)
	_ = h.lock.Release()
}

// acquireSingleton blocks until this process is the only server running against
// dataDir, and returns its hold on the lock.
//
// A unix socket bind cannot report EADDRINUSE — endpoint.Listen unlinks the
// path first — so binding the endpoint proves nothing about who else is
// running. Before the listen set defaulted to a unix socket, a duplicate server
// was stopped by the kernel refusing the second TCP bind (see the reclaim loop
// in listenWithReclaim). This restores that guarantee at the resource that
// matters, independent of transport.
//
// During a known shutdown handoff, or while the holder's record says it is
// stopping, this waits for provider cleanup. Otherwise discovery is bounded;
// the lock remains the sole authority to proceed. The wait is logged each
// pass, and handed to waiting (which may be nil) for the process that launched
// this one to show; no timeout displaces an incumbent.
func acquireSingleton(ctx context.Context, dataDir string, endpoints []string, waiting func(phase string)) (*singletonHold, error) {
	if strings.TrimSpace(dataDir) == "" {
		return nil, errors.New("data directory is required to lock the server singleton")
	}
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		return nil, fmt.Errorf("create data directory: %w", err)
	}
	path := filepath.Join(dataDir, singletonLockName)
	record := filepath.Join(dataDir, singletonRecordName)
	started := time.Now()
	handoff := false
	for _, raw := range endpoints {
		if raw != "" && os.Getenv("DISCOBOX_SERVER_HANDOFF") == raw {
			handoff = true
		}
	}
	reason := takeoverShutdownReason("needs data directory " + dataDir)
	var starting health.Status
	// stoppingSince is when the holder was first seen stopping. It is read
	// again on every pass and cleared when the record no longer says so: the
	// lock can change hands between passes, and a record can be one the
	// previous holder left before the new one replaced it.
	var stoppingSince time.Time
	// discovery is when the discovery grace for an unreachable holder began:
	// at start, and again whenever a holder stops saying it is stopping while
	// the lock is still held. That is a new holder that may not have bound
	// yet, or the holder's own release, which removes its record just before
	// it unlocks; neither is a holder long known to be unreachable.
	discovery := started
	for {
		lock, err := filelock.TryAcquire(path)
		if err == nil {
			if err := publishSingleton(record, singletonRecord{PID: os.Getpid(), Endpoints: endpoints}); err != nil {
				_ = lock.Release()
				return nil, err
			}
			return &singletonHold{lock: lock, record: record, endpoints: endpoints}, nil
		}
		if !errors.Is(err, filelock.ErrBusy) {
			return nil, err
		}
		switch {
		case !singletonHolderStopping(record, path):
			if !stoppingSince.IsZero() {
				discovery = time.Now()
			}
			stoppingSince = time.Time{}
		case stoppingSince.IsZero():
			stoppingSince = time.Now()
		}
		// A stopping holder has closed, or is closing, its listeners: there is
		// nothing to probe or ask to leave.
		if stoppingSince.IsZero() {
			starting, handoff = probeSingletonHolder(ctx, endpoints, reason, discovery, starting, handoff)
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		stopping := !stoppingSince.IsZero()
		if !handoff && !starting.Starting() && !stopping && time.Since(discovery) >= 3*time.Second {
			return nil, singletonUnreachable(dataDir, path, endpoints)
		}
		// A known handoff keeps its own, longer allowance: the holder marks
		// itself stopping on every accepted shutdown too.
		if stopping && !handoff && time.Since(stoppingSince) >= singletonStoppingAllowance {
			return nil, fmt.Errorf("%s has been stopping for over %s and still holds %q; it may be stuck: stop it before starting another server", describeSingletonHolder(path), singletonStoppingAllowance, path)
		}
		if time.Since(started) >= health.LockWait {
			if handoff {
				return nil, fmt.Errorf("shutdown handoff waiting for %s to release %q exceeded its allowance", describeSingletonHolder(path), path)
			}
			if stopping {
				return nil, fmt.Errorf("%s was still stopping after this server had waited %s for %q; it may be stuck: stop it before starting another server", describeSingletonHolder(path), health.LockWait, path)
			}
			return nil, fmt.Errorf("server holding %q did not finish starting (last step: %q)", path, starting.Phase)
		}
		phase := singletonWaitPhase(describeSingletonHolder(path), stopping, handoff, starting)
		log.Printf("%s: %q is held", phase, path)
		if waiting != nil {
			waiting(phase)
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(singletonWaitInterval):
		}
	}
}

// probeSingletonHolder asks the holder, on each selected endpoint, how it is
// and to shut down, and returns what that adds to what was already known.
//
// The incumbent is reachable only by endpoint, so a server holding the same
// data directory on a different endpoint cannot be asked to leave — it is only
// waited out. Re-request on every pass: the first request races a server that
// has not finished starting.
func probeSingletonHolder(ctx context.Context, endpoints []string, reason string, discovery time.Time, starting health.Status, handoff bool) (health.Status, bool) {
	probeDeadline := time.Now().Add(2 * time.Second)
	if !handoff && !starting.Starting() && discovery.Add(3*time.Second).Before(probeDeadline) {
		probeDeadline = discovery.Add(3 * time.Second)
	}
	probeCtx, cancel := context.WithDeadline(ctx, probeDeadline)
	defer cancel()
	type observation struct {
		accepted bool
		status   health.Status
	}
	observations := make(chan observation, len(endpoints))
	for _, raw := range endpoints {
		go func() {
			// Observe health first, independently for every selected endpoint. A
			// stalled shutdown must not hide a valid starting/503 response.
			status, ok := singletonStarting(probeCtx, raw)
			if !ok {
				status = health.Status{}
			}
			observations <- observation{accepted: requestEndpointShutdown(probeCtx, raw, reason), status: status}
		}()
	}
	for range endpoints {
		observed := <-observations
		handoff = handoff || observed.accepted
		if observed.status.Starting() {
			starting = observed.status
		}
	}
	return starting, handoff
}

// singletonWaitPhase says what a wait for the lock is waiting on, for the log
// and for the launching CLI's progress line.
func singletonWaitPhase(holder string, stopping, handoff bool, starting health.Status) string {
	switch {
	case stopping:
		return fmt.Sprintf("waiting for %s to finish stopping", holder)
	case handoff:
		return fmt.Sprintf("waiting for %s to finish shutting down", holder)
	case starting.Starting():
		return fmt.Sprintf("waiting for %s to finish starting (last step: %q)", holder, starting.Phase)
	default:
		return fmt.Sprintf("waiting for %s to release the data directory", holder)
	}
}

// singletonHolderStopping reports whether the record says the lock's holder is
// stopping. Only the holder's own record counts: a record left by another
// process (one killed mid-shutdown leaves one behind) must not make a live
// holder look like it is leaving. So it counts only where the lock names a
// running holder (filelock.ReadHolder) and that is the record's pid. The pid
// decides how long a wait lasts, never who takes the lock.
func singletonHolderStopping(record, path string) bool {
	holder, err := readSingletonRecord(record)
	if err != nil || !holder.Stopping || holder.PID <= 0 {
		return false
	}
	locker, known := filelock.ReadHolder(path)
	return known && locker.PID == holder.PID
}

// describeSingletonHolder names the process holding the lock for a log message.
func describeSingletonHolder(path string) string {
	holder, ok := filelock.ReadHolder(path)
	pid := holder.PID
	if !ok {
		if record, err := readSingletonRecord(filepath.Join(filepath.Dir(path), singletonRecordName)); err == nil {
			pid, ok = record.PID, record.PID > 0
		}
		if !ok {
			return "another discobox-server"
		}
	}
	return fmt.Sprintf("another discobox-server (pid %d)", pid)
}

// singletonRecordName is the holder record beside the lock.
const singletonRecordName = "server-holder.json"

// singletonRecord is advisory and never establishes permission to take the lock
// or shut down an endpoint the caller did not select.
type singletonRecord struct {
	PID       int      `json:"pid"`
	Endpoints []string `json:"endpoints"`
	// Stopping is set by the holder before it closes its listeners, so a
	// server starting while it drains waits for it rather than refusing it
	// as unreachable.
	Stopping bool `json:"stopping,omitempty"`
}

func publishSingleton(path string, record singletonRecord) error {
	data, err := json.Marshal(record)
	if err != nil {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(path), ".server-holder-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if _, err = f.Write(data); err != nil {
		_ = f.Close()
		return err
	}
	if err = f.Close(); err != nil {
		return err
	}
	return os.Rename(f.Name(), path)
}

func singletonUnreachable(dataDir, path string, endpoints []string) error {
	holder := describeSingletonHolder(path)
	address := "address unavailable; consult the local server log"
	record, err := readSingletonRecord(filepath.Join(dataDir, singletonRecordName))
	if err == nil && record.PID > 0 {
		locker, known := filelock.ReadHolder(path)
		if !known || locker.PID == record.PID {
			holder = fmt.Sprintf("another discobox-server (pid %d)", record.PID)
			if len(record.Endpoints) > 0 {
				address = fmt.Sprintf("addresses %q; use --server %q to contact the holder", record.Endpoints, record.Endpoints[0])
			}
		}
	}

	return fmt.Errorf("unreachable %s holds %q: %s; attempted %q; stop the holder before starting another server", holder, path, address, endpoints)
}

func singletonStarting(ctx context.Context, raw string) (health.Status, bool) {
	ctx, cancel := context.WithTimeout(ctx, 500*time.Millisecond)
	defer cancel()
	parsed, err := endpoint.Parse(raw)
	if err != nil {
		return health.Status{}, false
	}
	base, client, err := endpoint.HTTPClient(parsed, nil)
	if err != nil {
		return health.Status{}, false
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+health.Path, nil)
	if err != nil {
		return health.Status{}, false
	}
	resp, err := client.Do(req)
	if err != nil {
		return health.Status{}, false
	}
	defer resp.Body.Close()
	var status health.Status
	err = json.NewDecoder(io.LimitReader(resp.Body, 64<<10)).Decode(&status)
	return status, err == nil && (resp.StatusCode == 503 || resp.StatusCode == 200) && status.Starting()
}

func readSingletonRecord(path string) (singletonRecord, error) {
	f, err := os.Open(path)
	if err != nil {
		return singletonRecord{}, err
	}
	defer f.Close()
	var record singletonRecord
	err = json.NewDecoder(io.LimitReader(f, 64<<10)).Decode(&record)
	return record, err
}
