package secrets

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/discobox-ai/discobox/server/internal/apperrors"
	"github.com/discobox-ai/discobox/server/internal/model"
)

// This file is renewal for the one type that holds a short-lived token: an
// OAuth access token renewed by its refresh token (ADR 0011), kept in
// SecretValue.Token with its expiry in AccessTokenExpiresAt. It decides when
// to renew, keeps to one renewal at a time, stores the renewed value, and
// says what a forced renewal settled. The request itself is oauth.go's.

// tokenRenewSkew is how far ahead of the token's expiry a resolve will
// proactively renew it, so an outbound request never carries a token that
// expires mid-flight. It matches Claude Code's own ~5-minute proactive window.
const tokenRenewSkew = 5 * time.Minute

// tokenRenewTimeout bounds a single upstream renewal.
const tokenRenewTimeout = 30 * time.Second

// renewalLeasePrefix names the lease a server holds while it renews a secret,
// so the servers sharing the database spend a rotating refresh token once
// between them, as renewing does within one.
const renewalLeasePrefix = "secret-renewal/"

// renewalLeaseWait bounds the wait for another server's renewal: the most its
// holder takes (the read before the refresh, the refresh, and the write after),
// and a little more.
const renewalLeaseWait = renewStoreTimeout + tokenRenewTimeout + renewStoreTimeout + 5*time.Second

// renewStoreTimeout bounds each of a renewal's store steps: the read before
// the refresh, and the write of what it renewed after. The write has a bound
// of its own, so a refresh that took its whole tokenRenewTimeout still has the
// time to keep the pair it rotated.
const renewStoreTimeout = 10 * time.Second

// errRenewalRefused marks a token endpoint refusing to renew a credential — a
// 4xx answer, `invalid_grant` above all — as opposed to being unreachable or
// erroring. Only the refusal says anything about the credential, and only the
// refusal is worth a person's time (ADR 0132 §3).
var errRenewalRefused = errors.New("token renewal refused")

// errRenewalLeaseLost marks a renewal not attempted because this server lost
// the secret's renewal lease while it read the secret: another server may be
// renewing it.
var errRenewalLeaseLost = errors.New("token renewal lease lost to another server")

// errRenewalBackingOff marks a renewal not attempted because the last renewal
// of the same value got no verdict and its backoff has not passed. Like the
// failure that started the backoff, it says nothing about the credential.
var errRenewalBackingOff = errors.New("token renewal backing off after a renewal that got no answer")

// The backoff after a renewal that got no verdict (ADR 26-12-01-840 §2): it
// starts at renewalBackoffFloor and doubles with each further failure of the
// same value, unless the endpoint said how long to wait, and never runs past
// renewalBackoffMax. The cap stays under rejectionRefreshCooldown, so a
// rejection report is never held off longer than it holds itself off, and an
// endpoint asking for an hour does not keep every box waiting an hour.
const (
	renewalBackoffFloor = 5 * time.Second
	renewalBackoffMax   = 5 * time.Minute
)

// unansweredRenewal is a token endpoint answering without a verdict on the
// credential (a 429, a 5xx), with what it said and how long it asked to be
// left alone, if it did.
type unansweredRenewal struct {
	err        error
	status     string
	retryAfter time.Duration
}

func (u unansweredRenewal) Error() string { return u.err.Error() }
func (u unansweredRenewal) Unwrap() error { return u.err }

// refusedRenewal is a token endpoint refusing a refresh: its status, and the
// OAuth error it named (RFC 6749 §5.2) when its body is one. It is
// errRenewalRefused.
type refusedRenewal struct {
	err         error
	status      string
	code        string
	description string
}

func (r refusedRenewal) Error() string { return r.err.Error() }
func (r refusedRenewal) Unwrap() error { return r.err }

func newRefusedRenewal(status string, body []byte) refusedRenewal {
	var answer struct {
		Error            string `json:"error"`
		ErrorDescription string `json:"error_description"`
	}
	_ = json.Unmarshal(body, &answer)
	return refusedRenewal{
		err:         fmt.Errorf("%w: %s", errRenewalRefused, upstreamAnswer(status, body)),
		status:      status,
		code:        truncated(answer.Error),
		description: truncated(answer.ErrorDescription),
	}
}

