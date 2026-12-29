package protocol

import (
	"bytes"
	"crypto/sha256"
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
// the model and the method, /v1beta/models/{model}:{method} or the same under
// /v1, and a request streams when its method is streamGenerateContent; the
// body carries neither. Body fields are read in the camelCase spelling the
// SDKs send.
type geminiProtocol struct{}

// geminiPath splits a request path into its model and method. The method
// follows the last colon, since a model name may hold one itself.
func geminiPath(path string) (model, method string, ok bool) {
	rest, ok := strings.CutPrefix(path, "/v1beta/models/")
	if !ok {
		rest, ok = strings.CutPrefix(path, "/v1/models/")
	}
	if !ok {
		return "", "", false
	}
	model, method, ok = strings.CutLast(rest, ":")
	if !ok || !geminiModelOK(model) {
		return "", "", false
	}
	return model, method, true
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
	switch _, m, _ := geminiPath(path); m {
	case "generateContent", "streamGenerateContent":
		return Create, true
	case "countTokens":
		return CountTokens, true
	}
	return "", false
}

// Suffix is the client's path, API version included, with the upstream model
// in place of its own.
func (geminiProtocol) Suffix(_ Operation, path, model string) string {
	_, method, _ := geminiPath(path)
	version, _, _ := strings.Cut(path, "/models/")
	return (&url.URL{Path: version + "/models/" + model + ":" + method}).EscapedPath()
}

func (geminiProtocol) ModelsPath(after string) string {
	q := url.Values{"pageSize": {"1000"}}
	if after != "" {
		q.Set("pageToken", after)
	}
	return "/v1beta/models?" + q.Encode()
}

func (geminiProtocol) Inspect(path string, _ []byte, _ string) RequestMeta {
	model, method, ok := geminiPath(path)
	if !ok {
		return RequestMeta{ModelErr: errors.New("request path names no model")}
	}
	return RequestMeta{
		Model:  model,
		Stream: method == "streamGenerateContent",
	}
}

func (geminiProtocol) Model(path string, _ []byte, _ string) (string, error) {
	model, _, ok := geminiPath(path)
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
	_, method, _ := geminiPath(path)
	return method == "streamGenerateContent"
}

func (geminiProtocol) DefaultHeaders(http.Header) {}

// PrefixHash reads the request inside generateContentRequest when a
// countTokens body wraps it, so that the count hashes like the request it
// counts. A content without a role is a user's.
func (geminiProtocol) PrefixHash(body []byte) ([sha256.Size]byte, bool) {
	root, ok := parseObjectUnsafe(body)
	if !ok {
		return [sha256.Size]byte{}, false
	}
	var wrapped, sys, contents gjson.Result
	var seenWrapped, seenSys, seenContents bool
	root.ForEach(func(k, v gjson.Result) bool {
		switch k.Str {
		case "generateContentRequest":
			if !seenWrapped {
				wrapped, seenWrapped = v, true
			}
		case "systemInstruction":
			if !seenSys {
				sys, seenSys = v, true
			}
		case "contents":
			if !seenContents {
				contents, seenContents = v, true
			}
		}
		return !(seenWrapped && seenSys && seenContents)
	})
	if wrapped.IsObject() {
		sys, contents = gjson.Result{}, gjson.Result{}
		seenSys, seenContents = false, false
		wrapped.ForEach(func(k, v gjson.Result) bool {
			switch k.Str {
			case "systemInstruction":
				if !seenSys {
					sys, seenSys = v, true
				}
			case "contents":
				if !seenContents {
					contents, seenContents = v, true
				}
			}
			return !(seenSys && seenContents)
		})
	}
	var user gjson.Result
	if contents.IsArray() {
		contents.ForEach(func(_, c gjson.Result) bool {
			if role := c.Get("role"); !role.Exists() || role.Str == "user" {
				user = c
				return false
			}
			return true
		})
	}
	return hashPrefix(Gemini, sys, user)
}

func (geminiProtocol) ContinuationRef([]byte) (string, bool) { return "", false }

// NewUsageParser ignores stream for countTokens, which never streams.
func (geminiProtocol) NewUsageParser(op Operation, stream bool) UsageParser {
	if op == CountTokens {
		return newUsageParser(false, observeGeminiCount, nil)
	}
	return newUsageParser(stream, observeGemini, prefilterGemini)
}

func prefilterGemini(_ *usageState, _, data []byte) bool {
	return bytes.Contains(data, []byte(`"usageMetadata"`)) ||
		bytes.Contains(data, []byte(`"responseId"`)) ||
		bytes.Contains(data, []byte(`"error"`))
}

// observeGemini reads a GenerateContentResponse: a whole body, a stream
// event, or each element of the JSON array that a stream requested without
// alt=sse arrives as. Every chunk of a stream reports the usage so far, so
// the last one wins.
func observeGemini(st *usageState, event []byte, obj gjson.Result) {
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
func observeGeminiCount(st *usageState, _ []byte, obj gjson.Result) {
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
