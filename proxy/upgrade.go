package proxy

import (
	"errors"
	"net/http"
	"slices"
	"strings"

	"golang.org/x/net/http/httpguts"
)

// upgradeProtocols parses the HTTP Upgrade field as a list of protocol
// names with optional versions. HTTP version negotiation has its own path.
func upgradeProtocols(header http.Header) []string {
	if !headerContainsToken(header, "Connection", "Upgrade") {
		return nil
	}
	for _, value := range header.Values("Connection") {
		for option := range strings.SplitSeq(value, ",") {
			if option = strings.Trim(option, " \t"); option != "" && !httpguts.ValidHeaderFieldName(option) {
				return nil
			}
		}
	}
	var protocols []string
	for _, value := range header.Values("Upgrade") {
		for protocol := range strings.SplitSeq(value, ",") {
			protocol = strings.Trim(protocol, " \t")
			name, version, hasVersion := strings.Cut(protocol, "/")
			if !httpguts.ValidHeaderFieldName(name) || (hasVersion && !httpguts.ValidHeaderFieldName(version)) {
				return nil
			}
			switch strings.ToLower(name) {
			case "h2", "h2c", "h3", "http":
				continue
			}
			protocols = append(protocols, protocol)
		}
	}
	return protocols
}

func requestedUpgradeProtocols(req *http.Request) []string {
	if req.ProtoMajor != 1 || req.ProtoMinor != 1 || req.Method == http.MethodConnect {
		return nil
	}
	return upgradeProtocols(req.Header)
}

func selectedUpgradeProtocol(offered []string, resp *http.Response) (string, error) {
	if len(offered) == 0 {
		return "", errors.New("upstream sent an unsolicited protocol switch")
	}
	if len(resp.Header.Values("Content-Length")) != 0 || len(resp.Header.Values("Transfer-Encoding")) != 0 || len(resp.TransferEncoding) != 0 {
		return "", errors.New("upstream protocol switch included HTTP body framing")
	}
	selected := upgradeProtocols(resp.Header)
	if resp.ProtoMajor != 1 || resp.ProtoMinor != 1 || len(selected) != 1 ||
		strings.Contains(strings.Join(resp.Header.Values("Upgrade"), ","), ",") {
		return "", errors.New("upstream protocol switch did not select one valid protocol")
	}
	name, version, _ := strings.Cut(selected[0], "/")
	if !slices.ContainsFunc(offered, func(protocol string) bool {
		offeredName, offeredVersion, _ := strings.Cut(protocol, "/")
		return strings.EqualFold(name, offeredName) && version == offeredVersion
	}) {
		return "", errors.New("upstream protocol switch selected a protocol the client did not offer")
	}
	return selected[0], nil
}