// unheardRenewal is a refresh sent whole whose answer was never read, or read
// and unusable: a timeout, a caller gone, a connection dropped, a 2xx that is
// not a token. Whether the endpoint spent the refresh token is unknown, and
// if it did, the pair it handed back is lost and the row holds a spent one.
type unheardRenewal struct{ err error }

func (u unheardRenewal) Error() string { return u.err.Error() }
func (u unheardRenewal) Unwrap() error { return u.err }

// retryAfter reads a Retry-After header, seconds or an HTTP date, as a wait
// from now. Anything unreadable, or already past, is no wait. It is clamped at
// renewalBackoffMax, which is all the backoff would wait anyway, and a number
// of seconds too large to read is the longest wait, not none.
func retryAfter(header string, now time.Time) time.Duration {
	header = strings.TrimSpace(header)
	if header == "" {
		return 0
	}
	var wait time.Duration
	if secs, err := strconv.ParseUint(header, 10, 64); err == nil || errors.Is(err, strconv.ErrRange) {
		if err != nil || secs > uint64(renewalBackoffMax/time.Second) {
			return renewalBackoffMax
		}
		wait = time.Duration(secs) * time.Second
	} else if at, err := http.ParseTime(header); err == nil {
		wait = at.Sub(now)
	}
	return max(0, min(wait, renewalBackoffMax))
}

// errStopped marks a renewal not started because the service is stopping
// (Stop). It says nothing about the credential.
var errStopped = errors.New("token renewal not started: the server is stopping")

// errValueReplaced marks a forced renewal finding that the value it was forced
// for has been replaced since: there is nothing to renew for that refusal.
var errValueReplaced = errors.New("secret value replaced since it was refused")

// tokenHTTPClient is the client OAuth refreshes are made with.
//
// It follows no redirect. A 307 or 308 re-sends the body, and with it the
// refresh token, to whatever the Location names — another host, or plain
// http — past every check made on the URL the secret holds. A token endpoint
// that redirects is answered as the error it is.
var tokenHTTPClient = newTokenHTTPClient(nil)

