package histo

import (
	"testing"
	"unicode/utf8"
)

// TestSizeBucketBoundaries verifies right-exclusive boundary classification.
func TestSizeBucketBoundaries(t *testing.T) {
	cases := []struct {
		bytes int64
		want  SizeBucket
		name  string
	}{
		{0, Bucket0_1KiB, "zero"},
		{1, Bucket0_1KiB, "one byte"},
		{1<<10 - 1, Bucket0_1KiB, "1023"},
		{1 << 10, Bucket1_10KiB, "exactly 1KiB"},
		{10<<10 - 1, Bucket1_10KiB, "just under 10KiB"},
		{10 << 10, Bucket10_100KiB, "exactly 10KiB"},
		{100<<10 - 1, Bucket10_100KiB, "just under 100KiB"},
		{100 << 10, Bucket100KiB_1MiB, "exactly 100KiB"},
		{1<<20 - 1, Bucket100KiB_1MiB, "just under 1MiB"},
		{1 << 20, Bucket1_10MiB, "exactly 1MiB"},
		{10 << 20, Bucket10_100MiB, "exactly 10MiB"},
		{100 << 20, Bucket100MiB_1GiB, "exactly 100MiB"},
		{1 << 30, Bucket1_10GiB, "exactly 1GiB"},
		{10 << 30, Bucket10GiBPlus, "exactly 10GiB"},
		{100 << 30, Bucket10GiBPlus, "100GiB"},
		{1 << 40, Bucket10GiBPlus, "1TiB"},
	}
	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			if got := classifyBucket(tc.bytes); got != tc.want {
				t.Errorf("classifyBucket(%d) = %d, want %d", tc.bytes, got, tc.want)
			}
		})
	}
}

// TestSizeAddFile verifies that Counts and Bytes accumulate correctly.
func TestSizeAddFile(t *testing.T) {
	s := &Size{}
	s.AddFile(500)     // Bucket0_1KiB
	s.AddFile(1 << 10) // Bucket1_10KiB
	s.AddFile(2 << 10) // Bucket1_10KiB
	s.AddFile(1 << 25) // Bucket10_100MiB
	if s.Counts[Bucket0_1KiB] != 1 || s.Bytes[Bucket0_1KiB] != 500 {
		t.Errorf("Bucket0_1KiB: count=%d bytes=%d", s.Counts[Bucket0_1KiB], s.Bytes[Bucket0_1KiB])
	}
	if s.Counts[Bucket1_10KiB] != 2 || s.Bytes[Bucket1_10KiB] != (1<<10)+(2<<10) {
		t.Errorf("Bucket1_10KiB: count=%d bytes=%d", s.Counts[Bucket1_10KiB], s.Bytes[Bucket1_10KiB])
	}
	if s.Counts[Bucket10_100MiB] != 1 || s.Bytes[Bucket10_100MiB] != 1<<25 {
		t.Errorf("Bucket10_100MiB: count=%d bytes=%d", s.Counts[Bucket10_100MiB], s.Bytes[Bucket10_100MiB])
	}
}

// TestSizeNilSafe verifies nil-receiver methods don't panic.
func TestSizeNilSafe(t *testing.T) {
	var s *Size
	s.AddFile(100) // must not panic
}

