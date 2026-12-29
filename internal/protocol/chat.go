package protocol

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"net/http"

	"github.com/tidwall/gjson"
)

// chatProtocol is OpenAI Chat Completions.
type chatProtocol struct{ bodyModel }

func (chatProtocol) ID() ID { return Chat }

func (chatProtocol) Match(method, path string) (Operation, bool) {
	if method == http.MethodPost && path == "/v1/chat/completions" {
		return Create, true
	}
	return "", false
}

func (chatProtocol) Suffix(Operation, string, string) string { return "/chat/completions" }

func (chatProtocol) ModelsPath(after string) string { return openAIModelsPath(after) }

func (chatProtocol) DefaultHeaders(http.Header) {}

func (chatProtocol) PrefixHash(body []byte) ([sha256.Size]byte, bool) {
	root, ok := parseObjectUnsafe(body)
	if !ok {
		return [sha256.Size]byte{}, false
	}
	var messages gjson.Result
	root.ForEach(func(k, v gjson.Result) bool {
		if k.Str == "messages" {
			messages = v
			return false
		}
		return true
	})
	var sys, user gjson.Result
	if messages.IsArray() {
		messages.ForEach(func(_, m gjson.Result) bool {
			r := m.Get("role")
			if r.Type != gjson.String {
				return true
			}
			switch r.Str {
			case "system", "developer":
				if !sys.Exists() {
					sys = m
				}
			case "user":
				if !user.Exists() {
					user = m
				}
			}
			return !(sys.Exists() && user.Exists())
		})
	}
	return hashPrefix(Chat, sys, user)
}

func (chatProtocol) ContinuationRef([]byte) (string, bool) { return "", false }

func (chatProtocol) NewUsageParser(_ Operation, stream bool) UsageParser {
	return newUsageParser(stream, observeChat, prefilterChat)
}

func prefilterChat(st *usageState, _, data []byte) bool {
	if st.id == "" || bytes.Contains(data, []byte(`"error"`)) || hasNonNullField(data, []byte(`"usage"`)) {
		return true
	}
	return !sameUniqueStringField(data, []byte(`"id"`), st.id)
}

// hasNonNullField reports whether data contains key followed by a colon and a
// value other than literal null.
func hasNonNullField(data, key []byte) bool {
	for i := 0; i < len(data); {
		j := bytes.Index(data[i:], key)
		if j < 0 {
			return false
		}
		p := skipJSONSpace(data, i+j+len(key))
		if p >= len(data) || data[p] != ':' {
			i += j + len(key)
			continue
		}
		p = skipJSONSpace(data, p+1)
		if p+4 <= len(data) && string(data[p:p+4]) == "null" && (p+4 == len(data) || !isJSONIdent(data[p+4])) {
			i = p + 4
			continue
		}
		return true
	}
	return false
}

// sameUniqueStringField reports whether key is absent from data, or appears
// exactly once with an unescaped JSON string value equal to want. Any
// ambiguity returns false so the caller falls back to full JSON parsing.
func sameUniqueStringField(data, key []byte, want string) bool {
	j := bytes.Index(data, key)
	if j < 0 {
		return true
	}
	// If key appears more than once (e.g. nested tool_calls[].id), fall back.
	if bytes.Contains(data[j+len(key):], key) {
		return false
	}
	p := skipJSONSpace(data, j+len(key))
	if p >= len(data) || data[p] != ':' {
		return false
	}
	p = skipJSONSpace(data, p+1)
	if p >= len(data) || data[p] != '"' {
		return false
	}
	p++
	if p+len(want) >= len(data) || data[p+len(want)] != '"' {
		return false
	}
	if string(data[p:p+len(want)]) != want {
		return false
	}
	return bytes.IndexByte(data[p:p+len(want)], '\\') < 0
}

func skipJSONSpace(b []byte, i int) int {
	for i < len(b) && (b[i] == ' ' || b[i] == '\t' || b[i] == '\r' || b[i] == '\n') {
		i++
	}
	return i
}

func isJSONIdent(c byte) bool {
	return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '_'
}

// observeChat reads a completion object or a stream chunk. In a stream the
// last chunk with a non-null usage wins; it usually has "choices": [] and
// arrives just before [DONE].
func observeChat(st *usageState, _ []byte, obj gjson.Result) {
	if id := obj.Get("id"); id.Type == gjson.String {
		st.id = id.Str
	}
	st.set(obj.Get("usage"), func(u gjson.Result) Usage { return openAIUsage(u, "prompt", "completion") })
	if obj.Get("error").Type != gjson.Null {
		st.errorEvent = true
	}
}

// openAIUsage normalizes a Chat Completions usage object (in "prompt", out
// "completion") or a Responses one (in "input", out "output"). The prompt
// count includes cached and cache-written tokens, which are subtracted when
// the details object reports them (docs/usage-and-pricing.md).
func openAIUsage(u gjson.Result, in, out string) Usage {
	r := Usage{
		Output:    num(u.Get(out + "_tokens")),
		Reasoning: num(u.Get(out + "_tokens_details.reasoning_tokens")),
	}
	prompt := num(u.Get(in + "_tokens"))
	details := u.Get(in + "_tokens_details")
	switch {
	case details.IsObject():
		r.CacheRead = num(details.Get("cached_tokens"))
		r.CacheWrite = num(details.Get("cache_write_tokens"))
		if prompt != nil {
			r.Input = new(*prompt - valueOr0(r.CacheRead) - valueOr0(r.CacheWrite))
		}
	case u.Get("prompt_cache_hit_tokens").Type == gjson.Number:
		// DeepSeek dialect: cache hits are reported beside the prompt count.
		r.CacheRead = num(u.Get("prompt_cache_hit_tokens"))
		if prompt != nil {
			r.Input = new(*prompt - *r.CacheRead)
		}
	default:
		r.Input = prompt
	}
	return r
}

func valueOr0(p *int64) int64 {
	if p == nil {
		return 0
	}
	return *p
}

func (chatProtocol) ErrorBody(_ int, code, msg string) []byte { return openAIErrorBody(code, msg) }

// openAIErrorBody is the error shape of Chat Completions and Responses.
func openAIErrorBody(code, msg string) []byte {
	type detail struct {
		Message string `json:"message"`
		Type    string `json:"type"`
		Code    string `json:"code"`
	}
	b, _ := json.Marshal(struct {
		Error detail `json:"error"`
	}{detail{msg, "verbatim_error", code}})
	return b
}
