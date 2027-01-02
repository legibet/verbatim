package proxy

import (
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/tidwall/gjson"
)

const geminiBody = `{"contents":[{"role":"user","parts":[{"text":"hi"}]}], "model":"models/ignored","systemInstruction":{"parts":[{"text":"Be brief."}]},"tools":[{"googleSearch":{}}]}`

const geminiEvents = "data: {\"candidates\":[{\"content\":{\"parts\":[{\"text\":\"plan\",\"thought\":true}],\"role\":\"model\"},\"index\":0}],\"usageMetadata\":{\"promptTokenCount\":100,\"totalTokenCount\":130,\"cachedContentTokenCount\":40,\"thoughtsTokenCount\":30},\"responseId\":\"r1\"}\r\n\r\n" +
	"data: {\"candidates\":[{\"content\":{\"parts\":[{\"text\":\"ok\",\"thoughtSignature\":\"c2ln\"}],\"role\":\"model\"},\"finishReason\":\"STOP\",\"index\":0}],\"usageMetadata\":{\"promptTokenCount\":100,\"candidatesTokenCount\":5,\"totalTokenCount\":135,\"cachedContentTokenCount\":40,\"thoughtsTokenCount\":30},\"responseId\":\"r1\"}\r\n\r\n"

// A gemini request names its model and method in the path: the upstream gets
// the same path with the target's model, the client's query without its key,
// the provider's key in place of the client's, and the body as sent.
func TestGeminiForwarding(t *testing.T) {
	up := newUpstream(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, geminiEvents)
	})
	g := newGateway(t, "server:\n  api_key: secret\nproviders:\n"+prov("google", "gemini", up.URL+"/base")+`
routes:
  - model: gemini-4-*
    targets: [{provider: google, model: "preview/gemini-4-*"}]
`)
	path := "/v1beta/models/gemini-4-carbon:streamGenerateContent?key=secret&alt=sse&%6bey=secret"
	res := g.post(t, path, geminiBody, "X-Goog-Api-Key", "secret", "X-Goog-Api-Client", "google-genai-sdk/1.80.0")
	if res.status != 200 || res.body != geminiEvents {
		t.Fatalf("got %d %q", res.status, res.body)
	}
	sent := up.last()
	if sent.path != "/base/v1beta/models/preview/gemini-4-carbon:streamGenerateContent" || sent.query != "alt=sse" {
		t.Errorf("upstream URL = %s?%s", sent.path, sent.query)
	}
	if sent.body != geminiBody {
		t.Errorf("upstream body:\n%s\nwant\n%s", sent.body, geminiBody)
	}
	if h := sent.header; h.Get("X-Goog-Api-Key") != "key-google" || len(h.Values("X-Goog-Api-Key")) != 1 ||
		h.Get("Authorization") != "" || h.Get("X-Goog-Api-Client") != "google-genai-sdk/1.80.0" {
		t.Errorf("upstream headers: %v", h)
	}

	row := g.row(t, res.rid)
	check := map[string][2]any{
		"protocol":       {row.Protocol, "gemini"},
		"operation":      {row.Operation, "create"},
		"client_model":   {row.ClientModel, "gemini-4-carbon"},
		"upstream_model": {deref(row.UpstreamModel), "preview/gemini-4-carbon"},
		"stream":         {row.Stream, true},
		"outcome":        {row.Outcome, "completed"},
		"input":          {deref(row.InputTokens), int64(60)},
		"cache_read":     {deref(row.CacheReadTokens), int64(40)},
		"output":         {deref(row.OutputTokens), int64(35)},
		"reasoning":      {deref(row.ReasoningTokens), int64(30)},
		"pin":            {gjson.Get(row.RoutingJSON, "pin.state").Str, "reserved"},
	}
	for name, c := range check {
		if c[0] != c[1] {
			t.Errorf("%s = %v, want %v", name, c[0], c[1])
		}
	}

	// The next turn of the conversation, as a non-streamed request, hashes to
	// the same session.
	next := strings.Replace(geminiBody, `}], "model"`, `},{"role":"model","parts":[{"text":"ok"}]},{"role":"user","parts":[{"text":"more"}]}], "model"`, 1)
	res = g.post(t, "/v1beta/models/gemini-4-carbon:generateContent", next, "Authorization", "Bearer secret")
	if state, _ := pinState(t, g, res.rid); res.status != 200 || state != "hit" {
		t.Errorf("second turn: status %d, pin %s", res.status, state)
	}
	if row := g.row(t, res.rid); row.Stream || up.last().path != "/base/v1beta/models/preview/gemini-4-carbon:generateContent" {
		t.Errorf("second turn: stream %v, upstream path %s", row.Stream, up.last().path)
	}
}

