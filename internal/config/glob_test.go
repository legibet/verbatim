package config

import "testing"

func TestMatchGlob(t *testing.T) {
	tests := []struct {
		pattern, name string
		want          bool
	}{
		{"kimi-k3", "kimi-k3", true},
		{"kimi-k3", "kimi-k3-0905", false},
		{"kimi-k3", "Kimi-k3", false},
		{"", "", true},
		{"", "a", false},
		{"a", "", false},
		{"*", "", true},
		{"*", "anything/at/all", true},
		{"**", "", true},
		{"**", "anything/at/all", true},
		{"gpt-*", "gpt-5", true},
		{"gpt-*", "gpt-", true},
		{"gpt-*", "", false},
		{"gpt-*", "GPT-5", false},
		{"gpt-*", "xgpt-5", false},
		{"anthropic/*", "anthropic/claude-opus-5-5", true},
		{"*/claude-*", "anthropic/claude-opus-5-5", true},
		{"*-5-5", "claude-opus-5-5", true},
		{"*-5-5", "claude-opus-5-5x", false},
		{"*-5-5", "", false},
		{"*a*", "a", true},
		{"*a*", "xxayy", true},
		{"*a*", "xyz", false},
		{"*a*b", "xxayb", true},
		{"a*b*", "axbyy", true},
		{"a*b*c", "abc", true},
		{"a*b*c", "aXbYbZc", true},
		{"a*b*c", "acb", false},
		{"a*b*c*d", "aXbYcZd", true},
		{"a*b*c*d", "aXcYbZd", false},
		{"ab*ba", "aba", false}, // prefix and suffix must not overlap
		{"ab*x*ba", "aba", false},
		{"ab*x*ba", "abxba", true},
		{"a**b", "ab", true},
		{"a***b*c***d", "abcd", true},
		{"a***b*c***d", "a1b2c3d", true},
		{"*a**b*", "ab", true},
		{"café-*", "café-1", true},
		{"café-*", "Café-1", false},
		{"*-日本語", "model-日本語", true},
		{"model?", "model?", true},
		{"model?", "models", false},
		{"[ab]", "[ab]", true},
		{"[ab]", "a", false},
		{`a\*`, `a\xyz`, true},
	}
	for _, tt := range tests {
		if got := MatchGlob(tt.pattern, tt.name); got != tt.want {
			t.Errorf("MatchGlob(%q, %q) = %v, want %v", tt.pattern, tt.name, got, tt.want)
		}
	}
}

func BenchmarkMatchGlob(b *testing.B) {
	b.Run("exact", func(b *testing.B) {
		for b.Loop() {
			if !MatchGlob("claude-sonnet-4-5", "claude-sonnet-4-5") {
				b.Fatal("expected match")
			}
		}
	})
	b.Run("single-wildcard", func(b *testing.B) {
		for b.Loop() {
			if !MatchGlob("anthropic/*", "anthropic/claude-opus-5-5") {
				b.Fatal("expected match")
			}
		}
	})
	b.Run("multi-wildcard", func(b *testing.B) {
		for b.Loop() {
			if !MatchGlob("*/claude-*-*", "anthropic/claude-opus-5-5") {
				b.Fatal("expected match")
			}
		}
	})
	b.Run("route-scan-10", func(b *testing.B) {
		patterns := []string{
			"gpt-5",
			"gpt-4o-*",
			"o1-*",
			"o3-*",
			"gemini-*",
			"openai/*",
			"google/*",
			"meta-llama/*",
			"anthropic/claude-*",
			"*",
		}
		const name = "deepseek/deepseek-r1"
		for b.Loop() {
			matched := false
			for _, p := range patterns {
				if MatchGlob(p, name) {
					matched = true
					break
				}
			}
			if !matched {
				b.Fatal("expected match")
			}
		}
	})
}

func TestCapture(t *testing.T) {
	tests := []struct {
		pattern, name, want string
		ok                  bool
	}{
		{"gpt-*", "gpt-6.1-sol", "6.1-sol", true},
		{"openai/gpt-*", "openai/gpt-6.1-sol", "6.1-sol", true},
		{"*", "a/b", "a/b", true},
		{"*:free", "x:free", "x", true},
		{"gpt-*", "gpt-", "", true},
		{"gpt-*", "openai/gpt-6", "", false},
		{"ab*ba", "aba", "", false}, // prefix and suffix must not overlap
	}
	for _, tt := range tests {
		if got, ok := Capture(tt.pattern, tt.name); got != tt.want || ok != tt.ok {
			t.Errorf("Capture(%q, %q) = %q, %v, want %q, %v", tt.pattern, tt.name, got, ok, tt.want, tt.ok)
		}
	}
}

func TestIsExact(t *testing.T) {
	if !IsExact("kimi-k3") || !IsExact("model?") || IsExact("gpt-*") || IsExact("*") {
		t.Error("IsExact misclassifies patterns")
	}
}
