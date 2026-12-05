package server

import (
	"context"
	"log/slog"
	"net/http"
	"strings"

	"github.com/discobox-ai/discobox/pkg/harnesscapture"
	"github.com/discobox-ai/discobox/server/internal/auth"
	"github.com/go-chi/chi/v5/middleware"
	"github.com/ogen-go/ogen/uri"
)

type loginActorKey struct{}

// loginRoutes runs outside authentication so rejected reveals have the same
// audit and cache controls as those that reach the handler.
func loginRoutes(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path := r.URL.Path
		if rawPath := r.URL.RawPath; rawPath != "" {
			if normalized, ok := uri.NormalizeEscapedPath(rawPath); ok {
				path = normalized
			}
		}
		parts := strings.Split(path, "/")
		if r.Method != http.MethodPost || len(parts) != 6 || parts[1] != "projects" {
			next.ServeHTTP(w, r)
			return
		}
		switch {
		case parts[3] == "secrets" && parts[5] == "reveal":
			w.Header().Set("Cache-Control", "no-store")
		case parts[3] == "harness-configs" && parts[5] == "logins":
			r.Body = http.MaxBytesReader(w, r.Body, harnesscapture.MaxBytes)
		default:
			next.ServeHTTP(w, r)
			return
		}
		actor := auth.ActorFromContext(r.Context())
		ctx := context.WithValue(r.Context(), loginActorKey{}, &actor)
		response := middleware.NewWrapResponseWriter(w, r.ProtoMajor)
		next.ServeHTTP(response, r.WithContext(ctx))
		if response.Status() >= 400 {
			slog.WarnContext(ctx, "login API request rejected",
				"actor", actor, "projectId", parts[2],
				"resource", parts[3], "resourceId", parts[4], "operation", parts[5], "status", response.Status())
		}
	})
}

func recordLoginActor(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if actor, ok := r.Context().Value(loginActorKey{}).(*string); ok {
			*actor = auth.ActorFromContext(r.Context())
		}
		next.ServeHTTP(w, r)
	})
}
