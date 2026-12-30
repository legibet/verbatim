package protocol

import (
	"encoding/json"
	"net/http"
	"strings"

	"github.com/tidwall/gjson"
)

// responsesProtocol is the OpenAI Responses API: creating a response, counting
// input tokens, and the standalone web search Codex calls for models that get
// no hosted tools.
type responsesProtocol struct{ bodyModel }

func (responsesProtocol) ID() ID { return Responses }

func (responsesProtocol) Match(method, path string) (Operation, bool) {
	if method != http.MethodPost {
		return "", false
	}
	switch path {
	case "/v1/responses":
		return Create, true
	case "/v1/responses/input_tokens":
		return CountTokens, true
	case "/v1/alpha/search":
		return Search, true
	}
	return "", false
}

func (responsesProtocol) Suffix(op Operation, _, _ string) string {
	switch op {
	case CountTokens:
		return "/responses/input_tokens"
	case Search:
		return "/alpha/search"
	default:
		return "/responses"
	}
}

func (responsesProtocol) ModelsPath(after string) string { return openAIModelsPath(after) }

func (responsesProtocol) DefaultHeaders(http.Header) {}

func (responsesProtocol) PrefixForHash(body []byte) ([]byte, bool) {
	user := gjson.GetBytes(body, "input")
	if user.Type != gjson.String {
		user = firstWithRole(user, "user")
	}
	return hashPrefix(Responses, gjson.GetBytes(body, "instructions"), user)
}

// ContinuationRef returns previous_response_id. A conversation id is not
// one: conversations are created through an API verbatim does not serve, so
// it has no record of which upstream holds one (docs/affinity.md).
func (responsesProtocol) ContinuationRef(body []byte) (string, bool) {
	if prev := gjson.GetBytes(body, "previous_response_id"); prev.Type == gjson.String && prev.Str != "" {
		return prev.Str, true
	}
	return "", false
}

// NewUsageParser ignores stream for count_tokens, which never streams.
func (responsesProtocol) NewUsageParser(op Operation, stream bool) UsageParser {
	if op == CountTokens {
		return newUsageParser(false, observeResponsesCount)
	}
	return newUsageParser(stream, observeResponses)
}

// observeResponses reads a response object or a stream event. The response
// id comes from the first response object seen (response.created in a
// stream); usage comes from the terminal event, or from a top-level "usage"
// as in a non-streamed response.
func observeResponses(st *usageState, _ string, obj gjson.Result) {
	normalize := func(u gjson.Result) Usage { return openAIUsage(u, "input", "output") }
	typ := obj.Get("type").Str
	if resp := obj.Get("response"); resp.IsObject() {
		if id := resp.Get("id"); st.id == "" && id.Type == gjson.String {
			st.id = id.Str
		}
		switch typ {
		case "response.completed", "response.incomplete", "response.failed", "response.cancelled":
			st.set(resp.Get("usage"), normalize)
		}
	}
	if id := obj.Get("id"); st.id == "" && id.Type == gjson.String {
		st.id = id.Str
	}
	st.set(obj.Get("usage"), normalize)
	if typ == "response.failed" || typ == "error" {
		st.errorEvent = true
	}
}

// observeResponsesCount reads a responses input_tokens count response:
// {"object": "response.input_tokens", "input_tokens": n}.
func observeResponsesCount(st *usageState, _ string, obj gjson.Result) {
	if obj.Get("input_tokens").Type != gjson.Number {
		return
	}
	st.set(obj, func(u gjson.Result) Usage { return Usage{Input: num(u.Get("input_tokens"))} })
}

func (responsesProtocol) ErrorBody(_ int, code, msg string) []byte { return openAIErrorBody(code, msg) }

// ResponsesEvent contains only the fields the relay needs to route a create
// or account for an upstream event. The original message is forwarded.
type ResponsesEvent struct {
	Type, StreamID, ResponseID string
	Terminal, Failed           bool
	Status                     int
	Error                      string // the error object of a failed response, as sent
	Usage                      Usage
}

// BelongsToTurn distinguishes Responses events and lane-specific extensions
// from connection-level notifications such as provider heartbeats.
func (e ResponsesEvent) BelongsToTurn() bool {
	return e.StreamID != "" || e.ResponseID != "" || e.Type == "error" || strings.HasPrefix(e.Type, "response.")
}

func ReadResponsesEvent(data []byte) ResponsesEvent {
	e := ResponsesEvent{
		Type:       gjson.GetBytes(data, "type").Str,
		StreamID:   gjson.GetBytes(data, "stream_id").Str,
		ResponseID: gjson.GetBytes(data, "response.id").Str,
	}
	switch e.Type {
	case "error", "response.failed", "response.incomplete", "response.completed", "response.cancelled":
		e.Terminal = true
		switch e.Type {
		case "error":
			e.Failed, e.Error = true, gjson.GetBytes(data, "error").Raw
		case "response.failed":
			e.Failed, e.Error = true, gjson.GetBytes(data, "response.error").Raw
		}
		e.Status = int(gjson.GetBytes(data, "status").Int())
		var st usageState
		observeResponses(&st, "", gjson.ParseBytes(data))
		e.Usage = st.usage
	}
	return e
}

func ResponsesSocketError(status int, code, message, streamID string) []byte {
	event := map[string]any{
		"type": "error", "status": status,
		"error": map[string]string{"type": "verbatim_error", "code": code, "message": message},
	}
	if streamID != "" {
		event["stream_id"] = streamID
	}
	b, _ := json.Marshal(event)
	return b
}
