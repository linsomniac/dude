package stdlib

import "testing"

func TestCompileExcludeAcceptsValid(t *testing.T) {
	patterns := []string{"*.tmp", "**/.git/**", "build/cache/*"}
	c, err := CompileExclude(patterns)
	if err != nil {
		t.Fatalf("CompileExclude: %v", err)
	}
	if c == nil {
		t.Fatal("CompileExclude returned nil for non-empty input")
	}
}

func TestCompileExcludeRejectsInvalid(t *testing.T) {
	_, err := CompileExclude([]string{"valid", "[unclosed-bracket"})
	if err == nil {
		t.Errorf("expected error on invalid pattern; got nil")
	}
}

func TestCompileExcludeEmptyReturnsNil(t *testing.T) {
	c, err := CompileExclude(nil)
	if err != nil {
		t.Fatalf("CompileExclude(nil): %v", err)
	}
	if c != nil {
		t.Errorf("expected nil matcher for empty pattern list")
	}
	// Match on nil receiver is safe.
	if c.Match("foo/bar", "bar") {
		t.Errorf("nil receiver should match nothing")
	}
}

func TestMatchBasename(t *testing.T) {
	c, err := CompileExclude([]string{"*.tmp"})
	if err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		rel, base string
		want      bool
	}{
		{"a/b.tmp", "b.tmp", true},
		{"a/b.txt", "b.txt", false},
		{"build/cache/y.tmp", "y.tmp", true},
		// basename matches even if relpath wouldn't (no slash in *.tmp).
		{"", "x.tmp", true},
	}
	for _, tc := range cases {
		if got := c.Match(tc.rel, tc.base); got != tc.want {
			t.Errorf("Match(%q, %q) = %v; want %v", tc.rel, tc.base, got, tc.want)
		}
	}
}

func TestMatchPathPattern(t *testing.T) {
	c, err := CompileExclude([]string{"build/cache/*"})
	if err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		rel, base string
		want      bool
	}{
		// Path-anchored pattern: hits build/cache contents.
		{"build/cache/x", "x", true},
		// build/foo doesn't match build/cache/*.
		{"build/foo", "foo", false},
		// src/main.go: unrelated.
		{"src/main.go", "main.go", false},
	}
	for _, tc := range cases {
		if got := c.Match(tc.rel, tc.base); got != tc.want {
			t.Errorf("Match(%q, %q) = %v; want %v", tc.rel, tc.base, got, tc.want)
		}
	}
}

func TestMatchDoubleStarGlob(t *testing.T) {
	c, err := CompileExclude([]string{"**/.git/**"})
	if err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		rel, base string
		want      bool
	}{
		{"a/.git/config", "config", true},
		{"a/b/.git/objects/x", "x", true},
		{"src/main.go", "main.go", false},
	}
	for _, tc := range cases {
		if got := c.Match(tc.rel, tc.base); got != tc.want {
			t.Errorf("Match(%q, %q) = %v; want %v", tc.rel, tc.base, got, tc.want)
		}
	}
}

func TestMatchMultiplePatterns(t *testing.T) {
	c, err := CompileExclude([]string{"*.tmp", "*.log", "**/.cache/**"})
	if err != nil {
		t.Fatal(err)
	}
	for _, base := range []string{"a.tmp", "b.log"} {
		if !c.Match("d/"+base, base) {
			t.Errorf("expected %s to match", base)
		}
	}
	if !c.Match("project/.cache/build/x", "x") {
		t.Errorf("expected .cache nested path to match")
	}
	if c.Match("d/keep.go", "keep.go") {
		t.Errorf("expected keep.go NOT to match")
	}
}
