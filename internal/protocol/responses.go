package protocol

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"net/http"
	"strings"

	"github.com/tidwall/gjson"
)

// responsesProtocol is the OpenAI Responses API: creating a response, and
// the standalone web search Codex calls for models that get no hosted tools.
type responsesProtocol struct{ bodyModel }

func (responsesProtocol) ID() ID { return Responses }

func (responsesProtocol) Match(method, path string) (Operation, bool) {
	if method != http.MethodPost {
		return "", false
	}
	switch path {
	case "/v1/responses":
		return Create, true
	case "/v1/alpha/search":
		return Search, true
	}
	return "", false
}

func (responsesProtocol) Suffix(op Operation, _, _ string) string {
	if op == Search {
		return "/alpha/search"
	}
	return "/responses"
}

func (responsesProtocol) ModelsPath(after string) string { return openAIModelsPath(after) }

func (responsesProtocol) DefaultHeaders(http.Header) {}

func (responsesProtocol) Inspect(_ string, body []byte, _ string) RequestMeta {
	root, ok := parseObjectUnsafe(body)
	if !ok {
		return RequestMeta{ModelErr: errors.New(`request body has no "model" field`)}
	}
	var modelRes, streamRes, prevRes gjson.Result
	var seenModel, seenStream, seenPrev bool
	root.ForEach(func(k, v gjson.Result) bool {
		switch k.Str {
		case "model":
			if !seenModel {
				modelRes, seenModel = v, true
			}
		case "stream":
			if !seenStream {
				streamRes, seenStream = v, true
			}
		case "previous_response_id":
			if !seenPrev {
				prevRes, seenPrev = v, true
			}
		}
		return !(seenModel && seenStream && seenPrev)
	})
	model, err := parseModelResult(modelRes)
	var cont string
	if prevRes.Type == gjson.String && prevRes.Str != "" {
		cont = strings.Clone(prevRes.Str)
	}
	return RequestMeta{
		Model:           model,
		ModelErr:        err,
		Stream:          streamRes.Type == gjson.True,
		ContinuationRef: cont,
	}
}

func (responsesProtocol) PrefixHash(body []byte) ([sha256.Size]byte, bool) {
	root, ok := parseObjectUnsafe(body)
	if !ok {
		return [sha256.Size]byte{}, false
	}
	var sys, input gjson.Result
	var seenSys, seenInput bool
	root.ForEach(func(k, v gjson.Result) bool {
		switch k.Str {
		case "instructions":
			if !seenSys {
				sys, seenSys = v, true
			}
		case "input":
			if !seenInput {
				input, seenInput = v, true
			}
		}
		return !(seenSys && seenInput)
	})
	user := input
	if user.Type != gjson.String {
		user = firstWithRole(user, "user")
	}
	return hashPrefix(Responses, sys, user)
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

func (responsesProtocol) NewUsageParser(_ Operation, stream bool) UsageParser {
	return newUsageParser(stream, observeResponses, prefilterResponses)
}

func prefilterResponses(st *usageState, event, data []byte) bool {
	if st.id == "" {
		return true
	}
	switch string(event) {
	case "error", "response.completed", "response.incomplete", "response.failed", "response.cancelled":
		return true
	}
	return bytes.Contains(data, []byte(`"usage"`)) ||
		bytes.Contains(data, []byte(`"error"`)) ||
		bytes.Contains(data, []byte("response.completed")) ||
		bytes.Contains(data, []byte("response.incomplete")) ||
		bytes.Contains(data, []byte("response.failed")) ||
		bytes.Contains(data, []byte("response.cancelled"))
}

// observeResponses reads a response object or a stream event. The response
// id comes from the first response object seen (response.created in a
// stream); usage comes from the terminal event, or from a top-level "usage"
// as in a non-streamed response.
func observeResponses(st *usageState, _ []byte, obj gjson.Result) {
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

func isTerminalResponsesType(typ string) bool {
	switch typ {
	case "error", "response.failed", "response.incomplete", "response.completed", "response.cancelled":
		return true
	}
	return false
}

func ReadResponsesEvent(data []byte) ResponsesEvent {
	root, ok := parseObjectUnsafe(data)
	if !ok {
		return ResponsesEvent{}
	}
	var typeRes, streamRes, respRes, errRes, statusRes gjson.Result
	var seenType, seenStream, seenResp, seenErr, seenStatus bool
	root.ForEach(func(k, v gjson.Result) bool {
		switch k.Str {
		case "type":
			if !seenType {
				typeRes, seenType = v, true
			}
		case "stream_id":
			if !seenStream {
				streamRes, seenStream = v, true
			}
		case "response":
			if !seenResp {
				respRes, seenResp = v, true
			}
		case "error":
			if !seenErr {
				errRes, seenErr = v, true
			}
		case "status":
			if !seenStatus {
				statusRes, seenStatus = v, true
			}
		}
		if seenType && seenStream && seenResp {
			if !isTerminalResponsesType(typeRes.Str) || (seenErr && seenStatus) {
				return false
			}
		}
		return true
	})
	e := ResponsesEvent{
		Type:       strings.Clone(typeRes.Str),
		StreamID:   strings.Clone(streamRes.Str),
		ResponseID: strings.Clone(respRes.Get("id").Str),
	}
	if isTerminalResponsesType(e.Type) {
		e.Terminal = true
		switch e.Type {
		case "error":
			e.Failed, e.Error = true, strings.Clone(errRes.Raw)
		case "response.failed":
			e.Failed, e.Error = true, strings.Clone(respRes.Get("error").Raw)
		}
		e.Status = int(statusRes.Int())
		var st usageState
		observeResponses(&st, nil, root)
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
