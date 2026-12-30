package config

import "strings"

// MatchGlob reports whether name matches pattern. '*' matches any run of
// characters, including '/', so "anthropic/*" matches OpenRouter-style names;
// every other character is literal. Matching is case-sensitive and anchored at
// both ends. path.Match is deliberately not used because its '*' stops at '/'
// and it gives '?', '[' and '\' special meaning.
func MatchGlob(pattern, name string) bool {
	firstStar := strings.IndexByte(pattern, '*')
	if firstStar < 0 {
		return pattern == name
	}
	first := pattern[:firstStar]
	if !strings.HasPrefix(name, first) {
		return false
	}
	name = name[len(first):]

	lastStar := strings.LastIndexByte(pattern, '*')
	last := pattern[lastStar+1:]
	if firstStar == lastStar {
		return strings.HasSuffix(name, last)
	}
	if !strings.HasSuffix(name, last) {
		return false
	}
	rest := name[:len(name)-len(last)]

	// With only '*' as a wildcard, taking the leftmost occurrence of each
	// middle part never loses a match.
	mid := pattern[firstStar+1 : lastStar]
	for {
		part, after, hasStar := strings.Cut(mid, "*")
		if part != "" {
			i := strings.Index(rest, part)
			if i < 0 {
				return false
			}
			rest = rest[i+len(part):]
		}
		if !hasStar {
			return true
		}
		mid = after
	}
}

// Capture returns the text that the single '*' of pattern matches in name.
// pattern must contain exactly one '*'.
func Capture(pattern, name string) (string, bool) {
	before, after, _ := strings.Cut(pattern, "*")
	if len(name) < len(before)+len(after) || !strings.HasPrefix(name, before) || !strings.HasSuffix(name, after) {
		return "", false
	}
	return name[len(before) : len(name)-len(after)], true
}

// IsExact reports whether a pattern contains no wildcard.
func IsExact(pattern string) bool {
	return !strings.Contains(pattern, "*")
}
