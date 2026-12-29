package protocol

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"net/url"
	"slices"
	"strings"
	"unsafe"

	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

// bodyModel implements the request-body questions shared by the protocols
// that carry the model name and the stream flag in the JSON body.
type bodyModel struct{}

// parseObjectUnsafe wraps body as a zero-copy gjson.Result for read-only
// scanning within a single call. Callers must clone any string extracted from
// the result before returning so no reference to body escapes.
func parseObjectUnsafe(body []byte) (gjson.Result, bool) {
	if len(body) == 0 {
		return gjson.Result{}, false
	}
	root := gjson.Parse(unsafe.String(unsafe.SliceData(body), len(body)))
	return root, root.IsObject()
}

func parseModelResult(m gjson.Result) (string, error) {
	switch {
	case !m.Exists():
		return "", errors.New(`request body has no "model" field`)
	case m.Type != gjson.String:
		return "", fmt.Errorf(`request body "model" must be a string, got %s`, m.Raw)
	case m.Str == "":
		return "", errors.New(`request body "model" is empty`)
	}
	return strings.Clone(m.Str), nil
}

func (bodyModel) Inspect(_ string, body []byte, _ string) RequestMeta {
	root, ok := parseObjectUnsafe(body)
	if !ok {
		return RequestMeta{ModelErr: errors.New(`request body has no "model" field`)}
	}
	var modelRes, streamRes gjson.Result
	var seenModel, seenStream bool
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
		}
		return !(seenModel && seenStream)
	})
	model, err := parseModelResult(modelRes)
	return RequestMeta{
		Model:    model,
		ModelErr: err,
		Stream:   streamRes.Type == gjson.True,
	}
}

func (bodyModel) Model(_ string, body []byte, _ string) (string, error) {
	return parseModelResult(gjson.GetBytes(body, "model"))
}

func (bodyModel) SetModel(body []byte, _, model string) ([]byte, error) {
	out, err := sjson.SetBytes(body, "model", model)
	if err != nil {
		return nil, fmt.Errorf("set model: %w", err)
	}
	return out, nil
}

func (bodyModel) Stream(_ string, body []byte, _ string) bool {
	return gjson.GetBytes(body, "stream").Type == gjson.True
}

// hashPrefix computes the SHA-256 of the affinity hash input described in
// docs/affinity.md: the protocol id, the system field, and the first user
// message, as the exact bytes the client sent, separated by NUL bytes.
func hashPrefix(id ID, system, user gjson.Result) ([sha256.Size]byte, bool) {
	if !user.Exists() {
		return [sha256.Size]byte{}, false
	}
	h := sha256.New()
	var nul [1]byte
	_, _ = io.WriteString(h, string(id))
	_, _ = h.Write(nul[:])
	_, _ = io.WriteString(h, system.Raw)
	_, _ = h.Write(nul[:])
	_, _ = io.WriteString(h, user.Raw)
	var sum [sha256.Size]byte
	h.Sum(sum[:0])
	return sum, true
}

// firstWithRole returns the first element of the array list whose "role" is
// one of roles.
func firstWithRole(list gjson.Result, roles ...string) gjson.Result {
	var found gjson.Result
	if !list.IsArray() {
		return found
	}
	list.ForEach(func(_, m gjson.Result) bool {
		if r := m.Get("role"); r.Type == gjson.String && slices.Contains(roles, r.Str) {
			found = m
			return false
		}
		return true
	})
	return found
}

// openAIModelsPath is the OpenAI-style model list path. OpenAI does not page
// it; an OpenAI-compatible relay that does takes after_id like Anthropic.
func openAIModelsPath(after string) string {
	if after == "" {
		return "/models"
	}
	return "/models?after_id=" + url.QueryEscape(after)
}

// ModelList reads one page of a provider's model list. An OpenAI- or
// Anthropic-style list has its ids in data[].id, and as the next cursor the
// last_id when has_more is true (Anthropic always pages, OpenAI-compatible
// relays sometimes). A Gemini-style list has them in models[].name, as
// "models/{id}" from Google and as the bare id from some relays, and its next
// cursor in nextPageToken. ids is nil when the body is neither, and non-nil
// (possibly empty) when it is a list.
func ModelList(body []byte) (ids []string, next string) {
	if !gjson.ValidBytes(body) {
		return nil, ""
	}
	root := gjson.ParseBytes(body)
	ids = []string{}
	if list := root.Get("data"); list.IsArray() {
		for _, m := range list.Array() {
			if id := m.Get("id"); id.Type == gjson.String && id.Str != "" {
				ids = append(ids, id.Str)
			}
		}
		if root.Get("has_more").Type == gjson.True {
			next = root.Get("last_id").Str
		}
		return ids, next
	}
	list := root.Get("models")
	if !list.IsArray() {
		return nil, ""
	}
	for _, m := range list.Array() {
		if id := strings.TrimPrefix(m.Get("name").Str, "models/"); id != "" {
			ids = append(ids, id)
		}
	}
	return ids, root.Get("nextPageToken").Str
}