// newTokenHTTPClient is that client over transport; nil is the default one.
func newTokenHTTPClient(transport http.RoundTripper) *http.Client {
	return &http.Client{
		Transport:     transport,
		Timeout:       tokenRenewTimeout,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

// refusedStatus reports whether a token endpoint's answer is a verdict on the
// credential: a 4xx, but not 429, which is the endpoint asking to be called
// less often and says nothing about what was sent.
func refusedStatus(status int) bool {
	return status >= 400 && status < 500 && status != http.StatusTooManyRequests
}

// upstreamAnswer is what an endpoint said, for an error a person reads: its
// status and the start of its body. The start, because the body is whatever
// the endpoint chose to send, and the error reaches whoever stored the secret.
func upstreamAnswer(status string, body []byte) string {
	return status + ": " + truncated(string(body))
}

// truncated is the start of text an endpoint chose to send, trimmed.
func truncated(text string) string {
	const most = 256
	text = strings.TrimSpace(text)
	if len(text) > most {
		text = text[:most] + "…"
	}
	return text
}

// renews reports whether a secret of this type holds a token the server
// renews.
func renews(secretType string) bool {
	return secretType == model.SecretTypeOAuth
}

// canRenew reports whether a value carries what its type needs to renew.
func canRenew(secretType string, val *model.SecretValue) bool {
	return secretType == model.SecretTypeOAuth && oauthRenewable(val)
}

// tokenExpiry returns the token's expiry, or the zero time when unknown.
func tokenExpiry(val *model.SecretValue) time.Time {
	if val == nil || val.AccessTokenExpiresAt == 0 {
		return time.Time{}
	}
	return time.UnixMilli(val.AccessTokenExpiresAt).UTC()
}

// needsRenewal reports whether the token is missing, of unknown expiry, or
// within the skew window of expiring — for a value that can be renewed at all.
func needsRenewal(secretType string, val *model.SecretValue, now time.Time) bool {
	if val == nil || strings.TrimSpace(val.Token) == "" {
		return true
	}
	if !canRenew(secretType, val) {
		// Nothing to renew with; serve what we have and let use-time
		// verification (a 401 upstream) be the authority on whether it still
		// works.
		return false
	}
	expiry := tokenExpiry(val)
	if expiry.IsZero() {
		return true
	}
	return !now.Before(expiry.Add(-tokenRenewSkew))
}

// ensureFresh returns a SecretValue whose token is good for at least the skew
// window, renewing it in place when needed. It is the single writer of a
// renewed credential: a per-secret singleflight collapses concurrent resolves
// onto one upstream renewal, and the persisted write is guarded by the row's
// updated_at so a renewal in another process cannot be clobbered.
//
// When the renewal fails and a token is on hand, that token is served and the
// upstream is left to decide whether it still works (ADR 0011 §4), with one
// exception: a token already past its stated expiry, whose renewal got no
// verdict, is certain to be refused, and a harness reads that refusal as a dead
// login. That resolve answers 503 instead, which the pool holds and answers as
// transient, so the box retries rather than asking a person to sign in again
// (ADR 26-12-01-840 §1). A refused renewal still serves the token: a person
// does have to sign in then, and the upstream's 401 is what says so. Having no
// token at all fails the resolve.
//
// sandboxID is the box whose resolve this is, for the renewal's log line.
func (s *Service) ensureFresh(ctx context.Context, secret *model.Secret, val *model.SecretValue, sandboxID string) (*model.SecretValue, error) {
	now := time.Now().UTC()
	if !renews(secret.Type) || !needsRenewal(secret.Type, val, now) {
		return val, nil
	}
	fresh, _, err := s.renew(ctx, secret, renewalAsk{sandboxID: sandboxID})
	if err != nil {
		if val == nil || strings.TrimSpace(val.Token) == "" {
			return nil, err
		}
		if !errors.Is(err, errRenewalRefused) && tokenExpired(val, now) {
			return nil, apperrors.StatusError{
				Status:  http.StatusServiceUnavailable,
				Message: "the secret's OAuth access token has expired and could not be renewed yet; try again shortly",
				Cause:   err,
			}
		}
		return val, nil
	}
	return fresh, nil
}

// renewalAsk is what asked for a renewal: the box it was asked for, when
// known, and refused, the value generation an upstream refused when a
// rejection asked.
type renewalAsk struct {
	sandboxID string
	refused   string
}

// trigger names why the renewal was asked for, for its log line: a resolve
// finding the token due (missing, of unknown expiry, expired, or inside the
// skew window: needsRenewal), or an upstream refusing it.
func (a renewalAsk) trigger() string {
	if a.refused != "" {
		return "rejected"
	}
	return "expiring"
}

// renew runs one renewal of the secret through its singleflight and waits for
// it until ctx ends. The shared result reports whether another caller
// also waited for the same renewal.
//
// The renewal itself runs on a context detached from every caller's
// (context.WithoutCancel), bounded by its own timeouts instead: an OAuth
// refresh token rotates on use, so a refresh the endpoint processed whose
// answer we did not read is a spent refresh token we keep, and presenting it
// again can have the session revoked (#2006). A caller that goes away stops
// waiting; the renewal carries on and stores the pair it rotated, for the next
// resolve to use. It is the service's work, not the caller's: Stop waits for
// it.
func (s *Service) renew(ctx context.Context, secret *model.Secret, ask renewalAsk) (*model.SecretValue, bool, error) {
	ch := s.renewing.DoChan(secret.ID, func() (any, error) {
		if !s.startWork() {
			return nil, errStopped
		}
		defer s.work.Done()
		// Another server renewing the same secret holds its lease; this one
		// waits for it, then re-reads, and finds the value it stored.
		// The wait is bounded; the lease is held, and renewed, until
		// released.
		leaseCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), renewalLeaseWait)
		lease, err := s.members.Acquire(leaseCtx, renewalLeasePrefix+secret.ID)
		cancel()
		if err != nil {
			return nil, fmt.Errorf("wait for another server's renewal of the secret: %w", err)
		}
		defer lease.Release()
		return s.renewLocked(ctx, secret.ProjectID, secret.ID, ask, lease.Lost())
	})
	select {
	case <-ctx.Done():
		return nil, false, ctx.Err()
	case res := <-ch:
		if res.Err != nil {
			return nil, res.Shared, res.Err
		}
		renewed, ok := res.Val.(*model.SecretValue)
		if !ok || renewed == nil {
			return nil, res.Shared, fmt.Errorf("token renewal returned unexpected value %T", res.Val)
		}
		return renewed, res.Shared, nil
	}
}

