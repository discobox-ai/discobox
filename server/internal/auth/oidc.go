package auth

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/discobox-ai/discobox/server/internal/model"
	"github.com/discobox-ai/discobox/server/internal/store"
	"github.com/go-jose/go-jose/v4"
	"github.com/go-jose/go-jose/v4/jwt"
)

const WorkloadUserPrefix = "oidc:"

var oidcAlgorithms = []jose.SignatureAlgorithm{
	jose.RS256, jose.RS384, jose.RS512, jose.PS256, jose.PS384, jose.PS512,
	jose.ES256, jose.ES384, jose.ES512, jose.EdDSA,
}

const oidcDocumentLimit = 1 << 20

var oidcHTTP = &http.Client{
	Timeout: 5 * time.Second,
	CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	},
}

type OIDCAuthenticator struct {
	Store *store.Store
	// People accepts a people issuer's tokens. It is off where authRequired
	// is: the default user answers a request that leaves its token out, so a
	// person would be the operator by leaving theirs out (ADR 26-12-14-049
	// §1). Set before the authenticator serves.
	People bool
	keys   sync.Map // issuer record ID to *oidcKeys
}

type oidcKeys struct {
	jwks         string // immutable settings for this cache entry
	mu           sync.Mutex
	set          jose.JSONWebKeySet
	refreshAfter time.Time
	expiresAt    time.Time
	refreshing   chan struct{}
}

func hasBearer(r *http.Request) bool {
	for _, header := range r.Header.Values("Authorization") {
		fields := strings.Fields(header)
		if len(fields) != 0 && strings.EqualFold(fields[0], "Bearer") {
			return true
		}
	}
	return false
}

type oidcAmbiguousRulesError struct {
	rules []string
}

func (e *oidcAmbiguousRulesError) Error() string {
	return "OIDC rules match more than one project: " + strings.Join(e.rules, ", ")
}

func (a *OIDCAuthenticator) Authenticate(r *http.Request) (Principal, bool, error) {
	if !hasBearer(r) {
		return Principal{}, false, nil
	}
	headers := r.Header.Values("Authorization")
	if len(headers) != 1 || strings.Contains(headers[0], ",") {
		return Principal{}, false, errors.New("ambiguous workload credentials")
	}
	principal, err := a.authenticate(r.Context(), bearerToken(headers[0]))
	if err != nil {
		var ambiguous *oidcAmbiguousRulesError
		if errors.As(err, &ambiguous) {
			return Principal{}, false, ambiguous
		}
		slog.DebugContext(r.Context(), "OIDC authentication rejected", "error", err)
		return Principal{}, false, errors.New("invalid OIDC token")
	}
	r.Header.Del("Authorization")
	return principal, true, nil
}

func (a *OIDCAuthenticator) authenticate(ctx context.Context, raw string) (Principal, error) {
	token, err := jwt.ParseSigned(raw, oidcAlgorithms)
	if err != nil {
		return Principal{}, errors.New("invalid OIDC token")
	}
	var claims jwt.Claims
	if err := token.UnsafeClaimsWithoutVerification(&claims); err != nil || claims.Issuer == "" || claims.Subject == "" || claims.Expiry == nil {
		return Principal{}, errors.New("OIDC token requires issuer, subject and expiry")
	}
	issuer, err := a.Store.OIDCIssuerByURL(ctx, claims.Issuer)
	if err != nil {
		return Principal{}, errors.New("OIDC issuer is unavailable or untrusted")
	}
	if !slices.Contains(issuer.Algorithms, token.Headers[0].Algorithm) {
		return Principal{}, errors.New("OIDC signing algorithm is not trusted by this issuer")
	}
	if err := claims.ValidateWithLeeway(jwt.Expected{Issuer: issuer.URL, AnyAudience: []string{issuer.Audience}}, time.Minute); err != nil {
		return Principal{}, err
	}
	var verified map[string]json.RawMessage
	if err := a.verify(ctx, issuer, token, &verified); err != nil {
		return Principal{}, err
	}
	if issuer.People() {
		// Nothing else in the token is checked: who may use the server is the
		// identity provider's to decide (ADR 26-12-14-049 §1).
		if !a.People {
			return Principal{}, errors.New("people are accepted only while authRequired is on")
		}
		return Principal{
			Type: PrincipalTypePerson, Issuer: issuer.URL,
			UserID: PersonUserID(issuer.URL, claims.Subject),
			// What a person holds open ends with the token that opened it.
			Expires: claims.Expiry.Time(),
		}, nil
	}
	rules, err := a.Store.ListOIDCRules(ctx, issuer.ID)
	if err != nil {
		return Principal{}, errors.New("OIDC rules are unavailable")
	}
	var project string
	var matched []string
	ambiguous := false
	for _, rule := range rules {
		if !matchesOIDCRule(verified, rule.Claims) {
			continue
		}
		matched = append(matched, rule.ID)
		ambiguous = ambiguous || (project != "" && project != rule.ProjectID)
		project = rule.ProjectID
	}
	if len(matched) == 0 {
		return Principal{}, errors.New("OIDC token matches no rule")
	}
	if ambiguous {
		return Principal{}, &oidcAmbiguousRulesError{rules: matched}
	}
	return Principal{
		Type: PrincipalTypeWorkload, ProjectID: project, Issuer: issuer.URL,
		UserID: WorkloadUserPrefix + url.QueryEscape(issuer.URL) + ":" + url.QueryEscape(claims.Subject),
	}, nil
}

