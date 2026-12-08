// Package edgeauth carries discobox's own Authorization header through a
// provider's edge that strips it.
//
// DRAFT WORKAROUND (daytona): Daytona's preview proxy drops a request's
// Authorization header, whatever its scheme, before the guest sees it, and
// passes other headers on (checked Dec 7, 2026). Every discobox token a
// pool agent or sandbox agent reads is a bearer in Authorization, so a
// request through that edge arrived with none. A client that sends through
// an edge also puts the value in Header (Carry), and an agent takes it back
// from there (Restore).
package edgeauth

import "net/http"

// StripsAuthorization is whether the named driver's edge strips a request's
// Authorization header, so a client sending through it carries the value in
// Header too. Only daytona's does; no other driver's requests carry a copy.
func StripsAuthorization(driver string) bool { return driver == "daytona" }

// Header carries a request's Authorization through an edge.
const Header = "X-Discobox-Authorization"

// Carry copies h's Authorization into Header, for a request sent through a
// provider's edge.
func Carry(h http.Header) {
	if v := h.Get("Authorization"); v != "" {
		h.Set(Header, v)
	}
}

// Restore gives r the Authorization Carry copied when the edge stripped
// it, and removes Header in every case, so nothing past the agent's front
// sees a copy: a request the agent passes on carries only the
// Authorization it chooses.
func Restore(r *http.Request) {
	if v := r.Header.Get(Header); v != "" && r.Header.Get("Authorization") == "" {
		r.Header.Set("Authorization", v)
	}
	r.Header.Del(Header)
}

// Handler is next behind Restore.
func Handler(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		Restore(r)
		next.ServeHTTP(w, r)
	})
}