// startWork counts a renewal as the service's work for Stop to wait for, and
// reports false, counting nothing, once Stop has begun.
func (s *Service) startWork() bool {
	s.lifeMu.Lock()
	defer s.lifeMu.Unlock()
	if s.stopped {
		return false
	}
	s.work.Add(1)
	return true
}

// Stop refuses every renewal not yet started and waits until those running
// have returned, or ctx ends. It does not cancel them: a refresh already sent
// may have spent the refresh token stored, and only letting it finish stores
// the pair that replaced it. Each is bounded by its own timeouts.
func (s *Service) Stop(ctx context.Context) error {
	s.lifeMu.Lock()
	s.stopped = true
	s.lifeMu.Unlock()
	done := make(chan struct{})
	go func() {
		s.work.Wait()
		close(done)
	}()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		slog.WarnContext(ctx, "stopped before an OAuth token renewal finished; a refresh token it spent may not be stored")
		return fmt.Errorf("stop secret service: %w", ctx.Err())
	}
}

// renewLocked re-reads the secret under the singleflight, re-checks freshness
// (a concurrent process may have just renewed it), performs the upstream
// renewal, and persists the renewed credential with an updated_at guard. On a
// guard conflict it re-reads and returns the winner's value rather than
// renewing again: an OAuth refresh token it holds is already spent.
// Every upstream refresh it makes logs one line saying how it ended
// (logRenewal).
// ask.refused, when set, is the value generation an upstream has just refused, and
// forces the renewal past the freshness check: a credential the upstream has
// just refused is stale whatever its stated expiry says, which is the whole of
// what a 401 tells us that a clock cannot (ADR 0132 §3). A value replaced since
// is not the one refused and is not renewed for it (errValueReplaced): its
// refresh token would be spent on a refusal it never drew, and the renewal
// remembered against the wrong value (ADR 26-11-11-539 §2).
//
// The caller's context supplies values and its cancellation is used for logs.
// Each renewal step has its own timeout.
//
// lost closes when this server no longer holds the secret's renewal lease.
// The refresh token is presented only while it is held: past that, another
// server may be presenting it. A refresh already sent carries on, since
// abandoning it would spend the token without keeping what it returned.
func (s *Service) renewLocked(caller context.Context, projectID, secretID string, ask renewalAsk, lost <-chan struct{}) (*model.SecretValue, error) {
	ctx := context.WithoutCancel(caller)
	secret, val, err := s.readForRenewal(ctx, projectID, secretID, ask.refused)
	if err != nil {
		return nil, err
	}
	force := ask.refused != ""
	if val == nil {
		return nil, fmt.Errorf("%s secret %s has no value", secret.Type, secretID)
	}
	if !force && !needsRenewal(secret.Type, val, time.Now().UTC()) {
		// Someone renewed while we waited for the lock.
		return val, nil
	}
	if !canRenew(secret.Type, val) {
		return val, nil
	}
	generation := secret.ValueGeneration()
	if s.backingOff(secretID, generation, time.Now()) {
		// Not logged: a rate-limited endpoint would otherwise log once per
		// request from every box. The failure that started it was.
		return nil, errRenewalBackingOff
	}

	select {
	case <-lost:
		return nil, errRenewalLeaseLost
	default:
	}

	attempt := renewalAttempt{secret: *secret, val: val, ask: ask, started: time.Now()}
	refreshCtx, cancelRefresh := context.WithTimeout(ctx, tokenRenewTimeout)
	// A token address a person set is dialed only as far as the server
	// reaches on a person's word (ADR 26-12-14-049 §5).
	client := tokenHTTPClient
	if secret.PersonSet {
		client = s.personTokens
	}
	renewed, err := refreshOAuthToken(refreshCtx, client, val)
	cancelRefresh()
	attempt.took = time.Since(attempt.started)
	if err != nil {
		attempt.err = err
		attempt.backoff = s.renewalFailed(secret, err)
		logRenewal(ctx, attempt, caller.Err() != nil)
		return nil, err
	}
	s.clearBackoff(secretID)
	attempt.renewed = renewed

	winner, err := s.storeRenewal(ctx, secret, renewed)
	attempt.after, attempt.storeErr = secret, err
	if winner != nil {
		attempt.after, attempt.lost = winner.secret, true
	}
	logRenewal(ctx, attempt, caller.Err() != nil)
	switch {
	case err != nil:
		return nil, err
	case winner != nil:
		return winner.val, nil
	}
	return renewed, nil
}

