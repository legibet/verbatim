package protocol

import (
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strings"

	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

// bodyModel implements the request-body questions shared by the protocols
// that carry the model name and the stream flag in the JSON body.
type bodyModel struct{}

func (bodyModel) Model(_ string, body []byte, _ string) (string, error) {
	m := gjson.GetBytes(body, "model")
	switch {
	case !m.Exists():
		return "", errors.New(`request body has no "model" field`)
	case m.Type != gjson.String:
		return "", fmt.Errorf(`request body "model" must be a string, got %s`, m.Raw)
	case m.Str == "":
		return "", errors.New(`request body "model" is empty`)
	}
	return m.Str, nil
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

// hashPrefix lays out the affinity hash input described in docs/affinity.md:
// the protocol id, the system field, and the first user message, as the exact
// bytes the client sent, separated by NUL bytes.
func hashPrefix(id ID, system, user gjson.Result) ([]byte, bool) {
	if !user.Exists() {
		return nil, false
	}
	b := make([]byte, 0, len(id)+len(system.Raw)+len(user.Raw)+2)
	b = append(b, id...)
	b = append(b, 0)
	b = append(b, system.Raw...)
	b = append(b, 0)
	b = append(b, user.Raw...)
	return b, true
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
