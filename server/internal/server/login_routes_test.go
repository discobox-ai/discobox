package server

import (
	"bytes"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/discobox-ai/discobox/pkg/harnesscapture"
)

func TestLoginRouteBoundsBodyWithEscapedResourceID(t *testing.T) {
	router := loginRoutes(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, err := io.Copy(io.Discard, r.Body)
		var tooLarge *http.MaxBytesError
		if !errors.As(err, &tooLarge) || tooLarge.Limit != harnesscapture.MaxBytes {
			t.Errorf("expected bounded login body, got %v", err)
		}
		w.WriteHeader(http.StatusBadRequest)
	}))
	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/projects/p/harness-configs/hc%2Funknown/%6Cogins", bytes.NewReader(make([]byte, harnesscapture.MaxBytes+1)))
	router.ServeHTTP(httptest.NewRecorder(), req)
}

func TestRevealIsNeverCacheableWhenAuthenticationFails(t *testing.T) {
	router := loginRoutes(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
	}))
	result := httptest.NewRecorder()
	router.ServeHTTP(result, httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/projects/p/secrets/s/%72eveal", nil))
	if result.Code != http.StatusUnauthorized || result.Header().Get("Cache-Control") != "no-store" {
		t.Fatal("unauthenticated reveal did not retain the no-store policy")
	}
}
