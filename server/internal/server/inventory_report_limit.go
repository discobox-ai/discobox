package server

import (
	"errors"
	"io"
	"net/http"
	"strings"

	"github.com/discobox-ai/discobox/pkg/sandboxdiagnostic"
	"github.com/discobox-ai/discobox/server/internal/apperrors"
)

// maxInventoryReportBodyBytes bounds a pool agent's inventory report. The
// generated server reads a JSON body whole before it decodes it, and this is
// the one pool route whose body grows with what sandboxes hold on their
// screens. A pool agent keeps a report's inventories under 8 MiB and sends
// more in further reports (ADR 26-10-11-657 §2); this is that, with room for
// the JSON around them.
const maxInventoryReportBodyBytes = 16 << 20

// boundInventoryReports refuses an inventory report larger than
// maxInventoryReportBodyBytes before the generated server buffers it.
func boundInventoryReports(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			switch {
			case strings.HasPrefix(r.URL.Path, "/api/pool-agent/") && strings.HasSuffix(r.URL.Path, "/sandbox-inventories"):
				r.Body = http.MaxBytesReader(w, r.Body, maxInventoryReportBodyBytes)
			case strings.HasPrefix(r.URL.Path, "/api/pool-agent/") && strings.HasSuffix(r.URL.Path, "/sandbox-diagnostics"):
				r.Body = diagnosticBody{http.MaxBytesReader(w, r.Body, sandboxdiagnostic.MaxDocumentBytes)}
			case strings.HasPrefix(r.URL.Path, "/api/projects/") &&
				strings.Contains(r.URL.Path, "/sandboxes/") && strings.HasSuffix(r.URL.Path, "/skills"):
				// A decoded byte can take up to six bytes in JSON.
				r.Body = http.MaxBytesReader(w, r.Body, 8<<20)
			case isSourceResetPath(r.URL.Path):
				r.Body = http.MaxBytesReader(w, r.Body, 4<<10)
			}
		}
		next.ServeHTTP(w, r)
	})
}

func isSourceResetPath(path string) bool {
	parts := strings.Split(strings.TrimPrefix(path, "/api/"), "/")
	return len(parts) == 7 && parts[0] == "projects" && parts[2] == "sandboxes" &&
		parts[4] == "sources" && parts[6] == "reset"
}

// diagnosticBody answers a snapshot over its limit with 413 and a problem type
// of its own, which has the pool agent drop it: sent again, it would be as
// large (ADR 26-12-12-243 §4). Every other body over a limit fails to decode.
type diagnosticBody struct{ io.ReadCloser }

func (b diagnosticBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	var tooLarge *http.MaxBytesError
	if errors.As(err, &tooLarge) {
		err = apperrors.StatusError{
			Status:  http.StatusRequestEntityTooLarge,
			Message: "the diagnostic snapshot is over 64 KiB",
			Cause:   err,
			Type:    sandboxdiagnostic.ErrorTypeTooLarge,
		}
	}
	return n, err
}
