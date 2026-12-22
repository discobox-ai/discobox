package proxyagent

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/discobox-ai/discobox/proxy"
)

// The files and exec attach routes wrap a request's body so that its traffic
// renews the call's lifetime. A request with no body, such as an upload of an
// empty file, is not wrapped, and reaches the control plane with no body.
func TestTheGateForwardsAStreamCallWithoutABodyAsOne(t *testing.T) {
	for _, tc := range []struct{ method, path string }{
		{http.MethodPut, "files/content?path=empty"},
		{http.MethodPut, "files/archive?path=empty"},
		{http.MethodPost, "execs/exec_1/attach"},
	} {
		t.Run(tc.method+" "+tc.path, func(t *testing.T) {
			root := withTestRoot(t)
			var length int64
			var encoding []string
			controlPlane := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				length, encoding = r.ContentLength, r.TransferEncoding
				w.WriteHeader(http.StatusNoContent)
			}))
			defer controlPlane.Close()
			if err := WriteResolveContext(root, testProjectID, testPoolID, controlPlane.URL, "pool-token"); err != nil {
				t.Fatal(err)
			}
			resolver := newSecretResolver(root, testProjectID, testPoolID)

			req := httptest.NewRequestWithContext(t.Context(), tc.method,
				"https://"+GateHost+"/api/projects/default/sandboxes/child/"+tc.path, nil)
			admitted, err := resolver.Gate(t.Context(), proxy.SecretGateRequest{ClientID: "lead", Request: req})
			if err != nil {
				t.Fatalf("gate: %v", err)
			}
			_ = admitted.Response.Body.Close()
			if admitted.Response.StatusCode != http.StatusNoContent {
				t.Fatalf("status = %d, want %d", admitted.Response.StatusCode, http.StatusNoContent)
			}
			if length != 0 || len(encoding) != 0 {
				t.Fatalf("control plane got Content-Length %d, Transfer-Encoding %q; want a request with no body", length, encoding)
			}
		})
	}
}
