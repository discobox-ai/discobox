package server

import (
	"net/http"
	"strings"
)

const (
	// maxSkillsBodyBytes bounds the skills a discobox is sent. A decoded byte
	// can take up to six bytes in JSON.
	maxSkillsBodyBytes = 8 << 20
	// maxSourceResetBodyBytes bounds a request to reset a discobox's source.
	maxSourceResetBodyBytes = 4 << 10
)

// limitRequestBodies refuses a body larger than its route takes. The generated
// server reads a JSON body whole before it decodes it, and a discobox may call
// both of these routes for itself.
func limitRequestBodies(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if limit := requestBodyLimit(r); limit > 0 {
			r.Body = http.MaxBytesReader(w, r.Body, limit)
		}
		next.ServeHTTP(w, r)
	})
}

// requestBodyLimit is the most bytes r's route takes, or 0 for a route with no
// limit of its own.
func requestBodyLimit(r *http.Request) int64 {
	if r.Method != http.MethodPost {
		return 0
	}
	parts := strings.Split(strings.TrimPrefix(r.URL.Path, "/api/"), "/")
	if len(parts) < 5 || parts[0] != "projects" || parts[2] != "sandboxes" {
		return 0
	}
	switch rest := parts[4:]; {
	case len(rest) == 1 && rest[0] == "skills":
		return maxSkillsBodyBytes
	case len(rest) == 3 && rest[0] == "sources" && rest[2] == "reset":
		return maxSourceResetBodyBytes
	}
	return 0
}
