package proxy

import (
	"fmt"
	"mime"
	"net/http"
	"strings"
	"unicode/utf8"

	"github.com/elazarl/goproxy"
)

// The two git smart-HTTP services: what a fetch or clone (and ls-remote)
// speaks, and what a push does.
const (
	gitUploadPack  = "git-upload-pack"
	gitReceivePack = "git-receive-pack"
)

// gitPacketDataMax is the most a pkt-line carries after its four-digit
// length (git's LARGE_PACKET_DATA_MAX).
const gitPacketDataMax = 65520 - 4

// gitRPCRefusal answers a refused git smart-HTTP RPC with message in the
// form git prints, or nil for any other request. Git shows neither a JSON
// body nor any body of an RPC's HTTP error, so a refusal answered as an API
// client's left whoever ran git a bare status (#2259). The advertisement
// (GET .../info/refs?service=<service>), the first request of every fetch,
// ls-remote and push, needs no form of its own: proxyAnswer gives it a
// text/plain body, which git prints line by line as "remote: <message>"
// above its own "unable to access ...: The requested URL returned error".
// Each RPC has the one form its git reads:
//
//   - git-upload-pack's RPC (POST .../git-upload-pack), a fetch's after the
//     advertisement, and every protocol v2 command: an ERR pkt-line, which
//     git dies on as "fatal: remote error: <message>".
//   - git-receive-pack's RPC (POST .../git-receive-pack), a push's: a
//     side-band error (band 3), which git prints as "remote: <message>"
//     before it fails the push. Git asks for side-band whenever the
//     advertisement offers it, which every server's does; a push that did
//     not ask reads the band byte as a protocol error and still fails.
//
// An RPC's answer has status 200, since git reads no body of any other; its
// content says it is refused. The audit records that status, the one the
// sandbox received, beside the refusal's reason.
func gitRPCRefusal(req *http.Request, message string) *http.Response {
	service, advertisement := gitSmartRequest(req)
	switch {
	case service == "" || advertisement:
		return nil
	case service == gitUploadPack:
		return goproxy.NewResponse(req, "application/x-git-upload-pack-result", http.StatusOK, gitPacketLine("ERR ", message))
	default:
		return goproxy.NewResponse(req, "application/x-git-receive-pack-result", http.StatusOK, gitPacketLine("\x03", message))
	}
}

// gitSmartRequest names the git smart-HTTP service req is a step of, and
// whether the step is the service's advertisement rather than its RPC; an
// empty service when req is no such step. An advertisement is a GET of
// .../info/refs naming the service in its query, and an RPC a POST to
// .../<service> whose body git types as the service's request.
func gitSmartRequest(req *http.Request) (service string, advertisement bool) {
	if req.URL == nil {
		return "", false
	}
	switch req.Method {
	case http.MethodGet:
		service = req.URL.Query().Get("service")
		if !gitService(service) || !strings.HasSuffix(req.URL.Path, "/info/refs") {
			return "", false
		}
		return service, true
	case http.MethodPost:
		mediaType, _, err := mime.ParseMediaType(req.Header.Get("Content-Type"))
		if err != nil {
			return "", false
		}
		service, ok := strings.CutPrefix(mediaType, "application/x-")
		if !ok {
			return "", false
		}
		service, ok = strings.CutSuffix(service, "-request")
		if !ok || !gitService(service) || !strings.HasSuffix(req.URL.Path, "/"+service) {
			return "", false
		}
		return service, false
	default:
		return "", false
	}
}

func gitService(service string) bool {
	return service == gitUploadPack || service == gitReceivePack
}

// gitPacketLine is one pkt-line carrying prefix, message and a newline, the
// message cut short, on a rune boundary, where it would not fit in one.
func gitPacketLine(prefix, message string) string {
	if cut := gitPacketDataMax - len(prefix) - 1; len(message) > cut {
		for cut > 0 && !utf8.RuneStart(message[cut]) {
			cut--
		}
		message = message[:cut]
	}
	data := prefix + message + "\n"
	return fmt.Sprintf("%04x%s", len(data)+4, data)
}