// renewalWinner is the row and value a renewal in another process stored
// first, which the one that lost the guard returns in place of its own.
type renewalWinner struct {
	secret *model.Secret
	val    *model.SecretValue
}

// storeRenewal writes a renewed value behind the revision guard, updating
// secret to the row written. Another process renewing first wins: its row and
// value come back, and this renewal's pair is dropped.
func (s *Service) storeRenewal(ctx context.Context, secret *model.Secret, renewed *model.SecretValue) (*renewalWinner, error) {
	// The endpoint has rotated the pair: the refresh token stored now is
	// spent, so this write is what keeps the credential alive, and it gets a
	// bound of its own rather than what the refresh left over.
	storeCtx, cancelStore := context.WithTimeout(ctx, renewStoreTimeout)
	defer cancelStore()
	prevRevision := secret.Revision
	//nolint:gosec // Secret values are marshaled before store encryption.
	valueBytes, err := json.Marshal(renewed)
	if err != nil {
		return nil, err
	}
	secret.EncryptedValue = valueBytes
	err = s.store.UpdateSecretValueIfUnchanged(storeCtx, secret, prevRevision)
	if err == nil || !isGenerationConflict(err) {
		return nil, err
	}
	// Another process renewed first; its value is authoritative.
	fresh, winner, err := s.readForRenewal(ctx, secret.ProjectID, secret.ID, "")
	if err != nil {
		return nil, err
	}
	return &renewalWinner{secret: fresh, val: winner}, nil
}

// readForRenewal reads a secret and opens its value, bounded by
// renewStoreTimeout.
func (s *Service) readForRenewal(ctx context.Context, projectID, secretID, refused string) (*model.Secret, *model.SecretValue, error) {
	ctx, cancel := context.WithTimeout(ctx, renewStoreTimeout)
	defer cancel()
	// From the primary: another server may have just stored the renewal
	// whose lease this one waited for, and a replica behind it would have
	// this one spend the refresh token it replaced.
	secret, err := s.store.WithPrimaryRead().GetSecret(ctx, projectID, secretID)
	if err != nil {
		return nil, nil, err
	}
	if refused != "" && secret.ValueGeneration() != refused {
		return nil, nil, errValueReplaced
	}
	val, err := s.store.OpenSecretValue(ctx, secret)
	if err != nil {
		return nil, nil, fmt.Errorf("decrypt secret: %w", err)
	}
	return secret, val, nil
}

// tokenExpired reports whether the token's stated expiry has passed. A token
// of unknown expiry has not.
func tokenExpired(val *model.SecretValue, now time.Time) bool {
	expiry := tokenExpiry(val)
	return !expiry.IsZero() && !now.Before(expiry)
}

