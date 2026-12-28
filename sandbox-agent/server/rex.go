package server

import (
	"net/http"

	"github.com/discobox-ai/discobox/sandbox-agent/rexexec"
)

// serveRex serves one of the box's Rex routes from rex, or refuses it in a
// box with none.
func serveRex(rex *rexexec.Runtime, serve func(*rexexec.Runtime, http.ResponseWriter, *http.Request)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if rex == nil {
			http.Error(w, "Rex is not running in this discobox", http.StatusServiceUnavailable)
			return
		}
		serve(rex, w, r)
	}
}