func matchesOIDCRule(claims map[string]json.RawMessage, matchers map[string]string) bool {
	for name, want := range matchers {
		var single *string
		if err := json.Unmarshal(claims[name], &single); err == nil && single != nil && *single == want {
			continue
		}
		var multiple []*string
		if err := json.Unmarshal(claims[name], &multiple); err != nil || slices.Contains(multiple, nil) {
			return false
		}
		if !slices.ContainsFunc(multiple, func(value *string) bool { return *value == want }) {
			return false
		}
	}
	return len(matchers) > 0
}

func (a *OIDCAuthenticator) verify(ctx context.Context, issuer model.OIDCIssuer, token *jwt.JSONWebToken, dest any) error {
	candidate := &oidcKeys{jwks: issuer.JWKS}
	var cache *oidcKeys
	for {
		entry, _ := a.keys.LoadOrStore(issuer.ID, candidate)
		cache = entry.(*oidcKeys) //nolint:errcheck // Only *oidcKeys values are stored in this cache.
		if cache.jwks == issuer.JWKS {
			break
		}
		if a.keys.CompareAndSwap(issuer.ID, cache, candidate) {
			cache = candidate
			break
		}
	}
	header := token.Headers[0]
	keys := cache.forToken(ctx, issuer, header.KeyID)
	for _, key := range keys {
		if (key.Use == "" || key.Use == "sig") && (key.Algorithm == "" || key.Algorithm == header.Algorithm) {
			if err := token.Claims(key.Key, dest); err == nil {
				return nil
			}
		}
	}
	return errors.New("OIDC signature did not verify")
}

// forToken refreshes discovery on a new key ID or stale keys and retains the last good set during outages.
func (cache *oidcKeys) forToken(ctx context.Context, issuer model.OIDCIssuer, kid string) []jose.JSONWebKey {
	for {
		cache.mu.Lock()
		keys := cache.set.Keys
		if kid != "" {
			keys = cache.set.Key(kid)
		}
		now := time.Now()
		if (issuer.JWKS != "" && len(cache.set.Keys) > 0) ||
			(len(keys) > 0 && now.Before(cache.expiresAt)) || now.Before(cache.refreshAfter) {
			cache.mu.Unlock()
			return keys
		}
		pending := cache.refreshing
		if pending == nil {
			pending = make(chan struct{})
			cache.refreshing = pending
			// The initiating request can leave without canceling shared discovery.
			go cache.refresh(context.WithoutCancel(ctx), issuer, pending)
		}
		cache.mu.Unlock()
		if len(keys) > 0 {
			return keys
		}
		select {
		case <-ctx.Done():
			return nil
		case <-pending:
		}
	}
}

func (cache *oidcKeys) refresh(ctx context.Context, issuer model.OIDCIssuer, done chan struct{}) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	set, err := loadOIDCKeys(ctx, issuer)
	cache.mu.Lock()
	defer cache.mu.Unlock()
	now := time.Now()
	if err == nil {
		cache.set = set
		cache.expiresAt = now.Add(5 * time.Minute)
	}
	cache.refreshAfter = now.Add(30 * time.Second)
	cache.refreshing = nil
	close(done)
}