// renewalBackoff is the backoff a secret's value is under after a renewal of
// it got no verdict: no renewal of it is attempted before until. step is the
// wait the last failure set when the endpoint named none, which the next one
// doubles.
type renewalBackoff struct {
	generation string
	until      time.Time
	step       time.Duration
}

// backingOff reports whether a renewal of this value must wait.
//
// The backoff is kept in memory, per process, for the same reason
// renewedRecently is: a restart forgets it and costs one renewal. It is per
// value: a value a person replaced since is renewed straight away.
func (s *Service) backingOff(secretID, generation string, now time.Time) bool {
	s.renewalsMu.Lock()
	defer s.renewalsMu.Unlock()
	b, ok := s.backoffs[secretID]
	return ok && b.generation == generation && now.Before(b.until)
}

// backOff starts or extends the backoff of a value whose renewal got no
// verdict, and returns how long it runs.
func (s *Service) backOff(secretID, generation string, retryAfter time.Duration, now time.Time) time.Duration {
	s.renewalsMu.Lock()
	defer s.renewalsMu.Unlock()
	if s.backoffs == nil {
		s.backoffs = map[string]renewalBackoff{}
	}
	step := renewalBackoffFloor
	if prev, ok := s.backoffs[secretID]; ok && prev.generation == generation {
		step = min(prev.step*2, renewalBackoffMax)
	}
	wait := step
	if retryAfter > 0 {
		wait = min(retryAfter, renewalBackoffMax)
	}
	s.backoffs[secretID] = renewalBackoff{generation: generation, until: now.Add(wait), step: step}
	return wait
}

// clearBackoff ends a secret's backoff once a renewal of it succeeds. Nothing
// else sweeps the set; it is bounded by the project's secrets, as renewals is.
func (s *Service) clearBackoff(secretID string) {
	s.renewalsMu.Lock()
	defer s.renewalsMu.Unlock()
	delete(s.backoffs, secretID)
}

// renewalFailed backs the secret off after a renewal the token endpoint did
// not grant, when the failure was no verdict on the credential (ADR
// 26-12-01-840 §2), and returns how long; zero when it does not. A refusal
// starts none: it is a verdict, and what follows it is the rejection's to
// decide (ADR 0132).
//
// Caller cancellation does not reach the detached renewal.
func (s *Service) renewalFailed(secret *model.Secret, err error) time.Duration {
	if errors.Is(err, errRenewalRefused) {
		return 0
	}
	var unanswered unansweredRenewal
	errors.As(err, &unanswered)
	return s.backOff(secret.ID, secret.ValueGeneration(), unanswered.retryAfter, time.Now())
}

// renewalAttempt is one upstream refresh, as its log line tells it.
type renewalAttempt struct {
	secret  model.Secret // the row as read before the refresh
	val     *model.SecretValue
	ask     renewalAsk
	started time.Time
	took    time.Duration
	// err is the refresh's failure, and backoff what it started.
	err     error
	backoff time.Duration
	// renewed is the value a granted refresh returned; after is the row
	// standing once it was stored, or lost to a renewal stored first, and
	// storeErr a failure to store it. lost is a renewal stored first by
	// another process, for which this one's pair was dropped.
	renewed  *model.SecretValue
	after    *model.Secret
	storeErr error
	lost     bool
}

// The outcomes of a refresh, as its log line names them (#2007).
const (
	// renewalOutcomeRotated: the endpoint granted the refresh.
	renewalOutcomeRotated = "rotated"
	// renewalOutcomeRefused: the endpoint refused it, a verdict on the
	// credential.
	renewalOutcomeRefused = "refused"
	// renewalOutcomeNoVerdict: the endpoint answered without judging the
	// credential (a 429, a 5xx), or the request never reached it whole.
	renewalOutcomeNoVerdict = "no-verdict"
	// renewalOutcomeUnknown: the request reached the endpoint and no usable
	// answer came back, so the refresh token may be spent and its successor
	// lost.
	renewalOutcomeUnknown = "unknown"
)