// countTokens is an auxiliary operation, and the model its body wraps
// follows the target's.
func TestGeminiCountTokens(t *testing.T) {
	up := newUpstream(t, reply(200, `{"totalTokens":8}`))
	g := newGateway(t, "providers:\n"+prov("google", "gemini", up.URL)+`
routes:
  - model: gemini-4-carbon
    targets: [{provider: google, model: carbon-preview}]
`)
	res := g.post(t, "/v1beta/models/gemini-4-carbon:countTokens",
		`{"generateContentRequest":{"model":"models/gemini-4-carbon","contents":[{"parts":[{"text":"hi"}]}]}}`)
	if res.status != 200 || res.body != `{"totalTokens":8}` {
		t.Fatalf("got %d %s", res.status, res.body)
	}
	sent := up.last()
	if sent.path != "/v1beta/models/carbon-preview:countTokens" ||
		sent.body != `{"generateContentRequest":{"model":"models/carbon-preview","contents":[{"parts":[{"text":"hi"}]}]}}` {
		t.Errorf("upstream got %s %s", sent.path, sent.body)
	}
	row := g.row(t, res.rid)
	if row.Operation != "count_tokens" || deref(row.InputTokens) != int64(8) || row.CostUSD != nil {
		t.Errorf("row: operation %s, input %v, cost %v", row.Operation, deref(row.InputTokens), deref(row.CostUSD))
	}
}

// Failover rebuilds the path for each target, and verbatim's own errors use
// the Google error shape.
func TestGeminiFailoverAndErrors(t *testing.T) {
	a := newUpstream(t, reply(429, `{"error":{"code":429,"message":"quota","status":"RESOURCE_EXHAUSTED"}}`))
	b := newUpstream(t, reply(200, `{"candidates":[],"usageMetadata":{"promptTokenCount":3,"candidatesTokenCount":1}}`))
	g := newGateway(t, "providers:\n"+prov("a", "gemini", a.URL)+prov("b", "gemini", b.URL)+`
routes:
  - model: gemini-4-carbon
    targets:
      - {provider: a, model: carbon-a}
      - {provider: b, priority: 2}
`)
	res := g.post(t, "/v1beta/models/gemini-4-carbon:generateContent", geminiBody)
	if res.status != 200 || a.last().path != "/v1beta/models/carbon-a:generateContent" || b.last().path != "/v1beta/models/gemini-4-carbon:generateContent" {
		t.Errorf("got %d, a %s, b %s", res.status, a.last().path, b.last().path)
	}
	if b.last().header.Get("X-Goog-Api-Key") != "key-b" {
		t.Errorf("second attempt's key: %v", b.last().header)
	}

	res = g.post(t, "/v1beta/models/claude-x:generateContent", geminiBody)
	if res.status != 404 || res.header.Get("X-Verbatim-Error") != "no_route" ||
		gjson.Get(res.body, "error.code").Int() != 404 || gjson.Get(res.body, "error.status").Str != "NOT_FOUND" ||
		!strings.HasPrefix(gjson.Get(res.body, "error.message").Str, "no_route: ") {
		t.Errorf("no route: got %d %v %s", res.status, res.header, res.body)
	}
	// A method verbatim does not serve is not a gemini request at all.
	if res := g.post(t, "/v1beta/models/gemini-4-carbon:embedContent", `{}`); res.status != 404 || res.header.Get("X-Verbatim-Error") != "" {
		t.Errorf("unserved method: got %d %v", res.status, res.header)
	}
}

