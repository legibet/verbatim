package protocol

import "testing"

// The model and the method come from the path; the method follows the last
// colon, and the upstream path is the client's with the model replaced.
func TestGeminiPath(t *testing.T) {
	p := Lookup(Gemini)
	tests := []struct {
		path, model string
		stream      bool
		upstream    string // the upstream model
		suffix      string
	}{
		{"/v1beta/models/gemini-4-carbon:streamGenerateContent", "gemini-4-carbon", true,
			"gemini-4-carbon", "/v1beta/models/gemini-4-carbon:streamGenerateContent"},
		{"/v1beta/models/gemini-4-carbon:generateContent", "gemini-4-carbon", false,
			"google/gemini-4-carbon-preview", "/v1beta/models/google/gemini-4-carbon-preview:generateContent"},
		{"/v1beta/models/deepseek/deepseek-v4:latest:countTokens", "deepseek/deepseek-v4:latest", false,
			"deepseek-v4:latest", "/v1beta/models/deepseek-v4:latest:countTokens"},
		{"/v1beta/models/m:generateContent", "m", false,
			"odd name?#%", "/v1beta/models/odd%20name%3F%23%25:generateContent"},
		{"/v1/models/gemini-4-carbon:streamGenerateContent", "gemini-4-carbon", true,
			"gemini-4-carbon", "/v1/models/gemini-4-carbon:streamGenerateContent"},
		{"/v1/models/gemini-4-carbon:generateContent", "gemini-4-carbon", false,
			"google/gemini-4-carbon-preview", "/v1/models/google/gemini-4-carbon-preview:generateContent"},
		{"/v1/models/deepseek/deepseek-v4:latest:countTokens", "deepseek/deepseek-v4:latest", false,
			"deepseek-v4:latest", "/v1/models/deepseek-v4:latest:countTokens"},
		{"/v1/models/m:generateContent", "m", false,
			"odd name?#%", "/v1/models/odd%20name%3F%23%25:generateContent"},
	}
	for _, tt := range tests {
		model, err := p.Model(tt.path, []byte(`{"model":"models/ignored","contents":[]}`), "application/json")
		if model != tt.model || err != nil {
			t.Errorf("Model(%s) = %q, %v; want %q", tt.path, model, err, tt.model)
		}
		if got := p.Stream(tt.path, []byte(`{"stream":true}`), "application/json"); got != tt.stream {
			t.Errorf("Stream(%s) = %v, want %v", tt.path, got, tt.stream)
		}
		if got := p.Suffix(Create, tt.path, tt.upstream); got != tt.suffix {
			t.Errorf("Suffix(%s, %s) = %q, want %q", tt.path, tt.upstream, got, tt.suffix)
		}
	}
}

// Only the model a countTokens body wraps is rewritten; everything else,
// a top-level model included, stays as sent.
func TestGeminiSetModel(t *testing.T) {
	p := Lookup(Gemini)
	tests := []struct{ name, body, want string }{
		{
			"generate body",
			`{"contents":[{"role":"user","parts":[{"text":"hi"}]}], "model":"models/a","generationConfig":{"thinkingConfig":{"thinkingLevel":"MEDIUM"}}}`,
			`{"contents":[{"role":"user","parts":[{"text":"hi"}]}], "model":"models/a","generationConfig":{"thinkingConfig":{"thinkingLevel":"MEDIUM"}}}`,
		},
		{
			"countTokens with contents",
			`{"contents":[{"parts":[{"text":"hi"}]}]}`,
			`{"contents":[{"parts":[{"text":"hi"}]}]}`,
		},
		{
			"countTokens wrapping a request",
			`{"generateContentRequest": {"model" : "models/a", "contents":[{"parts":[{"text":"hi"}]}],"tools":[{"googleSearch":{}}]}}`,
			`{"generateContentRequest": {"model" : "models/b/c", "contents":[{"parts":[{"text":"hi"}]}],"tools":[{"googleSearch":{}}]}}`,
		},
	}
	for _, tt := range tests {
		got, err := p.SetModel([]byte(tt.body), "application/json", "b/c")
		if err != nil || string(got) != tt.want {
			t.Errorf("%s: got %s, %v\nwant %s", tt.name, got, err, tt.want)
		}
	}
	if _, err := p.SetModel([]byte(`{}`), "application/json", "preview/../m"); err == nil {
		t.Error("an upstream model with a dot segment was accepted")
	}
}
