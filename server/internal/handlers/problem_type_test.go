package handlers

import (
	"fmt"
	"net/http"
	"testing"

	apimodel "github.com/discobox-ai/discobox/api/model"
	"github.com/discobox-ai/discobox/server/internal/apperrors"
)

// A problem carries the type of the status error it answers with. An error
// that wraps a typed one in a status of its own is a different answer.
func TestAProblemCarriesItsErrorsType(t *testing.T) {
	typed := apperrors.StatusError{Status: http.StatusConflict, Type: apimodel.ErrorTypeStartSuperseded, Message: "superseded"}
	for _, tc := range []struct {
		name string
		err  error
		want string
	}{
		{"typed", typed, apimodel.ErrorTypeStartSuperseded},
		{"typed, in a chain", fmt.Errorf("start: %w", typed), apimodel.ErrorTypeStartSuperseded},
		{"typed, as another answer's cause", apperrors.StatusError{Status: http.StatusConflict, Message: "waiting ended", Cause: typed}, ""},
		{"untyped", apperrors.NewStatusError(http.StatusConflict, "archived"), ""},
	} {
		got := apiError(tc.err).Response.Type
		if uri, ok := got.Get(); ok != (tc.want != "") || (ok && uri.String() != tc.want) {
			t.Errorf("%s: type = %q (set %v), want %q", tc.name, uri.String(), ok, tc.want)
		}
	}
}