// A wildcard target can put a dot segment into the upstream model that the
// client model does not have. That attempt fails before anything is sent.
func TestGeminiWildcardDotSegment(t *testing.T) {
	up := newUpstream(t, reply(200, `{}`))
	g := newGateway(t, "providers:\n"+prov("google", "gemini", up.URL)+`
routes:
  - model: client-*
    targets: [{provider: google, model: "preview/*"}]
`)
	res := g.post(t, "/v1beta/models/client-../m:generateContent", geminiBody)
	if res.status != 502 || up.count() != 0 {
		t.Errorf("got %d %s, upstream requests %d", res.status, res.body, up.count())
	}
	if res := g.post(t, "/v1beta/models/client-a/m:generateContent", geminiBody); res.status != 200 || up.last().path != "/v1beta/models/preview/a/m:generateContent" {
		t.Errorf("plain model: got %d, upstream path %s", res.status, up.last().path)
	}
	if res := g.post(t, "/v1/models/client-a/m:generateContent", geminiBody); res.status != 200 || up.last().path != "/v1/models/preview/a/m:generateContent" {
		t.Errorf("v1 path: got %d, upstream path %s", res.status, up.last().path)
	}
}

// A 2xx JSON error body or non-SSE JSON-array stream containing an error
// element logs outcome upstream_error_event, whereas non-2xx JSON errors stay
// completed and record the error excerpt.
func TestGeminiBodyErrorOutcome(t *testing.T) {
	tests := []struct {
		name        string
		path        string
		status      int
		body        string
		wantOutcome string
		wantError   bool
		wantOutput  int64
	}{
		{
			name:        "200 json array stream with error",
			path:        "/v1beta/models/gemini-4-carbon:streamGenerateContent",
			status:      200,
			body:        `[{"candidates":[{"content":{"parts":[{"text":"hi"}],"role":"model"},"index":0}],"usageMetadata":{"promptTokenCount":10,"candidatesTokenCount":5,"totalTokenCount":15},"responseId":"r1"},{"error":{"code":500,"message":"internal","status":"INTERNAL"}}]`,
			wantOutcome: "upstream_error_event",
			wantOutput:  5,
		},
		{
			name:        "200 json error body",
			path:        "/v1beta/models/gemini-4-carbon:generateContent",
			status:      200,
			body:        `{"error":{"code":500,"message":"internal","status":"INTERNAL"}}`,
			wantOutcome: "upstream_error_event",
		},
		{
			name:        "400 json error body",
			path:        "/v1beta/models/gemini-4-carbon:generateContent",
			status:      400,
			body:        `{"error":{"code":400,"message":"bad request","status":"INVALID_ARGUMENT"}}`,
			wantOutcome: "completed",
			wantError:   true,
		},
		{
			name:        "500 json error body",
			path:        "/v1beta/models/gemini-4-carbon:generateContent",
			status:      500,
			body:        `{"error":{"code":500,"message":"internal","status":"INTERNAL"}}`,
			wantOutcome: "completed",
			wantError:   true,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			up := newUpstream(t, reply(tc.status, tc.body))
			g := newGateway(t, "providers:\n"+prov("google", "gemini", up.URL)+`
routes:
  - model: gemini-4-carbon
    targets: [{provider: google}]
`)
			res := g.post(t, tc.path, geminiBody)
			if res.status != tc.status || res.body != tc.body {
				t.Fatalf("got %d %q, want %d %q", res.status, res.body, tc.status, tc.body)
			}
			row := g.row(t, res.rid)
			if row.Outcome != tc.wantOutcome {
				t.Errorf("outcome = %q, want %q", row.Outcome, tc.wantOutcome)
			}
			if hasErr := row.Error != nil && *row.Error != ""; hasErr != tc.wantError {
				t.Errorf("row.Error = %v, wantError %v", deref(row.Error), tc.wantError)
			}
			if tc.wantOutput != 0 && deref(row.OutputTokens) != tc.wantOutput {
				t.Errorf("output_tokens = %v, want %d", deref(row.OutputTokens), tc.wantOutput)
			}
		})
	}
}
