package usage

import (
	"encoding/json"
	"fmt"
)

// openAIUsage is a Responses API usage object.
type openAIUsage struct {
	InputTokens        int64 `json:"input_tokens"`
	InputTokensDetails struct {
		CachedTokens int64 `json:"cached_tokens"`
	} `json:"input_tokens_details"`
	OutputTokens        int64 `json:"output_tokens"`
	OutputTokensDetails struct {
		ReasoningTokens int64 `json:"reasoning_tokens"`
	} `json:"output_tokens_details"`
}

// counts maps the usage onto Counts. OpenAI's input_tokens includes its cached
// tokens, so fresh input is the difference (§4); it reports no cache writes.
func (u openAIUsage) counts() Counts {
	cached := min(u.InputTokensDetails.CachedTokens, u.InputTokens)
	return Counts{
		Input:     u.InputTokens - cached,
		CacheRead: cached,
		Output:    u.OutputTokens,
		Reasoning: u.OutputTokensDetails.ReasoningTokens,
	}
}

type openAIResponse struct {
	ID    string       `json:"id"`
	Model string       `json:"model"`
	Usage *openAIUsage `json:"usage"`
}

func (r *openAIResponse) read() (Response, error) {
	if r == nil || r.Usage == nil {
		return Response{}, ErrNoUsage
	}
	return Response{Model: r.Model, ID: r.ID, Counts: r.Usage.counts()}, nil
}

// openAIEvent is a Responses API stream event, over SSE or a WebSocket.
type openAIEvent struct {
	Type     string          `json:"type"`
	Response *openAIResponse `json:"response"`
}

// completes reports whether the event ends a response with what it charged:
// response.completed, or response.incomplete for a reply cut off.
func (e openAIEvent) completes() bool {
	return e.Type == "response.completed" || e.Type == "response.incomplete"
}

// openAIBody reads a plain, unstreamed Responses API response.
func openAIBody(data []byte) (Response, error) {
	var response openAIResponse
	if err := json.Unmarshal(data, &response); err != nil {
		return Response{}, fmt.Errorf("parse a Responses API response: %w", err)
	}
	return response.read()
}

// openAIStream reads a streamed Responses API response, whose last completing
// event carries its usage.
func openAIStream(data []byte) (Response, error) {
	var last *openAIResponse
	err := events(data, func(name string, payload []byte) error {
		var event openAIEvent
		if err := json.Unmarshal(payload, &event); err != nil {
			if name == "response.completed" || name == "response.incomplete" {
				return fmt.Errorf("parse a %s event: %w", name, err)
			}
			return nil
		}
		if event.completes() {
			last = event.Response
		}
		return nil
	})
	if err != nil {
		return Response{}, err
	}
	return last.read()
}
