package telemetry

import (
	"errors"
	"fmt"
	"net/netip"
	"net/url"
	"slices"
	"strconv"
	"strings"

	"golang.org/x/net/http/httpguts"

	"github.com/discobox-ai/discobox/proxy/egress"
)

const (
	maxEndpointLength = 2048
	maxHeaders        = 32
	maxHeaderBytes    = 16 << 10
)

// Settings is a pool's telemetry configuration: where its agent and its proxy
// export to, and what. Headers can hold a credential.
type Settings struct {
	// Endpoint is the collector's OTLP/HTTP base URL.
	Endpoint string            `json:"endpoint,omitempty"`
	Headers  map[string]string `json:"headers,omitempty"`
	Traces   bool              `json:"traces"`
	Metrics  bool              `json:"metrics"`
	// SamplingRatio is the share of traces recorded, between 0 and 1.
	SamplingRatio float64 `json:"samplingRatio"`
}

// PoolSettings is what the server answers a pool's agent and proxy.
type PoolSettings struct {
	// Telemetry is nil for a pool that exports nothing.
	Telemetry *Settings `json:"telemetry,omitempty"`
	// Destinations limits the collector's address as it limits what the pool's
	// sandboxes reach.
	Destinations egress.Destinations `json:"destinations"`
}

// Validate reports what is wrong with s, never repeating a header's value.
func (s Settings) Validate() error {
	if !(s.SamplingRatio >= 0 && s.SamplingRatio <= 1) {
		return errors.New("the telemetry sampling ratio must be between 0 and 1")
	}
	if s.Endpoint == "" {
		if s.Traces || s.Metrics || len(s.Headers) > 0 {
			return errors.New("telemetry needs an endpoint")
		}
		return nil
	}
	endpoint, err := parseEndpoint(s.Endpoint)
	if err != nil {
		return err
	}
	if len(s.Headers) > 0 && endpoint.Scheme != "https" {
		return errors.New("telemetry headers need an https endpoint, since they can hold a credential")
	}
	return validateHeaders(s.Headers)
}

func parseEndpoint(raw string) (*url.URL, error) {
	if len(raw) > maxEndpointLength {
		return nil, fmt.Errorf("the telemetry endpoint is longer than %d bytes", maxEndpointLength)
	}
	// The parser's error would repeat the URL, which can hold a password.
	endpoint, err := url.Parse(raw)
	if err != nil || (endpoint.Scheme != "http" && endpoint.Scheme != "https") || endpoint.Hostname() == "" {
		return nil, errors.New("the telemetry endpoint must be an http or https URL")
	}
	if endpoint.User != nil {
		return nil, errors.New("the telemetry endpoint cannot hold a user name or password; send a credential in a header")
	}
	if strings.ContainsAny(raw, "?#") {
		return nil, errors.New("the telemetry endpoint cannot have a query or a fragment")
	}
	if port := endpoint.Port(); port != "" {
		if number, err := strconv.ParseUint(port, 10, 16); err != nil || number == 0 {
			return nil, errors.New("the telemetry endpoint's port must be between 1 and 65535")
		}
	}
	// The pool refuses these when it connects, whatever name led to them. Said
	// here, an admin learns it from the request rather than from the pool's log.
	host := strings.TrimSuffix(strings.ToLower(endpoint.Hostname()), ".")
	address, err := netip.ParseAddr(host)
	address = address.Unmap()
	if host == "localhost" || strings.HasSuffix(host, ".localhost") ||
		(err == nil && (address.IsLoopback() || address.IsLinkLocalUnicast() || address.IsUnspecified() || address.IsMulticast())) {
		return nil, errors.New("the telemetry endpoint cannot be a loopback or link-local address: the pool's agent and proxy connect to it from the pool")
	}
	return endpoint, nil
}

// exporterHeaders are the headers an export sets itself, or that describe one
// connection rather than the request.
var exporterHeaders = []string{
	"connection", "content-encoding", "content-length", "content-type", "expect", "host", "keep-alive",
	"te", "trailer", "transfer-encoding", "upgrade",
}

func validateHeaders(headers map[string]string) error {
	if len(headers) > maxHeaders {
		return fmt.Errorf("telemetry takes at most %d headers", maxHeaders)
	}
	seen := map[string]bool{}
	size := 0
	for name, value := range headers {
		if !httpguts.ValidHeaderFieldName(name) {
			return fmt.Errorf("telemetry header name %q is not valid", name)
		}
		lower := strings.ToLower(name)
		if slices.Contains(exporterHeaders, lower) || strings.HasPrefix(lower, "proxy-") {
			return fmt.Errorf("telemetry header %q cannot be set", name)
		}
		if seen[lower] {
			return fmt.Errorf("telemetry header %q is given twice", name)
		}
		seen[lower] = true
		if value == "" || value != strings.TrimSpace(value) || !httpguts.ValidHeaderFieldValue(value) {
			return fmt.Errorf("telemetry header %q must have a value, on one line and with no space around it", name)
		}
		size += len(name) + len(value)
	}
	if size > maxHeaderBytes {
		return fmt.Errorf("telemetry headers are larger than %d bytes together", maxHeaderBytes)
	}
	return nil
}