// TestExtKey verifies extension extraction rules.
func TestExtKey(t *testing.T) {
	cases := []struct {
		in, want string
	}{
		{"foo.log", "log"},
		{"foo.tar.gz", "gz"}, // filepath.Ext returns ".gz"
		{"foo", ""},
		{".bashrc", ""},    // dotfile, no extension
		{".gitignore", ""}, // dotfile
		{"Foo.LOG", "log"}, // case-insensitive
		{"x.SomethingVeryLong", "ngverylong"[len("ngverylong")-8:]},
		{"x.ABCDEFGHIJ", "cdefghij"}, // 10 chars → keep last 8
		{"x.abcdefgh", "abcdefgh"},   // exactly 8 → keep as-is
		{"x.aBcDeFgHiJ", "cdefghij"}, // mixed-case 10 → lower + last 8
		{"foo.tar", "tar"},
		{"trailing.", ""}, // ".foo." → ".foo" then strip = "foo"? Actually filepath.Ext("trailing.") returns "." → "" after strip → empty.
		{"a", ""},
	}
	for _, tc := range cases {
		tc := tc
		t.Run(tc.in, func(t *testing.T) {
			if got := extKey(tc.in); got != tc.want {
				t.Errorf("extKey(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
}

// TestExtKeyControlSafe verifies ASCII control characters are stripped
// from extension keys (terminal-injection guard).
func TestExtKeyControlSafe(t *testing.T) {
	cases := []struct {
		in, want string
	}{
		{"x.\x1b[31m", "[31m"},   // ESC stripped; '[' is 0x5b (printable), stays
		{"x.bad\nrow", "badrow"}, // newline stripped
		{"x.a\x00b", "ab"},       // NUL stripped
		{"x.\x7fdel", "del"},     // DEL stripped
		{"x.normal", "normal"},   // unchanged
	}
	for _, tc := range cases {
		tc := tc
		t.Run(tc.in, func(t *testing.T) {
			got := extKey(tc.in)
			for _, r := range got {
				if r < 0x20 || r == 0x7f {
					t.Errorf("extKey(%q) = %q leaked control char %U", tc.in, got, r)
				}
			}
			if got != tc.want {
				t.Errorf("extKey(%q) = %q; want %q", tc.in, got, tc.want)
			}
		})
	}
}

// TestExtKeyMultibyteSafe verifies rune-safe truncation never produces
// invalid UTF-8 keys for non-ASCII extensions.
func TestExtKeyMultibyteSafe(t *testing.T) {
	cases := []string{
		"x.ébbbbbbb",    // 8 runes (é + 7 ASCII) → 9 bytes; byte-slice would split é
		"x.café_long",   // multibyte mid-suffix
		"x.日本語ABCDEFGH", // mix
		"x.αβγδεζηθ",    // 8 multibyte runes
	}
	for _, in := range cases {
		in := in
		t.Run(in, func(t *testing.T) {
			got := extKey(in)
			if !utf8.ValidString(got) {
				t.Errorf("extKey(%q) = %q (invalid UTF-8)", in, got)
			}
			if runes := []rune(got); len(runes) > 8 {
				t.Errorf("extKey(%q) = %q (%d runes, want ≤8)", in, got, len(runes))
			}
		})
	}
}

// TestExtAddFile verifies grouping and lazy-init of e.Stats.
func TestExtAddFile(t *testing.T) {
	e := &Ext{} // zero-value, Stats nil — must not panic
	e.AddFile("a.log", 100)
	e.AddFile("b.LOG", 200) // case-insensitive group
	e.AddFile("c.gz", 50)
	e.AddFile("d", 25) // no extension → ""
	if got := e.Stats["log"]; got == nil || got.Count != 2 || got.Bytes != 300 {
		t.Errorf("log: %+v", got)
	}
	if got := e.Stats["gz"]; got == nil || got.Count != 1 || got.Bytes != 50 {
		t.Errorf("gz: %+v", got)
	}
	if got := e.Stats[""]; got == nil || got.Count != 1 || got.Bytes != 25 {
		t.Errorf("(none): %+v", got)
	}
}

// TestExtNilSafe verifies nil-receiver methods don't panic.
func TestExtNilSafe(t *testing.T) {
	var e *Ext
	e.AddFile("x.log", 100) // must not panic
}

// TestFanoutBucket verifies bucket classification.
func TestFanoutBucket(t *testing.T) {
	cases := []struct {
		n    int
		want FanoutBucket
	}{
		{-1, Fanout0}, // negative clamped
		{0, Fanout0},
		{1, Fanout1_9},
		{9, Fanout1_9},
		{10, Fanout10_99},
		{99, Fanout10_99},
		{100, Fanout100Plus},
		{999, Fanout100Plus},
		{1000, Fanout100Plus},
		{5000, Fanout100Plus},
	}
	for _, tc := range cases {
		if got := fanoutBucket(tc.n); got != tc.want {
			t.Errorf("fanoutBucket(%d) = %d, want %d", tc.n, got, tc.want)
		}
	}
}

// TestTreeAddDir verifies depth clamp and fanout-bucketing.
func TestTreeAddDir(t *testing.T) {
	tr := &Tree{}
	tr.AddDir(0, 0)
	tr.AddDir(1, 5)
	tr.AddDir(2, 50)
	tr.AddDir(3, 500)
	tr.AddDir(64, 5) // clamped to 63
	tr.AddDir(-1, 1) // clamped to 0
	if tr.DepthCounts[0] != 2 || tr.DepthCounts[1] != 1 || tr.DepthCounts[2] != 1 || tr.DepthCounts[3] != 1 || tr.DepthCounts[63] != 1 {
		t.Errorf("DepthCounts: %v", tr.DepthCounts)
	}
	if tr.FanoutBuckets[Fanout0] != 1 || tr.FanoutBuckets[Fanout1_9] != 3 || tr.FanoutBuckets[Fanout10_99] != 1 || tr.FanoutBuckets[Fanout100Plus] != 1 {
		t.Errorf("FanoutBuckets: %v", tr.FanoutBuckets)
	}
}

// TestTreeNilSafe verifies nil-receiver methods don't panic.
func TestTreeNilSafe(t *testing.T) {
	var tr *Tree
	tr.AddDir(0, 0)
}

// TestSetEnabled verifies stable ordering and inclusion.
func TestSetEnabled(t *testing.T) {
	if got := (&Set{}).Enabled(); len(got) != 0 {
		t.Errorf("empty set enabled: %v", got)
	}
	full := &Set{Size: &Size{}, Ext: &Ext{}, Tree: &Tree{}}
	want := []string{"size", "ext", "tree"}
	got := full.Enabled()
	if len(got) != len(want) {
		t.Fatalf("Enabled len: %d want %d (%v)", len(got), len(want), got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("Enabled[%d] = %q, want %q", i, got[i], want[i])
		}
	}
	// Partial enable.
	partial := &Set{Size: &Size{}, Tree: &Tree{}}
	gotPartial := partial.Enabled()
	wantPartial := []string{"size", "tree"}
	if len(gotPartial) != len(wantPartial) {
		t.Fatalf("partial Enabled len: %v", gotPartial)
	}
	for i := range wantPartial {
		if gotPartial[i] != wantPartial[i] {
			t.Errorf("partial[%d] = %q, want %q", i, gotPartial[i], wantPartial[i])
		}
	}
}

// TestSetEnabledNilSafe verifies that nil Set returns nil.
func TestSetEnabledNilSafe(t *testing.T) {
	var s *Set
	if got := s.Enabled(); got != nil {
		t.Errorf("nil Set.Enabled() = %v, want nil", got)
	}
}

// TestSizeBucketNames verifies the label table is complete and pairs with NumSizeBuckets.
func TestSizeBucketNames(t *testing.T) {
	if len(SizeBucketNames) != int(NumSizeBuckets) {
		t.Errorf("SizeBucketNames len=%d, NumSizeBuckets=%d", len(SizeBucketNames), NumSizeBuckets)
	}
	for i, n := range SizeBucketNames {
		if n.Text == "" || n.JSON == "" {
			t.Errorf("SizeBucketNames[%d] empty: %+v", i, n)
		}
	}
}

// TestFanoutBucketNames verifies the label table.
func TestFanoutBucketNames(t *testing.T) {
	if len(FanoutBucketNames) != int(NumFanoutBuckets) {
		t.Errorf("FanoutBucketNames len=%d, NumFanoutBuckets=%d", len(FanoutBucketNames), NumFanoutBuckets)
	}
	for i, n := range FanoutBucketNames {
		if n.Text == "" || n.JSON == "" {
			t.Errorf("FanoutBucketNames[%d] empty: %+v", i, n)
		}
	}
}
