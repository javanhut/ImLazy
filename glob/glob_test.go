package glob

import "testing"

func TestMatch(t *testing.T) {
	tests := []struct {
		name    string
		pattern string
		path    string
		want    bool
	}{
		{"literal", "a/b", "a/b", true},
		{"literal mismatch", "a/b", "a/c", false},
		{"star in segment", "*.go", "main.go", true},
		{"star stays in segment", "*.go", "pkg/main.go", false},
		{"star mid path", "a/*/c", "a/b/c", true},
		{"star does not span segments", "a/*/c", "a/b/x/c", false},
		{"star needs segment", "a/*/c", "a/c", false},
		{"question mark", "a?c", "abc", true},
		{"question mark needs one char", "a?c", "ac", false},
		{"char class", "[ab].txt", "b.txt", true},
		{"char class range", "f[0-9]", "f7", true},
		{"char class miss", "[ab].txt", "c.txt", false},
		{"negated class", "[^a]x", "bx", true},
		{"leading **", "**/c.go", "a/b/c.go", true},
		{"leading ** zero segments", "**/c.go", "c.go", true},
		{"middle **", "a/**/z", "a/b/c/z", true},
		{"middle ** zero segments", "a/**/z", "a/z", true},
		{"middle ** wrong end", "a/**/z", "a/b/y", false},
		{"trailing **", "a/**", "a/b/c", true},
		{"trailing ** zero segments", "a/**", "a", true},
		{"trailing ** wrong prefix", "a/**", "b/c", false},
		{"only **", "**", "a/b/c", true},
		{"only ** empty path", "**", "", true},
		{"consecutive **", "a/**/**/z", "a/b/c/z", true},
		{"consecutive ** zero segments", "a/**/**/z", "a/z", true},
		{"multiple **", "**/b/**/d", "a/b/c/d", true},
		{"multiple ** backtrack", "**/b/**/d", "b/b/x/d", true},
		{"multiple ** missing middle", "**/b/**/d", "a/c/d", false},
		{"suffix with separator", "**/src/*.go", "x/y/src/main.go", true},
		{"suffix with separator too deep", "**/src/*.go", "x/src/sub/main.go", false},
		{"suffix with separator wrong dir", "**/src/*.go", "x/lib/main.go", false},
		{"path shorter than pattern", "a/b/c", "a/b", false},
		{"path longer than pattern", "a/b", "a/b/c", false},
		{"empty both", "", "", true},
		{"empty pattern", "", "a", false},
		{"empty path", "a", "", false},
		{"empty path star", "*", "", true},
		{"malformed pattern", "[", "[", false},
		{"malformed class", "a/[b", "a/b", false},
		{"malformed escape", "a\\", "a\\", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := Match(tt.pattern, tt.path); got != tt.want {
				t.Errorf("Match(%q, %q) = %v, want %v", tt.pattern, tt.path, got, tt.want)
			}
		})
	}
}
