// Package usage reads what a model provider says a response consumed: the
// token counts in its body (ADR 26-12-01-953 §§3–4), and, on a subscription
// login, the plan utilization in its headers (§8). It knows provider wire
// formats, never a harness: which requests carry which format is declared by
// the harness and matched elsewhere (modelusage.Route).
//
// Nothing here runs on the request path. The proxy's extractor reads what the
// recorder already spooled, so every parser takes a whole recording.
package usage

import (
	"bufio"
	"bytes"
	"compress/flate"
	"compress/gzip"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/andybalholm/brotli"
	"github.com/klauspost/compress/zstd"

	"github.com/discobox-ai/discobox/pkg/modelusage"
	"github.com/discobox-ai/discobox/pkg/sse"
)

// Counts is one response's tokens, mapped onto one set of columns (§4): Input
// is fresh input alone, disjoint from CacheRead and CacheWrite, and Reasoning
// is the part of Output the format reports apart, already included in it.
type Counts = modelusage.Counts

// Response is one model response's usage.
type Response struct {
	// Model is the model the response names.
	Model string
	// ID is the response's own ID, when it carries one.
	ID     string
	Counts Counts
}

// ErrNoUsage is a response that carried no usage: an error, or a reply cut
// off before the provider said what it charged.
var ErrNoUsage = errors.New("the response carried no usage")

// maxBody bounds what a parser reads of one recording. A model response's
// usage is in its first and last events, and a reply larger than this is no
// response these formats produce.
const maxBody = 256 << 20

// ParseHTTP reads one HTTP response's usage from its recorded body, in format.
// header is the response's, which says how the body is encoded and whether it
// is an event stream. It answers ErrNoUsage for a response that carried none,
// and another error for one it could not read.
func ParseHTTP(format string, header http.Header, body io.Reader) (Response, error) {
	decoded, err := decode(header.Get("Content-Encoding"), body)
	if err != nil {
		return Response{}, err
	}
	data, err := io.ReadAll(io.LimitReader(decoded, maxBody))
	if err != nil {
		return Response{}, fmt.Errorf("read the response body: %w", err)
	}
	stream := strings.HasPrefix(strings.ToLower(strings.TrimSpace(header.Get("Content-Type"))), "text/event-stream")
	switch format {
	case modelusage.FormatAnthropicMessages:
		if stream {
			return anthropicStream(data)
		}
		return anthropicBody(data)
	case modelusage.FormatOpenAIResponses:
		if stream {
			return openAIStream(data)
		}
		return openAIBody(data)
	}
	return Response{}, fmt.Errorf("unknown usage format %q", format)
}

// MayCarry reports whether a WebSocket message could hold a response's usage
// in format, without parsing it: the stream worker hands the extractor only
// the messages this keeps, so a large message carrying none is never copied.
func MayCarry(format string, payload []byte) bool {
	switch format {
	case modelusage.FormatOpenAIResponses:
		return bytes.Contains(payload, []byte(`"usage"`)) &&
			(bytes.Contains(payload, []byte(`response.completed`)) || bytes.Contains(payload, []byte(`response.incomplete`)))
	}
	return false
}

// ParseMessage reads a response's usage from one message a server sent over a
// WebSocket, in format. ok is false for a message that ends no response;
// an error is a message that should have and could not be read.
func ParseMessage(format string, payload []byte) (Response, bool, error) {
	switch format {
	case modelusage.FormatOpenAIResponses:
		var event openAIEvent
		if err := json.Unmarshal(payload, &event); err != nil {
			if MayCarry(format, payload) {
				return Response{}, false, fmt.Errorf("parse a Responses API event: %w", err)
			}
			return Response{}, false, nil
		}
		if !event.completes() {
			return Response{}, false, nil
		}
		response, err := event.Response.read()
		return response, true, err
	}
	return Response{}, false, fmt.Errorf("unknown usage format %q", format)
}

// decode undoes a Content-Encoding the recorder kept: the proxy spools the
// body as the origin sent it.
func decode(encoding string, body io.Reader) (io.Reader, error) {
	reader := body
	// A list is applied in order, so it is undone in reverse.
	codings := strings.Split(encoding, ",")
	for i := len(codings) - 1; i >= 0; i-- {
		switch coding := strings.ToLower(strings.TrimSpace(codings[i])); coding {
		case "", "identity":
		case "gzip", "x-gzip":
			gz, err := gzip.NewReader(reader)
			if err != nil {
				return nil, fmt.Errorf("decode gzip: %w", err)
			}
			reader = gz
		case "deflate":
			reader = flate.NewReader(zlibOrRaw(reader))
		case "br":
			reader = brotli.NewReader(reader)
		case "zstd":
			z, err := zstd.NewReader(reader, zstd.WithDecoderConcurrency(1))
			if err != nil {
				return nil, fmt.Errorf("decode zstd: %w", err)
			}
			reader = z.IOReadCloser()
		default:
			return nil, fmt.Errorf("unsupported content encoding %q", coding)
		}
	}
	return reader, nil
}

// zlibOrRaw strips a zlib header, which HTTP's "deflate" means and many
// servers omit, so flate reads either.
func zlibOrRaw(r io.Reader) io.Reader {
	buffered := bufio.NewReader(r)
	head, err := buffered.Peek(2)
	if err == nil && head[0]&0x0f == 8 && (uint16(head[0])<<8|uint16(head[1]))%31 == 0 {
		_, _ = buffered.Discard(2)
	}
	return buffered
}

// events hands each event of an event stream to each, with its data and its
// name: the name from its "event:" line, "message" when it has none.
func events(data []byte, each func(name string, payload []byte) error) error {
	// A line may be a whole response: a completing event repeats the output.
	err := sse.Read(bytes.NewReader(data), maxBody, nil, func(_, name, payload string) error {
		if payload == "" {
			return nil
		}
		return each(name, []byte(payload))
	})
	if err != nil {
		return fmt.Errorf("read the event stream: %w", err)
	}
	return nil
}
