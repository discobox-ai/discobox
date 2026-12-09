package usage

import (
	"bytes"
	"compress/gzip"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/andybalholm/brotli"

	"github.com/discobox-ai/discobox/pkg/modelusage"
)

// anthropicSSE is a streamed Messages API response as the API sends it: the
// input counts in message_start, the cumulative output in each message_delta.
const anthropicSSE = "event: message_start\n" +
	`data: {"type":"message_start","message":{"id":"msg_1","type":"message","model":"claude-opus-5-5","usage":{"input_tokens":12,"cache_creation_input_tokens":300,"cache_read_input_tokens":4000,"output_tokens":1}}}` + "\n\n" +
	"event: content_block_delta\n" +
	`data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"hi"}}` + "\n\n" +
	"event: message_delta\n" +
	`data: {"type":"message_delta","delta":{"stop_reason":null},"usage":{"output_tokens":20}}` + "\n\n" +
	"event: message_delta\n" +
	`data: {"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":57}}` + "\n\n" +
	"event: message_stop\n" +
	`data: {"type":"message_stop"}` + "\n\n"

func eventStreamHeader() http.Header {
	return http.Header{"Content-Type": {"text/event-stream; charset=utf-8"}}
}

func TestParseAnthropicStreamTakesTheLastDelta(t *testing.T) {
	got, err := ParseHTTP(modelusage.FormatAnthropicMessages, eventStreamHeader(), strings.NewReader(anthropicSSE))
	if err != nil {
		t.Fatal(err)
	}
	want := Response{Model: "claude-opus-5-5", ID: "msg_1", Counts: Counts{Input: 12, CacheWrite: 300, CacheRead: 4000, Output: 57}}
	if got != want {
		t.Fatalf("ParseHTTP = %+v, want %+v", got, want)
	}
}

func TestParseAnthropicStreamCutBeforeItsDeltaKeepsTheStart(t *testing.T) {
	cut := anthropicSSE[:strings.Index(anthropicSSE, "event: message_delta")]
	got, err := ParseHTTP(modelusage.FormatAnthropicMessages, eventStreamHeader(), strings.NewReader(cut))
	if err != nil {
		t.Fatal(err)
	}
	if got.Counts.Output != 1 || got.Counts.Input != 12 {
		t.Fatalf("ParseHTTP of a stream cut short = %+v, want message_start's counts", got)
	}
}

func TestParseAnthropicBodyAndEncodings(t *testing.T) {
	body := `{"id":"msg_2","type":"message","model":"claude-haiku-5-5","usage":{"input_tokens":5,"output_tokens":7}}`
	for name, encode := range map[string]func(string) ([]byte, string){
		"identity": func(s string) ([]byte, string) { return []byte(s), "" },
		"gzip": func(s string) ([]byte, string) {
			var buf bytes.Buffer
			w := gzip.NewWriter(&buf)
			_, _ = w.Write([]byte(s))
			_ = w.Close()
			return buf.Bytes(), "gzip"
		},
		"br": func(s string) ([]byte, string) {
			var buf bytes.Buffer
			w := brotli.NewWriter(&buf)
			_, _ = w.Write([]byte(s))
			_ = w.Close()
			return buf.Bytes(), "br"
		},
	} {
		t.Run(name, func(t *testing.T) {
			data, encoding := encode(body)
			header := http.Header{"Content-Type": {"application/json"}}
			if encoding != "" {
				header.Set("Content-Encoding", encoding)
			}
			got, err := ParseHTTP(modelusage.FormatAnthropicMessages, header, bytes.NewReader(data))
			if err != nil {
				t.Fatal(err)
			}
			if got.Model != "claude-haiku-5-5" || got.Counts != (Counts{Input: 5, Output: 7}) {
				t.Fatalf("ParseHTTP = %+v", got)
			}
		})
	}
}

func TestParseAnthropicErrorCarriesNoUsage(t *testing.T) {
	_, err := ParseHTTP(modelusage.FormatAnthropicMessages, http.Header{"Content-Type": {"application/json"}},
		strings.NewReader(`{"type":"error","error":{"type":"overloaded_error","message":"Overloaded"}}`))
	if !errors.Is(err, ErrNoUsage) {
		t.Fatalf("ParseHTTP of an error = %v, want ErrNoUsage", err)
	}
}