// PrepareIssuer validates the trust record and fetches its initial keys. The
// caller publishes them only after successfully saving the record.
func (a *OIDCAuthenticator) PrepareIssuer(ctx context.Context, issuer *model.OIDCIssuer) (publish func(), err error) {
	if !oidcHTTPS(issuer.URL, false) || strings.TrimSpace(issuer.Audience) == "" {
		return nil, errors.New("OIDC issuer requires an HTTPS URL and a nonempty audience")
	}
	if len(issuer.Algorithms) == 0 {
		issuer.Algorithms = []string{"RS256", "ES256"}
	}
	for _, alg := range issuer.Algorithms {
		if !slices.Contains(oidcAlgorithms, jose.SignatureAlgorithm(alg)) {
			return nil, fmt.Errorf("unsupported OIDC signing algorithm %q", alg)
		}
	}
	keys, err := loadOIDCKeys(ctx, *issuer)
	if err != nil {
		return nil, err
	}
	id := issuer.ID
	entry := &oidcKeys{jwks: issuer.JWKS, set: keys, refreshAfter: time.Now().Add(30 * time.Second), expiresAt: time.Now().Add(5 * time.Minute)}
	return func() { a.keys.Store(id, entry) }, nil
}

func (a *OIDCAuthenticator) ForgetIssuer(id string) {
	a.keys.Delete(id)
}

func oidcHTTPS(raw string, allowQuery bool) bool {
	u, err := url.Parse(raw)
	return err == nil && u.Scheme == "https" && u.Hostname() != "" && u.User == nil &&
		u.Fragment == "" && (allowQuery || (u.RawQuery == "" && !u.ForceQuery))
}

func loadOIDCKeys(ctx context.Context, issuer model.OIDCIssuer) (jose.JSONWebKeySet, error) {
	var set jose.JSONWebKeySet
	if issuer.JWKS != "" {
		if len(issuer.JWKS) > oidcDocumentLimit {
			return set, errors.New("invalid static OIDC JWKS")
		}
		var err error
		if set, err = parseOIDCKeys([]byte(issuer.JWKS)); err != nil {
			return set, errors.New("invalid static OIDC JWKS")
		}
	} else {
		var discovery struct {
			Issuer  string `json:"issuer"`
			JWKSURI string `json:"jwks_uri"`
		}
		if err := fetchOIDCDocument(ctx, strings.TrimRight(issuer.URL, "/")+"/.well-known/openid-configuration", &discovery); err != nil {
			return set, fmt.Errorf("OIDC discovery: %w", err)
		}
		if discovery.Issuer != issuer.URL || !oidcHTTPS(discovery.JWKSURI, true) {
			return set, errors.New("OIDC discovery issuer or JWKS URL is invalid")
		}
		var document json.RawMessage
		if err := fetchOIDCDocument(ctx, discovery.JWKSURI, &document); err != nil {
			return set, fmt.Errorf("OIDC JWKS: %w", err)
		}
		var err error
		if set, err = parseOIDCKeys(document); err != nil {
			return set, fmt.Errorf("OIDC JWKS: %w", err)
		}
	}
	if len(set.Keys) == 0 {
		return set, errors.New("OIDC JWKS has no keys")
	}
	for _, key := range set.Keys {
		if !key.Valid() || !key.IsPublic() {
			return set, errors.New("OIDC JWKS must contain only valid public keys")
		}
	}
	return set, nil
}

// certificateMembers are a key's X.509 members. A token is checked against the
// key's own parameters, so they decide nothing, and one the parser refuses
// fails the whole set: WorkOS publishes a certificate with a negative serial
// number, which Go's x509 rejects, so with the members kept no WorkOS token
// could be verified.
var certificateMembers = []string{"x5c", "x5t", "x5t#S256", "x5u"}

// parseOIDCKeys reads a JWKS without the keys' certificate members.
func parseOIDCKeys(document []byte) (jose.JSONWebKeySet, error) {
	var set jose.JSONWebKeySet
	var raw struct {
		Keys []map[string]json.RawMessage `json:"keys"`
	}
	if err := json.Unmarshal(document, &raw); err != nil {
		return set, err
	}
	for _, members := range raw.Keys {
		for _, name := range certificateMembers {
			delete(members, name)
		}
		data, err := json.Marshal(members)
		if err != nil {
			return set, err
		}
		var key jose.JSONWebKey
		if err := key.UnmarshalJSON(data); err != nil {
			return set, err
		}
		set.Keys = append(set.Keys, key)
	}
	return set, nil
}

func fetchOIDCDocument(ctx context.Context, endpoint string, dest any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return err
	}
	resp, err := oidcHTTP.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("HTTP status %d", resp.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, oidcDocumentLimit+1))
	if err != nil {
		return err
	}
	if len(data) > oidcDocumentLimit {
		return errors.New("OIDC document exceeds size limit")
	}
	return json.Unmarshal(data, dest)
}
