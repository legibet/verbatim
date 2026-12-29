package protocol

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"

	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

// geminiProtocol is the Gemini API's generateContent family. Its paths name
// the model and the method, /v1/models/{model}:{method} or
// /v1beta/models/{model}:{method}, and a request streams when its method is
// streamGenerateContent; the body carries neither. Body fields are read in
// the camelCase spelling the SDKs send.
type geminiProtocol struct{}

var geminiModelsPrefixes = [...]string{"/v1beta/models/", "/v1/models/"}

// geminiPath splits a request path into its version prefix, model, and method.
// The method follows the last colon, since a model name may hold one itself.
func geminiPath(path string) (prefix, model, method string, ok bool) {
	var rest string
	for _, p := range geminiModelsPrefixes {
		if r, matched := strings.CutPrefix(path, p); matched {
			prefix, rest, ok = p, r, true
			break
		}
	}
	if !ok {
		return "", "", "", false
	}
	model, method, ok = strings.CutLast(rest, ":")
	if !ok || !geminiModelOK(model) {
		return "", "", "", false
	}
	return prefix, model, method, true
}

// geminiModelOK reports whether a model name can go into a request path: an
// empty, "." or ".." segment would address something else upstream.
func geminiModelOK(model string) bool {
	for segment := range strings.SplitSeq(model, "/") {
		if segment == "" || segment == "." || segment == ".." {
			return false
		}
	}
	return true
}

func (geminiProtocol) ID() ID { return Gemini }

func (geminiProtocol) Match(method, path string) (Operation, bool) {
	if method != http.MethodPost {
		return "", false
	}
	switch _, _, m, _ := geminiPath(path); m {
	case "generateContent", "streamGenerateContent":
		return Create, true
	case "countTokens":
		return CountTokens, true
	}
	return "", false
}

// Suffix is the client's path with the upstream model in place of its own.
func (geminiProtocol) Suffix(_ Operation, path, model string) string {
	prefix, _, method, _ := geminiPath(path)
	return (&url.URL{Path: prefix + model + ":" + method}).EscapedPath()
}

func (geminiProtocol) ModelsPath(after string) string {
	q := url.Values{"pageSize": {"1000"}}
	if after != "" {
		q.Set("pageToken", after)
	}
	return "/v1beta/models?" + q.Encode()
}

func (geminiProtocol) Model(path string, _ []byte, _ string) (string, error) {
	_, model, _, ok := geminiPath(path)
	if !ok {
		return "", errors.New("request path names no model")
	}
	return model, nil
}

// SetModel rewrites the one model name the API checks in a body:
// generateContentRequest.model of a countTokens request, which must name the
// model in the path. A top-level "model" is ignored by the API in favor of
// the path and stays as sent. It refuses an upstream model that cannot go
// into the path, which a wildcard target can build from a client model that
// can.
func (geminiProtocol) SetModel(body []byte, _, model string) ([]byte, error) {
	if !geminiModelOK(model) {
		return nil, fmt.Errorf("upstream model %q has an empty or dot path segment", model)
	}
	const path = "generateContentRequest.model"
	if !gjson.GetBytes(body, path).Exists() {
		return body, nil
	}
	out, err := sjson.SetBytes(body, path, "models/"+model)
	if err != nil {
		return nil, fmt.Errorf("set model: %w", err)
	}
	return out, nil
}

func (geminiProtocol) Stream(path string, _ []byte, _ string) bool {
	_, _, method, _ := geminiPath(path)
	return method == "streamGenerateContent"
}

func (geminiProtocol) DefaultHeaders(http.Header) {}

// PrefixForHash reads the request inside generateContentRequest when a
// countTokens body wraps it, so that the count hashes like the request it
// counts. A content without a role is a user's.
func (geminiProtocol) PrefixForHash(body []byte) ([]byte, bool) {
	req := gjson.ParseBytes(body)
	if wrapped := req.Get("generateContentRequest"); wrapped.IsObject() {
		req = wrapped
	}
	var user gjson.Result
	if contents := req.Get("contents"); contents.IsArray() {
		contents.ForEach(func(_, c gjson.Result) bool {
			if role := c.Get("role"); !role.Exists() || role.Str == "user" {
				user = c
				return false
			}
			return true
		})
	}
	return hashPrefix(Gemini, req.Get("systemInstruction"), user)
}

func (geminiProtocol) ContinuationRef([]byte) (string, bool) { return "", false }

// NewUsageParser ignores stream for countTokens, which never streams.
func (geminiProtocol) NewUsageParser(op Operation, stream bool) UsageParser {
	if op == CountTokens {
		return newUsageParser(false, observeGeminiCount)
	}
	return newUsageParser(stream, observeGemini)
}

// observeGemini reads a GenerateContentResponse: a whole body, a stream
// event, or each element of the JSON array that a stream requested without
// alt=sse arrives as. Every chunk of a stream reports the usage so far, so
// the last one wins.
func observeGemini(st *usageState, event string, obj gjson.Result) {
	if obj.IsArray() {
		obj.ForEach(func(_, chunk gjson.Result) bool {
			observeGemini(st, event, chunk)
			return true
		})
		return
	}
	if id := obj.Get("responseId"); id.Type == gjson.String {
		st.id = id.Str
	}
	st.set(obj.Get("usageMetadata"), geminiUsage)
	if obj.Get("error").Type != gjson.Null {
		st.errorEvent = true
	}
}

// geminiUsage normalizes usageMetadata, whose total is the sum of four
// separate counts: the prompt, which includes the cached tokens; the tool-use
// prompt, what a built-in tool fed the model; the candidates; and the
// thoughts (docs/usage-and-pricing.md).
func geminiUsage(u gjson.Result) Usage {
	r := Usage{
		CacheRead: num(u.Get("cachedContentTokenCount")),
		Reasoning: num(u.Get("thoughtsTokenCount")),
	}
	if prompt := num(u.Get("promptTokenCount")); prompt != nil {
		r.Input = new(*prompt - valueOr0(r.CacheRead) + u.Get("toolUsePromptTokenCount").Int())
	}
	if candidates := num(u.Get("candidatesTokenCount")); candidates != nil || r.Reasoning != nil {
		r.Output = new(valueOr0(candidates) + valueOr0(r.Reasoning))
	}
	return r
}

// observeGeminiCount reads a countTokens response: {"totalTokens": n}.
func observeGeminiCount(st *usageState, _ string, obj gjson.Result) {
	if obj.Get("totalTokens").Type != gjson.Number {
		return
	}
	st.set(obj, func(u gjson.Result) Usage { return Usage{Input: num(u.Get("totalTokens"))} })
}

// ErrorBody is the Google API error shape. Its code is the HTTP status and
// its status that code's canonical name, so verbatim's own code goes into
// the message.
func (geminiProtocol) ErrorBody(status int, code, msg string) []byte {
	name := "UNKNOWN"
	switch status {
	case http.StatusBadRequest, http.StatusRequestEntityTooLarge:
		name = "INVALID_ARGUMENT"
	case http.StatusUnauthorized:
		name = "UNAUTHENTICATED"
	case http.StatusNotFound:
		name = "NOT_FOUND"
	case http.StatusInternalServerError:
		name = "INTERNAL"
	case http.StatusBadGateway, http.StatusServiceUnavailable:
		name = "UNAVAILABLE"
	}
	type detail struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
		Status  string `json:"status"`
	}
	b, _ := json.Marshal(struct {
		Error detail `json:"error"`
	}{detail{status, code + ": " + msg, name}})
	return b
}
