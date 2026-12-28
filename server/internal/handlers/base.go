package handlers

import (
	"context"
	"errors"
	"net/http"
	"net/url"

	serverapi "github.com/discobox-ai/discobox/api/gen"
	apimodel "github.com/discobox-ai/discobox/api/model"
	services "github.com/discobox-ai/discobox/server/internal/services"
	"github.com/go-faster/jx"
	"github.com/ogen-go/ogen/ogenerrors"
)

// Handler adapts server services to the generated OpenAPI server interface.
type Handler struct {
	services services.Services
}

var _ serverapi.Handler = (*Handler)(nil)

// New creates the generated API handler adapter.
func New(services services.Services) *Handler {
	return &Handler{services: services}
}

// Server is the generated OpenAPI server, serving each request through a
// responseWriter. Its FindPath says which paths are routes of the API.
type Server struct {
	*serverapi.Server
}

// ServeHTTP records how the generated route's response goes.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.Server.ServeHTTP(&responseWriter{ResponseWriter: w}, r)
}

// NewServer creates the API's server from the generated OpenAPI scaffold.
func NewServer(services services.Services, opts ...serverapi.ServerOption) (*Server, error) {
	opts = append(opts, serverapi.WithErrorHandler(problemErrorHandler))
	generated, err := serverapi.NewServer(New(services), opts...)
	if err != nil {
		return nil, err
	}
	return &Server{Server: generated}, nil
}

// responseWriter records how a generated route's response went, which
// problemErrorHandler has to know and the generated scaffold does not say: it
// hands an encoder's error to the error handler whether or not the encoder had
// already sent the status, and whether the error was the client's or the
// body's.
type responseWriter struct {
	http.ResponseWriter
	// started is set once the response's status is sent.
	started bool
	// writeFailed is set once a write to the client fails: the client went
	// away, and the connection is already broken.
	writeFailed bool
}

func (w *responseWriter) WriteHeader(code int) {
	// An informational status is not the response's: the final one follows.
	if code >= http.StatusSwitchingProtocols || code < http.StatusContinue {
		w.started = true
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w *responseWriter) Write(p []byte) (int, error) {
	w.started = true
	n, err := w.ResponseWriter.Write(p)
	if err != nil {
		w.writeFailed = true
	}
	return n, err
}

// Unwrap lets http.ResponseController reach the underlying writer.
func (w *responseWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// generatedResponse finds the responseWriter Server gave the generated
// scaffold under w, which the scaffold wraps in a writer of its own.
func generatedResponse(w http.ResponseWriter) *responseWriter {
	for {
		switch writer := w.(type) {
		case *responseWriter:
			return writer
		case interface{ Unwrap() http.ResponseWriter }:
			w = writer.Unwrap()
		default:
			return nil
		}
	}
}

func apiError(err error) *serverapi.ErrorModelStatusCode {
	if err == nil {
		return nil
	}
	status := statusCodeForError(err)
	return &serverapi.ErrorModelStatusCode{
		StatusCode: status,
		Response:   errorModel(status, err),
	}
}

func problemErrorHandler(_ context.Context, w http.ResponseWriter, _ *http.Request, err error) {
	if response := generatedResponse(w); response != nil && response.started {
		// The encoder failed part way through a body whose status is already
		// on the wire. There is no second status to give, and a problem
		// appended to the body would corrupt it.
		if response.writeFailed {
			// The client went away. Its connection is already broken, so
			// there is nothing to cut off, and the request ends as any
			// other does.
			return
		}
		// The body failed to read. Aborting closes the connection short of
		// the body, which the client reads as a broken response rather than
		// a complete one.
		panic(http.ErrAbortHandler)
	}
	status := statusCodeForError(err)
	w.Header().Set("Content-Type", "application/problem+json")
	w.WriteHeader(status)

	e := new(jx.Encoder)
	body := errorModel(status, err)
	body.Encode(e)
	_, _ = e.WriteTo(w)
}

func statusCodeForError(err error) int {
	status := ogenerrors.ErrorCode(err)
	var statusErr interface{ StatusCode() int }
	if errors.As(err, &statusErr) {
		status = statusErr.StatusCode()
	}
	return status
}

func errorModel(status int, err error) apimodel.ErrorModel {
	model := apimodel.ErrorModel{
		Status: serverapi.NewOptInt64(int64(status)),
		Title:  serverapi.NewOptString(http.StatusText(status)),
		Detail: serverapi.NewOptString(err.Error()),
	}
	var typed interface{ ProblemType() string }
	if errors.As(err, &typed) && typed.ProblemType() != "" {
		if uri, parseErr := url.Parse(typed.ProblemType()); parseErr == nil {
			model.Type = serverapi.NewOptURI(*uri)
		}
	}
	return model
}