// logRenewal logs one line for one upstream refresh, whatever its outcome:
// what asked for it, for which box, the row's revision and value generation
// before and after, how long it took, and how it ended. It never carries a
// token. A stored pair is INFO, a failed write is ERROR, and other outcomes
// are WARN.
func logRenewal(ctx context.Context, a renewalAttempt, callerGone bool) {
	attrs := []any{
		"projectId", a.secret.ProjectID,
		"secretId", a.secret.ID,
		"secretName", a.secret.Name,
		"tokenHost", tokenHost(a.val.TokenURL),
		"trigger", a.ask.trigger(),
		"generationBefore", a.secret.ValueGeneration(),
		"revisionBefore", a.secret.Revision,
		"accessTokenExpiresAtBefore", tokenExpiry(a.val),
		"durationMs", a.took.Milliseconds(),
	}
	if a.ask.sandboxID != "" {
		attrs = append(attrs, "sandboxId", a.ask.sandboxID)
	}
	level := slog.LevelWarn
	var (
		refused refusedRenewal
		unheard unheardRenewal
		outcome string
	)
	switch {
	case a.err == nil:
		outcome = renewalOutcomeRotated
		attrs = append(attrs,
			"refreshTokenRotated", a.renewed.RefreshToken != a.val.RefreshToken,
			"accessTokenExpiresAt", tokenExpiry(a.renewed),
			"generationAfter", a.after.ValueGeneration(),
			"revisionAfter", a.after.Revision)
		switch {
		case a.storeErr != nil:
			// Granted and not kept: the pair it carried is lost, and the
			// refresh token the row still holds is spent.
			level = slog.LevelError
			attrs = append(attrs, "stored", false, "error", a.storeErr, "callerGone", callerGone)
		case a.lost:
			// Another process stored its renewal first, and this pair is
			// dropped for it: if both spent the same refresh token, the one
			// kept may be the one the endpoint has since revoked.
			attrs = append(attrs, "stored", false, "lostToConcurrentRenewal", true)
		default:
			attrs = append(attrs, "stored", true)
			level = slog.LevelInfo
		}
	case errors.As(a.err, &refused):
		outcome = renewalOutcomeRefused
		attrs = append(attrs, "status", refused.status)
		if refused.code != "" {
			attrs = append(attrs, "upstreamError", refused.code, "upstreamErrorDescription", refused.description)
		} else {
			attrs = append(attrs, "error", withoutURL(a.err))
		}
	case errors.As(a.err, &unheard):
		outcome = renewalOutcomeUnknown
		attrs = append(attrs, "error", withoutURL(a.err), "callerGone", callerGone)
	default:
		outcome = renewalOutcomeNoVerdict
		var unanswered unansweredRenewal
		if errors.As(a.err, &unanswered) {
			attrs = append(attrs, "status", unanswered.status, "retryAfter", unanswered.retryAfter)
		}
		attrs = append(attrs, "error", withoutURL(a.err), "callerGone", callerGone)
	}
	if a.backoff > 0 {
		attrs = append(attrs, "backoff", a.backoff)
	}
	attrs = append([]any{"outcome", outcome}, attrs...)
	slog.Log(ctx, level, "OAuth token renewal", attrs...)
}

// withoutURL is a renewal error for a log line. A request that got no answer
// fails with a *url.Error, whose message is the whole token URL, query
// included; tokenHost is what the line says of where it went.
func withoutURL(err error) error {
	var urlErr *url.Error
	if errors.As(err, &urlErr) {
		return fmt.Errorf("%s token endpoint: %w", urlErr.Op, urlErr.Err)
	}
	return err
}

// tokenHost is the host a token URL names, for a log line: the URL itself
// may carry a query nobody asked to have logged.
func tokenHost(tokenURL string) string {
	u, err := url.Parse(strings.TrimSpace(tokenURL))
	if err != nil {
		return ""
	}
	return u.Host
}

