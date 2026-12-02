package usage

import (
	"encoding/json"
	"fmt"
)

// anthropicUsage is a Messages API usage object. Every field is a pointer
// because a stream's message_delta carries only the counts it updates: a field
// it leaves out keeps message_start's value.
type anthropicUsage struct {
	InputTokens              *int64 `json:"input_tokens"`
	CacheCreationInputTokens *int64 `json:"cache_creation_input_tokens"`
	CacheReadInputTokens     *int64 `json:"cache_read_input_tokens"`
	OutputTokens             *int64 `json:"output_tokens"`
}

func (u *anthropicUsage) merge(next *anthropicUsage) {
	if next == nil {
		return
	}
	for _, field := range []struct{ to, from **int64 }{
		{&u.InputTokens, &next.InputTokens},
		{&u.CacheCreationInputTokens, &next.CacheCreationInputTokens},
		{&u.CacheReadInputTokens, &next.CacheReadInputTokens},
		{&u.OutputTokens, &next.OutputTokens},
	} {
		if *field.from != nil {
			*field.to = *field.from
		}
	}
}

func (u *anthropicUsage) empty() bool {
	return u.InputTokens == nil && u.CacheCreationInputTokens == nil && u.CacheReadInputTokens == nil && u.OutputTokens == nil
}

// counts maps the usage onto Counts. Anthropic's input, cache read and cache
// creation counts are already disjoint (§4).
func (u *anthropicUsage) counts() Counts {
	value := func(p *int64) int64 {
		if p == nil {
			return 0
		}
		return *p
	}
	return Counts{
		Input:      value(u.InputTokens),
		CacheRead:  value(u.CacheReadInputTokens),
		CacheWrite: value(u.CacheCreationInputTokens),
		Output:     value(u.OutputTokens),
	}
}

type anthropicMessage struct {
	ID    string          `json:"id"`
	Type  string          `json:"type"`
	Model string          `json:"model"`
	Usage *anthropicUsage `json:"usage"`
}

// anthropicBody reads a plain, unstreamed Messages API response.
func anthropicBody(data []byte) (Response, error) {
	var message anthropicMessage
	if err := json.Unmarshal(data, &message); err != nil {
		return Response{}, fmt.Errorf("parse a Messages API response: %w", err)
	}
	if message.Usage == nil || message.Usage.empty() {
		return Response{}, ErrNoUsage
	}
	return Response{Model: message.Model, ID: message.ID, Counts: message.Usage.counts()}, nil
}

// anthropicStream reads a streamed Messages API response: message_start
// carries the input counts, and each message_delta the counts so far, which
// are cumulative, so the last one stands.
func anthropicStream(data []byte) (Response, error) {
	var response Response
	var total anthropicUsage
	err := events(data, func(name string, payload []byte) error {
		var event struct {
			Type    string            `json:"type"`
			Message *anthropicMessage `json:"message"`
			Usage   *anthropicUsage   `json:"usage"`
		}
		if err := json.Unmarshal(payload, &event); err != nil {
			// A stream may carry events this does not read, and only the two
			// below matter; one of those that does not parse is an error.
			if name == "message_start" || name == "message_delta" {
				return fmt.Errorf("parse a %s event: %w", name, err)
			}
			return nil
		}
		switch event.Type {
		case "message_start":
			if event.Message != nil {
				response.Model, response.ID = event.Message.Model, event.Message.ID
				total.merge(event.Message.Usage)
			}
		case "message_delta":
			total.merge(event.Usage)
		}
		return nil
	})
	if err != nil {
		return Response{}, err
	}
	if total.empty() {
		return Response{}, ErrNoUsage
	}
	response.Counts = total.counts()
	return response, nil
}
