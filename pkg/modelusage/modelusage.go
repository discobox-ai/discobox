// Package modelusage is what a model response consumed, as the pool proxy
// records it from what crossed the wire (ADR 26-12-01-953): the usage formats a
// harness declares on its routes (§3), the token counts each response is
// mapped onto (§4), and a subscription plan's windows (§8).
//
// It is shared because the control plane validates the routes a harness image
// declares, the pool agent carries them to its proxy, and the proxy matches
// every request against them: a route one of them read differently would
// count traffic nobody declared, or miss what was.
package modelusage

import (
	"fmt"
	"net/http"
	"time"

	"github.com/discobox-ai/discobox/pkg/secretroute"
)

// The usage formats the proxy reads. Each is a provider's wire format, not a
// harness's: several harnesses share one.
const (
	// FormatAnthropicMessages is Anthropic's Messages API, carried on an
	// HTTP POST, streamed or not.
	FormatAnthropicMessages = "anthropic-messages"
	// FormatOpenAIResponses is OpenAI's Responses API, carried on an HTTP
	// POST, streamed or not, and on a WebSocket, one response per
	// response.create.
	FormatOpenAIResponses = "openai-responses"
)

// Formats lists every format the proxy reads.
var Formats = []string{FormatAnthropicMessages, FormatOpenAIResponses}

// WebSocket reports whether format is carried on a WebSocket connection as
// well as on HTTP requests.
func WebSocket(format string) bool {
	return format == FormatOpenAIResponses
}

// Route is where a format applies: the requests to one of Hosts whose path
// matches one of Paths, each a host and a path pattern as a secret route's
// are (secretroute.Route).
type Route struct {
	Hosts  []string `json:"hosts"`
	Paths  []string `json:"paths,omitempty"`
	Format string   `json:"format"`
}

// Normalize validates route and returns it in the form every reader matches:
// its hosts and paths as a secret route's are normalized, and a known format.
func Normalize(route Route) (Route, error) {
	if !known(route.Format) {
		return Route{}, fmt.Errorf("unknown usage format %q (known: %v)", route.Format, Formats)
	}
	normalized, err := secretroute.Normalize(secretroute.Route{Hosts: route.Hosts, Paths: route.Paths})
	if err != nil {
		return Route{}, err
	}
	return Route{Hosts: normalized.Hosts, Paths: normalized.Paths, Format: route.Format}, nil
}

func known(format string) bool {
	for _, candidate := range Formats {
		if candidate == format {
			return true
		}
	}
	return false
}

// Match returns the format of the first route a request falls on, and "" for
// a request no route covers. A format is carried on a POST, and on a WebSocket
// upgrade where it says so (WebSocket); any other request carries none. The
// request is the one the box sent, before a gateway rewrote it (§3). Its
// path is read leniently: any reading an upstream might take as the route's
// path counts.
func Match(routes []Route, method, host, rawURL string, upgrade bool) string {
	for _, route := range routes {
		// The method is judged here, not by the route: a secret route's
		// methods read a POST's body for an override, and nothing here
		// enforces anything a body could step around.
		switch {
		case upgrade && WebSocket(route.Format) && method == http.MethodGet:
		case !upgrade && method == http.MethodPost:
		default:
			continue
		}
		// The host is the route's, read as a secret route reads it
		// (secretroute.HostAllowed, which never reads the path); the path
		// is read leniently (secretroute.PathMayMatch). A secret route
		// refuses a path an upstream may read another way, which for a
		// credential is the safe side; here refusing would leave a response
		// uncounted, so a box could hide its tokens behind /V1/messages or
		// /v1/../v1/messages. A response not of the format carries no usage
		// to read, so counting one too many adds no tokens; it costs only its
		// response spool, held until the usage deadline.
		if secretroute.HostAllowed([][]secretroute.Route{{{Hosts: route.Hosts}}}, host) && secretroute.PathMayMatch(route.Paths, rawURL) {
			return route.Format
		}
	}
	return ""
}

// Counts is one response's tokens, or a sum of them (§4). Input is fresh
// input alone, disjoint from CacheRead and CacheWrite; Reasoning is the part
// of Output a format reports apart, already included in Output.
type Counts struct {
	Input      int64 `json:"inputTokens"`
	CacheRead  int64 `json:"cacheReadTokens"`
	CacheWrite int64 `json:"cacheWriteTokens"`
	Output     int64 `json:"outputTokens"`
	Reasoning  int64 `json:"reasoningTokens"`
}

// Add returns the sum of c and other.
func (c Counts) Add(other Counts) Counts {
	return Counts{
		Input:      c.Input + other.Input,
		CacheRead:  c.CacheRead + other.CacheRead,
		CacheWrite: c.CacheWrite + other.CacheWrite,
		Output:     c.Output + other.Output,
		Reasoning:  c.Reasoning + other.Reasoning,
	}
}

// Sub returns c less other.
func (c Counts) Sub(other Counts) Counts {
	return c.Add(Counts{Input: -other.Input, CacheRead: -other.CacheRead, CacheWrite: -other.CacheWrite, Output: -other.Output, Reasoning: -other.Reasoning})
}

// Processed is every token the provider processed: fresh input, cache reads
// and writes, and output. Reasoning is inside Output and not added again.
func (c Counts) Processed() int64 {
	return c.Input + c.CacheRead + c.CacheWrite + c.Output
}

// ModelCounts is the sum of one model's responses.
type ModelCounts struct {
	Model    string `json:"model"`
	Requests int64  `json:"requests"`
	Counts
}

// PlanWindow is one window of a subscription plan, as a response's headers
// reported it (§8): its name ("5h", "7d"), the share of it used, from 0 to 1,
// when it resets, and the provider's status for it.
type PlanWindow struct {
	Name        string    `json:"name"`
	Utilization float64   `json:"utilization"`
	ResetsAt    time.Time `json:"resetsAt,omitzero"`
	Status      string    `json:"status,omitempty"`
}

// Plan is the newest plan windows a pool saw for one secret, and when the
// response that carried them was exchanged.
type Plan struct {
	SecretID   string       `json:"secretId"`
	ObservedAt time.Time    `json:"observedAt"`
	Windows    []PlanWindow `json:"windows"`
}

// Totals is the sum of several models' responses.
type Totals struct {
	Requests int64 `json:"requests"`
	Counts
}

// Sum is the sum of models.
func Sum(models []ModelCounts) Totals {
	var total Totals
	for _, m := range models {
		total.Requests += m.Requests
		total.Counts = total.Add(m.Counts)
	}
	return total
}

// Usage is a box's tokens as the control plane keeps them, the API's
// SandboxModelUsage: the running total per model and summed, the task since
// its latest send, the logins its responses reported plan windows for, and
// when a pool last reported them. A plan's windows are the account's and are
// kept on its secret, never on a box (§8): PlanSecretIDs names the secrets,
// whose windows a reader takes from each.
type Usage struct {
	Models        []ModelCounts `json:"models"`
	Total         Totals        `json:"total"`
	Task          *Task         `json:"task,omitempty"`
	PlanSecretIDs []string      `json:"planSecretIds,omitempty"`
	ReportedAt    time.Time     `json:"reportedAt"`
}

// Task is a box's tokens since its latest send. Start is where the range
// summed begins, later than Since when the responses before it are no longer
// kept.
type Task struct {
	Since  time.Time     `json:"since"`
	Start  time.Time     `json:"start"`
	Models []ModelCounts `json:"models"`
	Total  Totals        `json:"total"`
}
