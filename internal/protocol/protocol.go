// Package protocol is the only place that knows protocol-specific JSON paths
// and URL layouts. It answers a fixed set of questions about a request or
// response body and contains no translation logic of any kind.
package protocol

import (
	"crypto/sha256"
	"net/http"
)

type ID string

const (
	Chat      ID = "chat"
	Responses ID = "responses"
	Anthropic ID = "anthropic"
	Images    ID = "images"
	Gemini    ID = "gemini"
)

// Operation is what a request asks of the upstream (docs/forwarding.md).
type Operation string

const (
	Create      Operation = "create"
	CountTokens Operation = "count_tokens"
	Search      Operation = "search"   // Codex's standalone web search, /alpha/search
	Generate    Operation = "generate" // images/generations
	Edit        Operation = "edit"     // images/edits
)

// Auxiliary reports whether op is count_tokens or search, which serve the
// create requests of a session: they follow a pin but never create or move
// one, never feed the breaker, and are neither priced nor aggregated as usage.
func (op Operation) Auxiliary() bool { return op == CountTokens || op == Search }

// Usage is the normalized token accounting of one response
// (docs/usage-and-pricing.md). A nil field means the provider did not report
// it; nothing is estimated.
type Usage struct {
	Input        *int64 // uncached input tokens
	CacheRead    *int64
	CacheWrite   *int64 // all cache writes
	CacheWrite1h *int64 // subset written with a 1-hour TTL (Anthropic only)
	Output       *int64 // includes reasoning
	Reasoning    *int64 // subset of Output, when reported
	InputImage   *int64 // image tokens, subset of Input (images only)
	OutputImage  *int64 // image tokens, subset of Output (images only)
	Raw          []byte // the provider's usage object exactly as received
}

// UsageParser observes a committed response body incrementally. Write must
// never block and must swallow its own errors; a parse failure leaves the
// result empty, it never affects forwarding.
type UsageParser interface {
	Write(p []byte)
	// Usage returns the last usage object seen, normalized; ok is false when
	// none was seen.
	Usage() (u Usage, ok bool)
	// ResponseID is the id of the response object, if the protocol has one
	// (Responses: "id" of the response; Anthropic: message "id"; Chat: "id").
	ResponseID() string
	// ErrorEvent reports whether an error object or event was seen inside
	// the body (outcome upstream_error_event).
	ErrorEvent() bool
}

// RequestMeta holds the request fields verbatim inspects before dispatch.
type RequestMeta struct {
	Model           string
	ModelErr        error
	Stream          bool
	ContinuationRef string
}

// Protocol describes one wire protocol. Implementations are stateless.
type Protocol interface {
	ID() ID
	// Match recognizes an inbound request path.
	Match(method, path string) (op Operation, ok bool)
	// Suffix is the path appended to an endpoint's base_url for an operation.
	// base_url is what the protocol's official SDK takes as its base URL, so
	// the suffix carries the version for anthropic and gemini but not for the
	// OpenAI protocols, whose SDK base URL already ends in /v1. path is the
	// client's request path and model the upstream model name; only gemini,
	// whose paths name the model and the method, reads them.
	Suffix(op Operation, path, model string) string
	// ModelsPath is the path and query of one page of the provider's model
	// list, appended to base_url: the first page when after is empty, else
	// the page after the cursor ModelList returned. Protocols whose lists
	// are paged ask for the largest page they allow.
	ModelsPath(after string) string
	// Inspect reads the model name, stream flag, and continuation reference
	// of a request in one pass.
	Inspect(path string, body []byte, contentType string) RequestMeta
	// Model extracts the model name from a request: from its path for
	// gemini, from its body otherwise. contentType is the request's
	// Content-Type, which tells a multipart body (images).
	Model(path string, body []byte, contentType string) (string, error)
	// SetModel rewrites the model name in the body in place (a point update;
	// nothing else in the body changes). The name in a gemini path is
	// rewritten by Suffix.
	SetModel(body []byte, contentType, model string) ([]byte, error)
	// Stream reports whether the request asks for a streamed response.
	Stream(path string, body []byte, contentType string) bool
	// DefaultHeaders adds the headers the protocol requires when the client
	// did not send them (anthropic-version only).
	DefaultHeaders(h http.Header)
	// PrefixHash returns the SHA-256 of the protocol id, the system field,
	// and the first user-role message as exact bytes sent (docs/affinity.md);
	// ok is false when there is no user message.
	PrefixHash(body []byte) (sum [sha256.Size]byte, ok bool)
	// ContinuationRef returns a server-side state reference the request
	// continues from (Responses previous_response_id).
	ContinuationRef(body []byte) (id string, ok bool)
	NewUsageParser(op Operation, stream bool) UsageParser
	// ErrorBody renders a verbatim-generated error in the native shape
	// (docs/forwarding.md). status is the HTTP status it is sent with.
	ErrorBody(status int, code, msg string) []byte
}

// All lists the protocols verbatim serves, in a fixed order.
var All = []Protocol{chatProtocol{}, responsesProtocol{}, anthropicProtocol{}, imagesProtocol{}, geminiProtocol{}}

// Lookup returns the protocol with the given id, or nil.
func Lookup(id ID) Protocol {
	for _, p := range All {
		if p.ID() == id {
			return p
		}
	}
	return nil
}

// MatchPath identifies the protocol and operation of an inbound request.
func MatchPath(method, path string) (p Protocol, op Operation, ok bool) {
	for _, p := range All {
		if op, ok := p.Match(method, path); ok {
			return p, op, true
		}
	}
	return nil, "", false
}