func TestParseUnreadableBodyIsAnError(t *testing.T) {
	_, err := ParseHTTP(modelusage.FormatAnthropicMessages, http.Header{"Content-Type": {"application/json"}}, strings.NewReader("{not json"))
	if err == nil || errors.Is(err, ErrNoUsage) {
		t.Fatalf("ParseHTTP of a broken body = %v, want a parse error", err)
	}
}

const openAICompleted = `{"type":"response.completed","response":{"id":"resp_1","model":"gpt-5.5-codex","usage":{"input_tokens":1000,"input_tokens_details":{"cached_tokens":800},"output_tokens":90,"output_tokens_details":{"reasoning_tokens":40},"total_tokens":1090}}}`

func TestParseOpenAIStreamSubtractsCachedInput(t *testing.T) {
	stream := "event: response.created\n" + `data: {"type":"response.created","response":{"id":"resp_1"}}` + "\n\n" +
		"event: response.completed\n" + "data: " + openAICompleted + "\n\n"
	got, err := ParseHTTP(modelusage.FormatOpenAIResponses, eventStreamHeader(), strings.NewReader(stream))
	if err != nil {
		t.Fatal(err)
	}
	want := Response{Model: "gpt-5.5-codex", ID: "resp_1", Counts: Counts{Input: 200, CacheRead: 800, Output: 90, Reasoning: 40}}
	if got != want {
		t.Fatalf("ParseHTTP = %+v, want %+v", got, want)
	}
}

func TestParseOpenAIWebSocketMessages(t *testing.T) {
	if MayCarry(modelusage.FormatOpenAIResponses, []byte(`{"type":"response.output_text.delta","delta":"x"}`)) {
		t.Fatal("MayCarry of a delta = true")
	}
	if _, ok, err := ParseMessage(modelusage.FormatOpenAIResponses, []byte(`{"type":"response.created"}`)); ok || err != nil {
		t.Fatalf("ParseMessage of response.created = %v, %v; want no response", ok, err)
	}
	if !MayCarry(modelusage.FormatOpenAIResponses, []byte(openAICompleted)) {
		t.Fatal("MayCarry of response.completed = false")
	}
	got, ok, err := ParseMessage(modelusage.FormatOpenAIResponses, []byte(openAICompleted))
	if err != nil || !ok {
		t.Fatalf("ParseMessage = %v, %v", ok, err)
	}
	if got.Counts.Input != 200 || got.Counts.CacheRead != 800 {
		t.Fatalf("ParseMessage = %+v", got)
	}
}

func TestPlanWindowsAreReadByTheirHeaders(t *testing.T) {
	header := http.Header{}
	header.Set("Anthropic-Ratelimit-Unified-5h-Utilization", "0.42")
	header.Set("Anthropic-Ratelimit-Unified-5h-Reset", "1796200000")
	header.Set("Anthropic-Ratelimit-Unified-5h-Status", "allowed")
	header.Set("Anthropic-Ratelimit-Unified-7d-Utilization", "0.9")
	header.Set("Anthropic-Ratelimit-Unified-Status", "allowed")
	got := PlanWindows(header)
	if len(got) != 2 || got[0].Name != "5h" || got[1].Name != "7d" {
		t.Fatalf("PlanWindows = %+v, want 5h and 7d", got)
	}
	if got[0].Utilization != 0.42 || got[0].Status != "allowed" || !got[0].ResetsAt.Equal(time.Unix(1796200000, 0)) {
		t.Fatalf("PlanWindows[5h] = %+v", got[0])
	}
	if len(PlanWindows(http.Header{"Content-Type": {"text/plain"}})) != 0 {
		t.Fatal("PlanWindows of a response with none is not empty")
	}
}

// A utilization that is no finite fraction is no reading: NaN and the
// infinities cannot be stored, and would cost the response's tokens with them.
func TestPlanWindowsSkipAUtilizationThatIsNoFraction(t *testing.T) {
	header := http.Header{}
	header.Set("Anthropic-Ratelimit-Unified-5h-Utilization", "NaN")
	header.Set("Anthropic-Ratelimit-Unified-7d-Utilization", "+Inf")
	header.Set("Anthropic-Ratelimit-Unified-1d-Utilization", "-0.5")
	header.Set("Anthropic-Ratelimit-Unified-30d-Utilization", "0.25")
	got := PlanWindows(header)
	if len(got) != 1 || got[0].Name != "30d" || got[0].Utilization != 0.25 {
		t.Fatalf("PlanWindows = %+v, want 30d alone", got)
	}
}