// tokenResolutionExpiry caps the binding expiry the proxy caches against by the
// token's own expiry, so the proxy re-resolves — and thus triggers the next
// renewal — right as the token ages out, without the binding itself needing to
// expire. With the token's expiry unknown, the binding's own bound stands.
func tokenResolutionExpiry(bindingExpiry *time.Time, val *model.SecretValue) *time.Time {
	expiry := tokenExpiry(val)
	if expiry.IsZero() {
		return bindingExpiry
	}
	if bindingExpiry == nil || expiry.Before(*bindingExpiry) {
		return &expiry
	}
	return bindingExpiry
}

// renewal is what a forced renewal settled. Four of the five are answers; the
// fifth is the honest absence of one, and keeping it distinct is what stops a
// credential being condemned for something that was never about it.
type renewal int

const (
	// renewalRotated: a different credential came back. There is something new
	// to try, and nothing to record yet.
	renewalRotated renewal = iota
	// renewalUnchanged: the endpoint answered and handed back the token that
	// was just refused. Nothing renewed, whatever it said.
	renewalUnchanged
	// renewalRefused: the endpoint refused to renew — an OAuth refresh token
	// spent, revoked, or belonging to a session somebody ended elsewhere. This is the one that needs a person.
	renewalRefused
	// renewalImpossible: there is nothing to renew with.
	renewalImpossible
	// renewalUnavailable: the renewal could not be attempted or could not be
	// judged — the endpoint was unreachable or erroring, the value could not be
	// decrypted, or this call joined a renewal that was not forced. Nothing is
	// known about the credential, so nothing is recorded about it.
	renewalUnavailable
)

// forceRenew renews a credential an upstream refused, whatever its token's
// stated expiry says, and reports what that settled.
//
// It is the recoverable half of a rejection. A token can die before its expiry
// — a sign-out somewhere else, a plan change, a rotation performed by something
// that is not this control plane — and the credential behind it is perfectly
// good; asking a person to sign in again for that is asking them to redo work
// the renewal can do. So the renewal is tried first, and only what it cannot
// fix is recorded.
//
// What it will not do is turn its own bad day into a verdict about somebody's
// credential. A token endpoint that is unreachable or answering 500s says
// nothing about whether what is stored is still good, and recording "renewal
// refused" for it would ask a person to redo work they do not need to — and
// then suppress the retry that would have worked.
//
// sandboxID is the box whose report this is, for the renewal's log line.
func (s *Service) forceRenew(ctx context.Context, secret *model.Secret, sandboxID string) renewal {
	if !renews(secret.Type) {
		return renewalImpossible
	}
	before, err := s.store.OpenSecretValue(ctx, secret)
	if err != nil {
		// The stored value cannot be read. That is this side's problem, not a
		// statement about the credential.
		return renewalUnavailable
	}
	if !canRenew(secret.Type, before) {
		return renewalImpossible
	}
	// Through the same singleflight as every other renewal: an OAuth refresh
	// token rotates on use, so two rejections arriving together must not spend
	// it twice.
	//
	// Which is also why a *shared* result is not trusted. The resolve path
	// renews on this same key without forcing, and a call joining one of
	// those receives its result — which may be the unchanged value it decided
	// not to renew. Reading that as "renewed and still refused" would condemn a
	// credential nothing has tried yet, so a shared call that produced no new
	// token settles nothing and the next report tries again.
	after, shared, err := s.renew(ctx, secret, renewalAsk{sandboxID: sandboxID, refused: secret.ValueGeneration()})
	if err != nil {
		if errors.Is(err, errRenewalRefused) {
			return renewalRefused
		}
		// Unreachable, erroring, unparseable, a store failure, a value
		// replaced since it was refused (errValueReplaced), or the report
		// gone before the renewal finished. Not a verdict.
		return renewalUnavailable
	}
	if strings.TrimSpace(after.Token) != "" && after.Token != before.Token {
		return renewalRotated
	}
	if shared {
		return renewalUnavailable
	}
	return renewalUnchanged
}
