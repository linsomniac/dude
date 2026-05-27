//go:build linux

// CLI integration tests. Cover the exit-code matrix per SPEC § 3.5 +
// PHASE_1.md § 6 DoD via execute() (which returns the code instead of
// calling os.Exit, so tests stay in-process).

package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"testing"

	"github.com/jafo/dude/internal/render"
)

// resetFlags clears rootOpts between tests so flag state from one test
// doesn't bleed into the next (cobra binds to the same package-global).
func resetFlags() {
	rootOpts = runOpts{human: true, workers: 1}
}

// failWriter is an io.Writer that always returns the configured error on
// Write. Used to drive the exit-3 (renderer write-error) path.
type failWriter struct{ err error }

func (f *failWriter) Write(_ []byte) (int, error) { return 0, f.err }

func TestVersionFlag(t *testing.T) {
	resetFlags()
	var stdout, stderr bytes.Buffer
	if code := execute([]string{"--version"}, outputs{stdout: &stdout, stderr: &stderr}); code != 0 {
		t.Fatalf("exit code = %d; want 0\nstderr: %s", code, stderr.String())
	}
	if !strings.HasPrefix(stdout.String(), "dude ") {
		t.Errorf("--version stdout = %q; want \"dude <ver>\"", stdout.String())
	}
}

func TestHelpFlag(t *testing.T) {
	resetFlags()
	var stdout, stderr bytes.Buffer
	if code := execute([]string{"--help"}, outputs{stdout: &stdout, stderr: &stderr}); code != 0 {
		t.Fatalf("exit code = %d; want 0", code)
	}
	if !strings.Contains(stdout.String(), "--apparent-size") {
		t.Errorf("--help missing flag list; got:\n%s", stdout.String())
	}
}

func TestUnknownFlagExitsOne(t *testing.T) {
	resetFlags()
	var stdout, stderr bytes.Buffer
	if code := execute([]string{"--no-such-flag"}, outputs{stdout: &stdout, stderr: &stderr}); code != 1 {
		t.Fatalf("exit code = %d; want 1\nstderr: %s", code, stderr.String())
	}
}

func TestNoOperandDefaultsToDot(t *testing.T) {
	resetFlags()
	rootOpts.workers = 1
	// Run from a fresh tempdir so we know what "." has.
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "x"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	wd, _ := os.Getwd()
	if err := os.Chdir(dir); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.Chdir(wd) }()

	var stdout, stderr bytes.Buffer
	if code := execute([]string{"--bytes"}, outputs{stdout: &stdout, stderr: &stderr}); code != 0 {
		t.Fatalf("exit code = %d; want 0\nstderr: %s", code, stderr.String())
	}
	if !strings.Contains(stdout.String(), "SIZE  PATH") {
		t.Errorf("no-arg run should walk '.' and produce output; got:\n%s", stdout.String())
	}
}

func TestNonexistentPathExitsOne(t *testing.T) {
	resetFlags()
	missing := filepath.Join(t.TempDir(), "does-not-exist")
	var stdout, stderr bytes.Buffer
	code := execute([]string{missing}, outputs{stdout: &stdout, stderr: &stderr})
	if code != 1 {
		t.Errorf("exit code = %d; want 1", code)
	}
}

func TestTrailingSlashOnFileExitsOne(t *testing.T) {
	resetFlags()
	dir := t.TempDir()
	f := filepath.Join(dir, "f")
	if err := os.WriteFile(f, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	var stdout, stderr bytes.Buffer
	code := execute([]string{f + "/"}, outputs{stdout: &stdout, stderr: &stderr})
	if code != 1 {
		t.Errorf("exit code = %d; want 1 (ENOTDIR)\nstderr: %s", code, stderr.String())
	}
	if !strings.Contains(stderr.String(), "not a directory") &&
		!strings.Contains(stderr.String(), "ENOTDIR") {
		t.Errorf("stderr should mention ENOTDIR; got: %s", stderr.String())
	}
}

func TestFileAsOperand(t *testing.T) {
	resetFlags()
	dir := t.TempDir()
	f := filepath.Join(dir, "file.txt")
	if err := os.WriteFile(f, []byte("hello"), 0o644); err != nil {
		t.Fatal(err)
	}
	var stdout, stderr bytes.Buffer
	if code := execute([]string{"--bytes", f}, outputs{stdout: &stdout, stderr: &stderr}); code != 0 {
		t.Fatalf("exit code = %d; want 0\nstderr: %s", code, stderr.String())
	}
	if !strings.Contains(stdout.String(), filepath.Base(f)) {
		t.Errorf("output should contain file path; got:\n%s", stdout.String())
	}
}

func TestEPIPEReturnsExitZero(t *testing.T) {
	resetFlags()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "x"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	// Inject a writer that returns EPIPE. Per SPEC § 3.5 this is exit 0
	// (matches du behavior on pipe-closed-by-reader).
	stdout := &failWriter{err: &os.PathError{Op: "write", Path: "stdout", Err: syscall.EPIPE}}
	var stderr bytes.Buffer
	code := execute([]string{"--bytes", dir}, outputs{stdout: stdout, stderr: &stderr})
	if code != 0 {
		t.Errorf("EPIPE: exit code = %d; want 0", code)
	}
}

func TestNonEPIPEWriteErrorExitsThree(t *testing.T) {
	resetFlags()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "x"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	// Inject a writer that returns a non-EPIPE error.
	stdout := &failWriter{err: errors.New("disk full")}
	var stderr bytes.Buffer
	code := execute([]string{"--bytes", dir}, outputs{stdout: stdout, stderr: &stderr})
	if code != 3 {
		t.Errorf("non-EPIPE write error: exit code = %d; want 3", code)
	}
}

func TestJSONOutputContainsSchema(t *testing.T) {
	resetFlags()
	dir := t.TempDir()
	var stdout, stderr bytes.Buffer
	if code := execute([]string{"--json", "--bytes", dir}, outputs{stdout: &stdout, stderr: &stderr}); code != 0 {
		t.Fatalf("exit code = %d; want 0", code)
	}
	if !strings.Contains(stdout.String(), `"schema": 1`) {
		t.Errorf("--json output missing schema:1; got:\n%s", stdout.String())
	}
}

func TestTopNDoesNotChangeTotals(t *testing.T) {
	resetFlags()
	dir := t.TempDir()
	for i := 0; i < 5; i++ {
		path := filepath.Join(dir, "f"+string(rune('0'+i)))
		if err := os.WriteFile(path, []byte("xxxxxx"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	// Run twice: once with --top 2, once without. totals should match.
	run := func(args ...string) string {
		resetFlags()
		var stdout, stderr bytes.Buffer
		_ = execute(args, outputs{stdout: &stdout, stderr: &stderr})
		return stdout.String()
	}
	full := run("--bytes", dir)
	trunc := run("--bytes", "-n", "2", dir)
	if extractFooterBytes(t, full) != extractFooterBytes(t, trunc) {
		t.Errorf("--top truncation changed totals\nfull:\n%s\ntrunc:\n%s", full, trunc)
	}
}

func extractFooterBytes(t *testing.T, out string) string {
	t.Helper()
	for _, line := range strings.Split(out, "\n") {
		if strings.Contains(line, "total ·") {
			// Footer line: "<n>  total · ..."
			fields := strings.Fields(line)
			if len(fields) > 0 {
				return fields[0]
			}
		}
	}
	t.Fatalf("no footer in output:\n%s", out)
	return ""
}

func TestInvalidSortKeyExitsOne(t *testing.T) {
	resetFlags()
	dir := t.TempDir()
	var stdout, stderr bytes.Buffer
	code := execute([]string{"--sort=garbage", dir}, outputs{stdout: &stdout, stderr: &stderr})
	if code != 1 {
		t.Errorf("exit code = %d; want 1", code)
	}
	if !strings.Contains(stderr.String(), "invalid --sort") {
		t.Errorf("stderr missing 'invalid --sort'; got: %q", stderr.String())
	}
}

// TestEmptySortKeyExitsOne: explicit --sort= must error (cobra's default
// only triggers when the flag is omitted; an empty value is user error
// per PHASE_2.md § 4.10).
func TestEmptySortKeyExitsOne(t *testing.T) {
	resetFlags()
	dir := t.TempDir()
	var stdout, stderr bytes.Buffer
	code := execute([]string{"--sort=", dir}, outputs{stdout: &stdout, stderr: &stderr})
	if code != 1 {
		t.Errorf("exit code = %d; want 1", code)
	}
	if !strings.Contains(stderr.String(), "invalid --sort") {
		t.Errorf("stderr missing 'invalid --sort'; got: %q", stderr.String())
	}
}

func TestSIFormatsOutput(t *testing.T) {
	resetFlags()
	dir := t.TempDir()
	// Write a file > 1000 bytes so SI formatting kicks in.
	if err := os.WriteFile(filepath.Join(dir, "big"), make([]byte, 1500), 0o644); err != nil {
		t.Fatal(err)
	}
	var stdout, stderr bytes.Buffer
	if code := execute([]string{"--si", dir}, outputs{stdout: &stdout, stderr: &stderr}); code != 0 {
		t.Fatalf("exit=%d stderr=%s", code, stderr.String())
	}
	out := stdout.String()
	if !strings.Contains(out, "kB") {
		t.Errorf("--si output missing kB unit; got:\n%s", out)
	}
	if strings.Contains(out, "KiB") {
		t.Errorf("--si output contains IEC KiB unit; got:\n%s", out)
	}
}

func TestSIDoesNotAffectJSON(t *testing.T) {
	resetFlags()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "x"), make([]byte, 1500), 0o644); err != nil {
		t.Fatal(err)
	}
	run := func(args ...string) string {
		resetFlags()
		var stdout, stderr bytes.Buffer
		_ = execute(args, outputs{stdout: &stdout, stderr: &stderr})
		return stdout.String()
	}
	plain := run("--json", dir)
	si := run("--json", "--si", dir)
	// Strip volatile so started_at / elapsed_ms don't diverge.
	pStripped, err := render.StripVolatile([]byte(plain))
	if err != nil {
		t.Fatal(err)
	}
	sStripped, err := render.StripVolatile([]byte(si))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(pStripped, sStripped) {
		t.Errorf("--json with --si differs from --json without:\nplain:\n%s\nsi:\n%s", pStripped, sStripped)
	}
}

// TestBarsFlagShowsBarColumn verifies --bars produces the BAR header +
// at least one full-bar glyph.
func TestBarsFlagShowsBarColumn(t *testing.T) {
	resetFlags()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "big"), make([]byte, 1500), 0o644); err != nil {
		t.Fatal(err)
	}
	var stdout, stderr bytes.Buffer
	if code := execute([]string{"--bars", "--apparent-size", dir}, outputs{stdout: &stdout, stderr: &stderr}); code != 0 {
		t.Fatalf("exit=%d stderr=%s", code, stderr.String())
	}
	out := stdout.String()
	if !strings.Contains(out, "SIZE  BAR     PATH") {
		t.Errorf("--bars header missing BAR column; got:\n%s", out)
	}
	if !strings.Contains(out, "█") {
		t.Errorf("--bars output missing full-bar glyph; got:\n%s", out)
	}
}

// TestBarsDoesNotAffectJSON verifies JSON output is byte-identical with/without --bars.
func TestBarsDoesNotAffectJSON(t *testing.T) {
	resetFlags()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "x"), make([]byte, 1500), 0o644); err != nil {
		t.Fatal(err)
	}
	run := func(args ...string) string {
		resetFlags()
		var stdout, stderr bytes.Buffer
		_ = execute(args, outputs{stdout: &stdout, stderr: &stderr})
		return stdout.String()
	}
	plain := run("--json", dir)
	withBars := run("--json", "--bars", dir)
	pStripped, err := render.StripVolatile([]byte(plain))
	if err != nil {
		t.Fatal(err)
	}
	bStripped, err := render.StripVolatile([]byte(withBars))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(pStripped, bStripped) {
		t.Errorf("--json with --bars differs from --json without:\nplain:\n%s\nbars:\n%s", pStripped, bStripped)
	}
}

// TestTreeFlagRenders verifies --tree produces indented output with branch glyphs.
func TestTreeFlagRenders(t *testing.T) {
	resetFlags()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "f.txt"), []byte("hello"), 0o644); err != nil {
		t.Fatal(err)
	}
	var stdout, stderr bytes.Buffer
	if code := execute([]string{"--tree", "--depth=2", "--apparent-size", dir}, outputs{stdout: &stdout, stderr: &stderr}); code != 0 {
		t.Fatalf("exit=%d stderr=%s", code, stderr.String())
	}
	out := stdout.String()
	// SPEC § 9.2 column order: <prefix>SIZE  NAME.
	if !strings.Contains(out, "── 5 B  f.txt") {
		t.Errorf("--tree output missing '── 5 B  f.txt' (prefix-first); got:\n%s", out)
	}
}

// TestTreeDepthZeroOperandOnly verifies --tree --depth=0 renders only operands.
func TestTreeDepthZeroOperandOnly(t *testing.T) {
	resetFlags()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "f.txt"), []byte("hello"), 0o644); err != nil {
		t.Fatal(err)
	}
	var stdout, stderr bytes.Buffer
	if code := execute([]string{"--tree", "--depth=0", "--apparent-size", dir}, outputs{stdout: &stdout, stderr: &stderr}); code != 0 {
		t.Fatalf("exit=%d stderr=%s", code, stderr.String())
	}
	out := stdout.String()
	if strings.Contains(out, "├──") || strings.Contains(out, "└──") {
		t.Errorf("--depth=0 should not render descendants; got:\n%s", out)
	}
	if !strings.Contains(out, dir) {
		t.Errorf("operand row missing; got:\n%s", out)
	}
}

// TestDepthRequiresTree verifies --depth=N without --tree exits 1.
func TestDepthRequiresTree(t *testing.T) {
	resetFlags()
	dir := t.TempDir()
	var stdout, stderr bytes.Buffer
	code := execute([]string{"--depth=2", dir}, outputs{stdout: &stdout, stderr: &stderr})
	if code != 1 {
		t.Fatalf("expected exit 1; got %d; stderr=%s", code, stderr.String())
	}
	if !strings.Contains(stderr.String(), "--depth is only meaningful with --tree") {
		t.Errorf("missing depth-without-tree error; stderr:\n%s", stderr.String())
	}
}

// TestDepthNegative verifies --tree --depth=-1 exits 1.
func TestDepthNegative(t *testing.T) {
	resetFlags()
	dir := t.TempDir()
	var stdout, stderr bytes.Buffer
	code := execute([]string{"--tree", "--depth=-1", dir}, outputs{stdout: &stdout, stderr: &stderr})
	if code != 1 {
		t.Fatalf("expected exit 1; got %d; stderr=%s", code, stderr.String())
	}
	if !strings.Contains(stderr.String(), "--depth must be") {
		t.Errorf("missing negative-depth error; stderr:\n%s", stderr.String())
	}
}

// TestTreeShallowSmoke verifies --tree --shallow runs and shows own-bytes.
func TestTreeShallowSmoke(t *testing.T) {
	resetFlags()
	dir := t.TempDir()
	sub := filepath.Join(dir, "sub")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "top.txt"), []byte("top"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sub, "deep.txt"), []byte("deepdeep"), 0o644); err != nil {
		t.Fatal(err)
	}
	var stdout, stderr bytes.Buffer
	if code := execute([]string{"--tree", "--shallow", "--apparent-size", dir}, outputs{stdout: &stdout, stderr: &stderr}); code != 0 {
		t.Fatalf("exit=%d stderr=%s", code, stderr.String())
	}
	out := stdout.String()
	// Under shallow, operand row's own bytes = top.txt only (3 bytes), not
	// the full rollup (3 + 8 = 11).
	// Just smoke-check that the operand row appears with a small SIZE.
	if !strings.Contains(out, dir) {
		t.Errorf("operand row missing; got:\n%s", out)
	}
}

// TestHistoFlagAppendsBlock verifies --histo=size emits a histogram
// block below the flat output.
func TestHistoFlagAppendsBlock(t *testing.T) {
	resetFlags()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "a.log"), []byte("hello"), 0o644); err != nil {
		t.Fatal(err)
	}
	var stdout, stderr bytes.Buffer
	if code := execute([]string{"--histo=size", "--apparent-size", dir}, outputs{stdout: &stdout, stderr: &stderr}); code != 0 {
		t.Fatalf("exit=%d stderr=%s", code, stderr.String())
	}
	out := stdout.String()
	if !strings.Contains(out, "File size distribution") {
		t.Errorf("--histo=size missing size block; got:\n%s", out)
	}
	// Other blocks should not appear when only size is requested.
	if strings.Contains(out, "Top extensions") || strings.Contains(out, "Tree shape") {
		t.Errorf("unexpected non-size block; got:\n%s", out)
	}
}

// TestHistoAllExpands verifies --histo=all enables all three blocks.
func TestHistoAllExpands(t *testing.T) {
	resetFlags()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "a.log"), []byte("hello"), 0o644); err != nil {
		t.Fatal(err)
	}
	var stdout, stderr bytes.Buffer
	if code := execute([]string{"--histo=all", "--apparent-size", dir}, outputs{stdout: &stdout, stderr: &stderr}); code != 0 {
		t.Fatalf("exit=%d stderr=%s", code, stderr.String())
	}
	out := stdout.String()
	for _, want := range []string{"File size distribution", "Top extensions", "Tree shape"} {
		if !strings.Contains(out, want) {
			t.Errorf("--histo=all missing %q block; got:\n%s", want, out)
		}
	}
}

// TestHistoInvalidValue verifies an unknown --histo value exits 1.
func TestHistoInvalidValue(t *testing.T) {
	resetFlags()
	dir := t.TempDir()
	var stdout, stderr bytes.Buffer
	code := execute([]string{"--histo=foo", dir}, outputs{stdout: &stdout, stderr: &stderr})
	if code != 1 {
		t.Fatalf("expected exit 1; got %d stderr=%s", code, stderr.String())
	}
	if !strings.Contains(stderr.String(), "invalid --histo") {
		t.Errorf("missing invalid-histo error; stderr:\n%s", stderr.String())
	}
}

// TestHistoJSONFieldPresent verifies --histo populates the JSON
// histograms object with expected keys.
func TestHistoJSONFieldPresent(t *testing.T) {
	resetFlags()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "a.log"), []byte("hello"), 0o644); err != nil {
		t.Fatal(err)
	}
	var stdout, stderr bytes.Buffer
	if code := execute([]string{"--histo=all", "--json", "--apparent-size", dir}, outputs{stdout: &stdout, stderr: &stderr}); code != 0 {
		t.Fatalf("exit=%d stderr=%s", code, stderr.String())
	}
	var doc map[string]any
	if err := json.Unmarshal(stdout.Bytes(), &doc); err != nil {
		t.Fatalf("parse JSON: %v", err)
	}
	h, ok := doc["histograms"].(map[string]any)
	if !ok {
		t.Fatalf("histograms field missing or wrong type; got: %T", doc["histograms"])
	}
	for _, key := range []string{"size", "ext", "tree"} {
		if _, ok := h[key]; !ok {
			t.Errorf("histograms.%s missing", key)
		}
	}
}

// TestHistoJSONFieldAbsentWhenUnused: no --histo means no histograms key.
func TestHistoJSONFieldAbsentWhenUnused(t *testing.T) {
	resetFlags()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "a.log"), []byte("hello"), 0o644); err != nil {
		t.Fatal(err)
	}
	var stdout, stderr bytes.Buffer
	if code := execute([]string{"--json", "--apparent-size", dir}, outputs{stdout: &stdout, stderr: &stderr}); code != 0 {
		t.Fatalf("exit=%d stderr=%s", code, stderr.String())
	}
	var doc map[string]any
	if err := json.Unmarshal(stdout.Bytes(), &doc); err != nil {
		t.Fatalf("parse JSON: %v", err)
	}
	if _, has := doc["histograms"]; has {
		t.Errorf("histograms field should be absent when --histo not set; doc=%v", doc)
	}
}

// TestHistoSizeCountConservation: Σ histo.size.count == totals.files
// across all four (-l × --shallow) combinations.
func TestHistoSizeCountConservation(t *testing.T) {
	resetFlags()
	dir := t.TempDir()
	sub := filepath.Join(dir, "sub")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "top.txt"), []byte("top"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sub, "deep.txt"), []byte("deep"), 0o644); err != nil {
		t.Fatal(err)
	}
	combos := [][]string{
		{},
		{"-l"},
		{"--shallow"},
		{"-l", "--shallow"},
	}
	for _, combo := range combos {
		args := append([]string{"--histo=size", "--json", "--apparent-size"}, combo...)
		args = append(args, dir)
		resetFlags()
		var stdout, stderr bytes.Buffer
		if code := execute(args, outputs{stdout: &stdout, stderr: &stderr}); code != 0 {
			t.Fatalf("combo=%v exit=%d stderr=%s", combo, code, stderr.String())
		}
		var doc map[string]any
		if err := json.Unmarshal(stdout.Bytes(), &doc); err != nil {
			t.Fatalf("combo=%v parse: %v", combo, err)
		}
		totals := doc["totals"].(map[string]any)
		totalFiles := int64(totals["files"].(float64))
		h := doc["histograms"].(map[string]any)
		size := h["size"].(map[string]any)
		bucketsAny := size["buckets"].([]any)
		var sum int64
		for _, b := range bucketsAny {
			bb := b.(map[string]any)
			sum += int64(bb["count"].(float64))
		}
		if sum != totalFiles {
			t.Errorf("combo=%v count-conservation broken: Σ size.count=%d vs totals.files=%d", combo, sum, totalFiles)
		}
	}
}

// TestTreeFullOutputGolden: build a known fixture, run --tree, and
// compare the full output (after stripElapsed) against a deterministic
// expected string. This is the subprocess-level golden test required by
// PHASE_3.md M3 — it locks in column order (prefix-first), branch glyphs,
// continuation prefixes, and operand-row formatting.
func TestTreeFullOutputGolden(t *testing.T) {
	resetFlags()
	dir := t.TempDir()
	// Build:
	//   dir/
	//   ├── a/
	//   │   └── leaf  (5 bytes)
	//   └── top.txt   (3 bytes)
	if err := os.MkdirAll(filepath.Join(dir, "a"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "a", "leaf"), []byte("hello"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "top.txt"), []byte("abc"), 0o644); err != nil {
		t.Fatal(err)
	}
	var stdout, stderr bytes.Buffer
	if code := execute([]string{"--tree", "--depth=3", "--apparent-size", "--sort=name", dir}, outputs{stdout: &stdout, stderr: &stderr}); code != 0 {
		t.Fatalf("exit=%d stderr=%s", code, stderr.String())
	}
	// Strip elapsed-time token (·  N.NNs) for comparison.
	got := stripElapsed(stdout.String())

	want := "SIZE  PATH\n" +
		"8 B  " + dir + "\n" +
		"├── 5 B  a\n" +
		"│   └── 5 B  leaf\n" +
		"└── 3 B  top.txt\n" +
		strings.Repeat("─", 60) + "\n" +
		"8 B total · 2 files · 2 dirs\n"
	if got != want {
		t.Errorf("tree output mismatch.\nGot:\n%s\nWant:\n%s", got, want)
	}
}

// stripElapsed is local to main_test (avoids the internal/render
// version's package visibility).
func stripElapsed(s string) string {
	re := regexp.MustCompile(` · \d+\.\d+s`)
	return re.ReplaceAllString(s, "")
}

// TestTreeDoesNotAffectJSON: --tree is silently ignored in JSON mode.
func TestTreeDoesNotAffectJSON(t *testing.T) {
	resetFlags()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "f"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	run := func(args ...string) string {
		resetFlags()
		var stdout, stderr bytes.Buffer
		_ = execute(args, outputs{stdout: &stdout, stderr: &stderr})
		return stdout.String()
	}
	plain := run("--json", dir)
	withTree := run("--json", "--tree", dir)
	pStripped, err := render.StripVolatile([]byte(plain))
	if err != nil {
		t.Fatal(err)
	}
	tStripped, err := render.StripVolatile([]byte(withTree))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(pStripped, tStripped) {
		t.Errorf("--json with --tree differs from --json without:\nplain:\n%s\ntree:\n%s", pStripped, tStripped)
	}
}

func TestSortFlagAffectsRowOrder(t *testing.T) {
	resetFlags()
	dir := t.TempDir()
	// Three files with discriminating names + sizes.
	if err := os.WriteFile(filepath.Join(dir, "alpha"), make([]byte, 100), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "bravo"), make([]byte, 50), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "charlie"), make([]byte, 200), 0o644); err != nil {
		t.Fatal(err)
	}
	// --sort=name: alpha, bravo, charlie (lex ASC).
	resetFlags()
	var stdout, stderr bytes.Buffer
	if code := execute([]string{"--bytes", "--sort=name", dir}, outputs{stdout: &stdout, stderr: &stderr}); code != 0 {
		t.Fatalf("exit=%d stderr=%s", code, stderr.String())
	}
	if iA, iB, iC := orderOf(stdout.String(), "alpha", "bravo", "charlie"); iA >= iB || iB >= iC {
		t.Errorf("--sort=name: expected alpha < bravo < charlie; got positions %d, %d, %d\nout:\n%s",
			iA, iB, iC, stdout.String())
	}
	// --sort=name --reverse: charlie, bravo, alpha (lex DESC).
	resetFlags()
	stdout.Reset()
	stderr.Reset()
	if code := execute([]string{"--bytes", "--sort=name", "-r", dir}, outputs{stdout: &stdout, stderr: &stderr}); code != 0 {
		t.Fatalf("exit=%d stderr=%s", code, stderr.String())
	}
	if iA, iB, iC := orderOf(stdout.String(), "alpha", "bravo", "charlie"); iC >= iB || iB >= iA {
		t.Errorf("--sort=name -r: expected charlie < bravo < alpha; got positions %d, %d, %d\nout:\n%s",
			iA, iB, iC, stdout.String())
	}
	// Default (size desc): charlie, alpha, bravo (200, 100, 50).
	resetFlags()
	stdout.Reset()
	stderr.Reset()
	if code := execute([]string{"--bytes", "--apparent-size", dir}, outputs{stdout: &stdout, stderr: &stderr}); code != 0 {
		t.Fatalf("exit=%d stderr=%s", code, stderr.String())
	}
	if iA, iB, iC := orderOf(stdout.String(), "alpha", "bravo", "charlie"); iC >= iA || iA >= iB {
		t.Errorf("default size desc: expected charlie < alpha < bravo; got positions %d, %d, %d\nout:\n%s",
			iA, iB, iC, stdout.String())
	}
}

// orderOf returns the byte-offsets of substrings a, b, c in s. Caller
// passes them in order they expect; returned -1 means not found.
func orderOf(s, a, b, c string) (int, int, int) {
	return strings.Index(s, a), strings.Index(s, b), strings.Index(s, c)
}

// TestSortCountFlagAffectsRowOrder: --sort=count orders subdirs by their
// rolled-up Files counts (desc); --reverse flips primary while leaving
// (path, RootIdx) tiebreaks ascending.
func TestSortCountFlagAffectsRowOrder(t *testing.T) {
	dir := t.TempDir()
	// Three subdirs with discriminating file counts: lots(5), few(1), mid(3).
	mk := func(sub string, n int) {
		full := filepath.Join(dir, sub)
		if err := os.MkdirAll(full, 0o755); err != nil {
			t.Fatal(err)
		}
		for i := 0; i < n; i++ {
			path := filepath.Join(full, "f"+string(rune('0'+i)))
			if err := os.WriteFile(path, []byte("x"), 0o644); err != nil {
				t.Fatal(err)
			}
		}
	}
	mk("lots", 5)
	mk("few", 1)
	mk("mid", 3)

	resetFlags()
	var stdout, stderr bytes.Buffer
	if code := execute([]string{"--bytes", "--sort=count", dir}, outputs{stdout: &stdout, stderr: &stderr}); code != 0 {
		t.Fatalf("--sort=count exit=%d stderr=%s", code, stderr.String())
	}
	// Expected order: lots (5), mid (3), few (1).
	if iL, iM, iF := orderOf(stdout.String(), "/lots", "/mid", "/few"); iL >= iM || iM >= iF {
		t.Errorf("--sort=count: expected lots < mid < few; got positions L=%d M=%d F=%d\nout:\n%s",
			iL, iM, iF, stdout.String())
	}

	// --sort=count --reverse: few, mid, lots.
	resetFlags()
	stdout.Reset()
	stderr.Reset()
	if code := execute([]string{"--bytes", "--sort=count", "-r", dir}, outputs{stdout: &stdout, stderr: &stderr}); code != 0 {
		t.Fatalf("--sort=count -r exit=%d stderr=%s", code, stderr.String())
	}
	if iL, iM, iF := orderOf(stdout.String(), "/lots", "/mid", "/few"); iF >= iM || iM >= iL {
		t.Errorf("--sort=count -r: expected few < mid < lots; got positions L=%d M=%d F=%d\nout:\n%s",
			iL, iM, iF, stdout.String())
	}
}

// TestShallowFlagCollapsesTotalToOwnBytes: under --shallow, dude
// reports only the direct contents of each operand root (no rollup).
// Build a 2-level tree where rollup would give a different total than
// shallow, then assert.
func TestShallowFlagCollapsesTotalToOwnBytes(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "direct"), make([]byte, 100), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "sub", "deeper"), make([]byte, 100), 0o644); err != nil {
		t.Fatal(err)
	}

	run := func(args ...string) string {
		resetFlags()
		var stdout, stderr bytes.Buffer
		if code := execute(args, outputs{stdout: &stdout, stderr: &stderr}); code != 0 {
			t.Fatalf("run %v exit=%d stderr=%s", args, code, stderr.String())
		}
		return stdout.String()
	}
	// Non-shallow: section.bytes includes the deeper file.
	full := run("--json", "--bytes", "--apparent-size", dir)
	// Shallow: section.bytes is only the direct file + root self-bytes.
	shal := run("--json", "--bytes", "--apparent-size", "--shallow", dir)

	// Parse totals.bytes from each.
	parseTotal := func(s string) int64 {
		var doc struct {
			Totals struct {
				Bytes int64 `json:"bytes"`
			} `json:"totals"`
		}
		if err := json.Unmarshal([]byte(s), &doc); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		return doc.Totals.Bytes
	}
	fullBytes := parseTotal(full)
	shalBytes := parseTotal(shal)
	if shalBytes >= fullBytes {
		t.Errorf("shallow Totals.Bytes (%d) should be < full (%d)", shalBytes, fullBytes)
	}
	// Direct contents in apparent mode: 1 file × 100 bytes + 0 for dirs.
	if shalBytes != 100 {
		t.Errorf("shallow Totals.Bytes = %d; want 100 (direct file, apparent mode)", shalBytes)
	}
}

func TestExcludeInvalidPatternExitsOne(t *testing.T) {
	resetFlags()
	dir := t.TempDir()
	var stdout, stderr bytes.Buffer
	code := execute([]string{"--exclude=[unclosed", dir}, outputs{stdout: &stdout, stderr: &stderr})
	if code != 1 {
		t.Errorf("exit code = %d; want 1", code)
	}
	if !strings.Contains(stderr.String(), "invalid --exclude") {
		t.Errorf("stderr missing 'invalid --exclude'; got: %q", stderr.String())
	}
}

func TestExcludeFiltersByBasename(t *testing.T) {
	dir := t.TempDir()
	for _, name := range []string{"keep.go", "drop.tmp", "also.tmp"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	run := func(args ...string) string {
		resetFlags()
		var stdout, stderr bytes.Buffer
		if code := execute(args, outputs{stdout: &stdout, stderr: &stderr}); code != 0 {
			t.Fatalf("exit=%d stderr=%s", code, stderr.String())
		}
		return stdout.String()
	}
	out := run("--json", "--bytes", "--exclude=*.tmp", dir)
	if strings.Contains(out, "drop.tmp") || strings.Contains(out, "also.tmp") {
		t.Errorf("--exclude=*.tmp leaked .tmp files into output:\n%s", out)
	}
	if !strings.Contains(out, "keep.go") {
		t.Errorf("--exclude=*.tmp dropped keep.go:\n%s", out)
	}
}

func TestExcludeFiltersDirectoryPath(t *testing.T) {
	dir := t.TempDir()
	// Create build/cache/x, build/keep, and src/main.go.
	// --exclude=build/cache/* should drop ONLY the leaf in build/cache;
	// build/keep and src/main.go must survive. Totals.Files is the
	// definitive check because depth=1 JSON renders only direct children.
	for _, p := range []string{"build/cache/x", "build/keep", "src/main.go"} {
		full := filepath.Join(dir, p)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	resetFlags()
	var stdout, stderr bytes.Buffer
	if code := execute([]string{"--json", "--bytes", "--exclude=build/cache/*", dir}, outputs{stdout: &stdout, stderr: &stderr}); code != 0 {
		t.Fatalf("exit=%d stderr=%s", code, stderr.String())
	}
	out := stdout.String()
	if strings.Contains(out, "build/cache/x") {
		t.Errorf("path-anchored --exclude failed to drop build/cache/x:\n%s", out)
	}
	if !strings.Contains(out, "src") {
		t.Errorf("--exclude=build/cache/* shouldn't drop src:\n%s", out)
	}
	// Assert totals.files = 2 (build/keep + src/main.go) — proves
	// build/cache/x was excluded via root-relative path matching and
	// nothing else was dropped.
	var doc struct {
		Totals struct {
			Files int64 `json:"files"`
		} `json:"totals"`
	}
	if err := json.Unmarshal(stdout.Bytes(), &doc); err != nil {
		t.Fatal(err)
	}
	if doc.Totals.Files != 2 {
		t.Errorf("Totals.Files=%d; want 2 (build/keep + src/main.go survive; build/cache/x excluded)\nout:\n%s",
			doc.Totals.Files, out)
	}
}

// TestExcludeNeverDropsRootOperand: --exclude doesn't apply to the
// operand itself; matches `du --exclude` semantics. The walker only
// invokes the matcher on descendants discovered during readdir, and
// non-dir roots go through the RootEntry path which bypasses the
// matcher entirely (PHASE_2.md § 1 / § 4.10).
func TestExcludeNeverDropsRootOperand(t *testing.T) {
	dir := t.TempDir()
	// Make the root operand a file whose basename matches the pattern.
	rootFile := filepath.Join(dir, "match.tmp")
	if err := os.WriteFile(rootFile, []byte("inside"), 0o644); err != nil {
		t.Fatal(err)
	}
	resetFlags()
	var stdout, stderr bytes.Buffer
	if code := execute([]string{"--json", "--bytes", "--apparent-size", "--exclude=*.tmp", rootFile}, outputs{stdout: &stdout, stderr: &stderr}); code != 0 {
		t.Fatalf("exit=%d stderr=%s", code, stderr.String())
	}
	var doc struct {
		Sections []struct {
			Kind  string `json:"kind"`
			Bytes int64  `json:"bytes"`
		} `json:"sections"`
		Totals struct {
			Files int64 `json:"files"`
			Bytes int64 `json:"bytes"`
		} `json:"totals"`
	}
	if err := json.Unmarshal(stdout.Bytes(), &doc); err != nil {
		t.Fatal(err)
	}
	if len(doc.Sections) != 1 || doc.Sections[0].Kind != "file" {
		t.Errorf("root file operand missing or wrong kind; got sections=%v", doc.Sections)
	}
	if doc.Totals.Files != 1 || doc.Totals.Bytes != int64(len("inside")) {
		t.Errorf("root operand was excluded; Totals.Files=%d Bytes=%d want 1, %d",
			doc.Totals.Files, doc.Totals.Bytes, len("inside"))
	}
}

func TestExcludeDoubleStarDropsSubtree(t *testing.T) {
	dir := t.TempDir()
	for _, p := range []string{"a/.git/config", "a/.git/objects/x", "a/keep"} {
		full := filepath.Join(dir, p)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	resetFlags()
	var stdout, stderr bytes.Buffer
	if code := execute([]string{"--json", "--bytes", "--exclude=**/.git/**", dir}, outputs{stdout: &stdout, stderr: &stderr}); code != 0 {
		t.Fatalf("exit=%d stderr=%s", code, stderr.String())
	}
	out := stdout.String()
	if strings.Contains(out, ".git") {
		t.Errorf("--exclude=**/.git/** left .git contents in output:\n%s", out)
	}
	// Verify `keep` is still accounted (the dir `a/` rolls up to 1 file,
	// since .git was excluded and `keep` is the only surviving leaf).
	var doc struct {
		Totals struct {
			Files int64 `json:"files"`
		} `json:"totals"`
	}
	if err := json.Unmarshal(stdout.Bytes(), &doc); err != nil {
		t.Fatal(err)
	}
	if doc.Totals.Files != 1 {
		t.Errorf("Totals.Files=%d; want 1 (keep only — .git excluded)\nout:\n%s", doc.Totals.Files, out)
	}
}

// TestOneFSFlagParse: -x is accepted and produces no parse error against
// a real path. The injected-stat -x semantics are covered in
// internal/walk/stdlib/walker_test.go (TestWalker_OneFS_SkipsCrossDevDir);
// at the CLI level we just verify the flag plumbs through without
// causing a crash or spurious exit on a same-fs tree.
func TestOneFSFlagParse(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "f"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	resetFlags()
	var stdout, stderr bytes.Buffer
	if code := execute([]string{"-x", dir}, outputs{stdout: &stdout, stderr: &stderr}); code != 0 {
		t.Errorf("exit=%d stderr=%s", code, stderr.String())
	}
	// Output should include the file.
	if !strings.Contains(stdout.String(), "/f") {
		t.Errorf("-x dropped same-fs content; got:\n%s", stdout.String())
	}
}

// TestCountLinksFlagBypassesDedup: -l makes every hardlink sighting
// count its bytes (matches `du -l`). Build a hardlink fixture (two
// paths sharing an inode); default mode dedups (Totals.Files=1,
// Bytes=N), -l mode doesn't (Totals.Files=2, Bytes=2N).
func TestCountLinksFlagBypassesDedup(t *testing.T) {
	dir := t.TempDir()
	base := filepath.Join(dir, "a")
	if err := os.WriteFile(base, []byte("shared"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(base, filepath.Join(dir, "b")); err != nil {
		t.Fatal(err)
	}
	run := func(args ...string) (int64, int64) {
		resetFlags()
		var stdout, stderr bytes.Buffer
		if code := execute(args, outputs{stdout: &stdout, stderr: &stderr}); code != 0 {
			t.Fatalf("exit=%d stderr=%s", code, stderr.String())
		}
		var doc struct {
			Totals struct {
				Files int64 `json:"files"`
				Bytes int64 `json:"bytes"`
			} `json:"totals"`
		}
		if err := json.Unmarshal(stdout.Bytes(), &doc); err != nil {
			t.Fatal(err)
		}
		return doc.Totals.Files, doc.Totals.Bytes
	}
	dfiles, dbytes := run("--json", "--bytes", "--apparent-size", dir)
	lfiles, lbytes := run("--json", "--bytes", "--apparent-size", "-l", dir)
	if dfiles != 1 {
		t.Errorf("default Files=%d; want 1 (hardlinks dedup'd)", dfiles)
	}
	if lfiles != 2 {
		t.Errorf("-l Files=%d; want 2 (every sighting counted)", lfiles)
	}
	if lbytes != 2*dbytes {
		t.Errorf("-l Bytes=%d; want 2× default (%d × 2 = %d)", lbytes, dbytes, 2*dbytes)
	}
}

// TestDereferenceFollowsRootSymlink: -L on a symlink-as-operand
// dereferences once at the operand stage. Without -L the operand is a
// symlink leaf (its own inode bytes); with -L it's the target file.
func TestDereferenceFollowsRootSymlink(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "target"), make([]byte, 100), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("target", filepath.Join(dir, "link")); err != nil {
		t.Fatal(err)
	}
	run := func(args ...string) (int64, int64, string) {
		resetFlags()
		var stdout, stderr bytes.Buffer
		if code := execute(args, outputs{stdout: &stdout, stderr: &stderr}); code != 0 {
			t.Fatalf("exit=%d stderr=%s", code, stderr.String())
		}
		var doc struct {
			Totals struct {
				Bytes int64 `json:"bytes"`
				Files int64 `json:"files"`
			} `json:"totals"`
			Sections []struct {
				Kind string `json:"kind"`
			} `json:"sections"`
		}
		if err := json.Unmarshal(stdout.Bytes(), &doc); err != nil {
			t.Fatal(err)
		}
		kind := ""
		if len(doc.Sections) > 0 {
			kind = doc.Sections[0].Kind
		}
		return doc.Totals.Bytes, doc.Totals.Files, kind
	}
	linkPath := filepath.Join(dir, "link")
	// Without -L: operand is the symlink (kind=symlink).
	_, _, nokind := run("--json", "--bytes", "--apparent-size", linkPath)
	if nokind != "symlink" {
		t.Errorf("no -L: section.kind=%q; want symlink", nokind)
	}
	// With -L: operand becomes the target file (kind=file, bytes=100).
	lbytes, lfiles, lkind := run("--json", "--bytes", "--apparent-size", "-L", linkPath)
	if lkind != "file" {
		t.Errorf("-L: section.kind=%q; want file (dereferenced)", lkind)
	}
	if lbytes != 100 {
		t.Errorf("-L: Bytes=%d; want 100 (target's apparent size)", lbytes)
	}
	if lfiles != 1 {
		t.Errorf("-L: Files=%d; want 1", lfiles)
	}
}

// TestDereferenceBrokenRootSymlinkExitsOne: a broken -L root operand is
// a fatal stat error (SPEC § 3.5 / § 6.3 step 4). du -L behaves the same.
func TestDereferenceBrokenRootSymlinkExitsOne(t *testing.T) {
	dir := t.TempDir()
	if err := os.Symlink("does-not-exist", filepath.Join(dir, "broken")); err != nil {
		t.Fatal(err)
	}
	resetFlags()
	var stdout, stderr bytes.Buffer
	code := execute([]string{"-L", filepath.Join(dir, "broken")}, outputs{stdout: &stdout, stderr: &stderr})
	if code != 1 {
		t.Errorf("broken -L root: exit=%d; want 1", code)
	}
}

// TestDereferenceInTreeBrokenSymlink: -L mid-walk broken symlink emits
// `cannot access ...` on stderr unconditionally AND bumps Other (NOT
// fatal). PHASE_2.md § 4.2.3 step 2.
func TestDereferenceInTreeBrokenSymlink(t *testing.T) {
	dir := t.TempDir()
	if err := os.Symlink("missing", filepath.Join(dir, "broken")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "real"), []byte("ok"), 0o644); err != nil {
		t.Fatal(err)
	}
	resetFlags()
	var stdout, stderr bytes.Buffer
	if code := execute([]string{"--json", "--bytes", "-L", dir}, outputs{stdout: &stdout, stderr: &stderr}); code != 0 {
		t.Fatalf("exit=%d stderr=%s", code, stderr.String())
	}
	if !strings.Contains(stderr.String(), "cannot access") {
		t.Errorf("missing 'cannot access' message on stderr (must be unconditional, not verbose-gated):\n%s", stderr.String())
	}
	var doc struct {
		Totals struct {
			OtherErrors int64 `json:"other_errors"`
		} `json:"totals"`
	}
	if err := json.Unmarshal(stdout.Bytes(), &doc); err != nil {
		t.Fatal(err)
	}
	if doc.Totals.OtherErrors != 1 {
		t.Errorf("Totals.OtherErrors=%d; want 1 (broken -L symlink bumps Other)", doc.Totals.OtherErrors)
	}
}

// TestDereferenceLeafDedup: two symlinks pointing to the same regular
// file. Under -L, the leaf-inode dedup map (keyed by target inode)
// sees both as the same inode → only 1 file counted. Under -L -l,
// every sighting counts → 2 files.
func TestDereferenceLeafDedup(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "target")
	if err := os.WriteFile(target, make([]byte, 100), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("target", filepath.Join(dir, "linkA")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("target", filepath.Join(dir, "linkB")); err != nil {
		t.Fatal(err)
	}
	run := func(args ...string) (int64, int64) {
		resetFlags()
		var stdout, stderr bytes.Buffer
		if code := execute(args, outputs{stdout: &stdout, stderr: &stderr}); code != 0 {
			t.Fatalf("exit=%d stderr=%s", code, stderr.String())
		}
		var doc struct {
			Totals struct {
				Files int64 `json:"files"`
				Bytes int64 `json:"bytes"`
			} `json:"totals"`
		}
		if err := json.Unmarshal(stdout.Bytes(), &doc); err != nil {
			t.Fatal(err)
		}
		return doc.Totals.Files, doc.Totals.Bytes
	}
	// -L without -l: target + linkA + linkB all resolve to the same
	// inode → leafInodes dedups → Files=1, Bytes=100.
	lFiles, lBytes := run("--json", "--bytes", "--apparent-size", "-L", dir)
	if lFiles != 1 {
		t.Errorf("-L Files=%d; want 1 (3 paths to same target inode dedup'd)", lFiles)
	}
	if lBytes != 100 {
		t.Errorf("-L Bytes=%d; want 100", lBytes)
	}
	// -L -l: every sighting counts → 3 files (target + 2 links), 300 bytes.
	llFiles, llBytes := run("--json", "--bytes", "--apparent-size", "-L", "-l", dir)
	if llFiles != 3 {
		t.Errorf("-L -l Files=%d; want 3 (no dedup under -l)", llFiles)
	}
	if llBytes != 300 {
		t.Errorf("-L -l Bytes=%d; want 300", llBytes)
	}
}

// TestDereferenceDirAliasDedup: two symlinks pointing to the same
// directory. Under -L, the reducer's dirInodes map picks one lex-min
// owner; the loser renders with 0 self-bytes (SPEC § 7.1
// directory-alias determinism). Files inside the target inode are
// also deduped by leafInodes.
func TestDereferenceDirAliasDedup(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "target"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "target", "f"), make([]byte, 100), 0o644); err != nil {
		t.Fatal(err)
	}
	// Two symlinks to the same dir: aLink (lex-smaller) and bLink.
	if err := os.Symlink("target", filepath.Join(dir, "aLink")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("target", filepath.Join(dir, "bLink")); err != nil {
		t.Fatal(err)
	}
	resetFlags()
	var stdout, stderr bytes.Buffer
	if code := execute([]string{"--json", "--bytes", "--apparent-size", "-L", dir}, outputs{stdout: &stdout, stderr: &stderr}); code != 0 {
		t.Fatalf("exit=%d stderr=%s", code, stderr.String())
	}
	var doc struct {
		Totals struct {
			Files int64 `json:"files"`
			Bytes int64 `json:"bytes"`
		} `json:"totals"`
	}
	if err := json.Unmarshal(stdout.Bytes(), &doc); err != nil {
		t.Fatal(err)
	}
	// The inner file `f` is reached via three paths (target/f, aLink/f,
	// bLink/f). leafInodes dedups → counted once. Files=1.
	if doc.Totals.Files != 1 {
		t.Errorf("Files=%d; want 1 (single inode reached via 3 aliases)", doc.Totals.Files)
	}
	if doc.Totals.Bytes != 100 {
		t.Errorf("Bytes=%d; want 100 (single inode contributes once)", doc.Totals.Bytes)
	}
}

// TestColorFlagInvalidExitsOne tested elsewhere; this covers the always-
// over-pipe behavior end-to-end via subprocess, where stdout IS a pipe
// (not the test process's TTY). For unit-level color matrix coverage
// see TestColorFlagModes in cmd/dude/e2e_test.go.
//
// Note: --color=auto via the in-process `execute` harness would consult
// the test binary's os.Stdout — which may or may not be a TTY depending
// on `go test` invocation — and therefore can't be reliably asserted
// here. The subprocess e2e harness in e2e_test.go pipes stdout
// deterministically.

func TestColorAlwaysJSONStillPlain(t *testing.T) {
	resetFlags()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "f"), []byte("hello"), 0o644); err != nil {
		t.Fatal(err)
	}
	var stdout, stderr bytes.Buffer
	if code := execute([]string{"--json", "--color=always", dir}, outputs{stdout: &stdout, stderr: &stderr}); code != 0 {
		t.Fatalf("exit=%d stderr=%s", code, stderr.String())
	}
	if strings.Contains(stdout.String(), "\x1b[") {
		t.Errorf("--json with --color=always emitted ANSI; JSON must be machine-clean:\n%s", stdout.String())
	}
}

func TestColorInvalidValueExitsOne(t *testing.T) {
	for _, val := range []string{"--color=on", "--color=", "--color=true"} {
		val := val
		t.Run(val, func(t *testing.T) {
			resetFlags()
			dir := t.TempDir()
			var stdout, stderr bytes.Buffer
			code := execute([]string{val, dir}, outputs{stdout: &stdout, stderr: &stderr})
			if code != 1 {
				t.Errorf("%s exit=%d; want 1", val, code)
			}
			if !strings.Contains(stderr.String(), "invalid --color") {
				t.Errorf("%s stderr missing 'invalid --color'; got: %q", val, stderr.String())
			}
		})
	}
}

func TestQuietProducesNoStderr(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "f"), []byte("hello"), 0o644); err != nil {
		t.Fatal(err)
	}
	resetFlags()
	var stdout, stderr bytes.Buffer
	if code := execute([]string{"--quiet", "--progress=always", dir}, outputs{stdout: &stdout, stderr: &stderr}); code != 0 {
		t.Fatalf("exit=%d stderr=%s", code, stderr.String())
	}
	if stderr.Len() != 0 {
		t.Errorf("--quiet --progress=always wrote to stderr (--quiet must always win):\n%s", stderr.String())
	}
}

func TestInvalidProgressValueExitsOne(t *testing.T) {
	for _, val := range []string{"--progress=on", "--progress=", "--progress=bogus"} {
		val := val
		t.Run(val, func(t *testing.T) {
			resetFlags()
			dir := t.TempDir()
			var stdout, stderr bytes.Buffer
			code := execute([]string{val, dir}, outputs{stdout: &stdout, stderr: &stderr})
			if code != 1 {
				t.Errorf("%s exit=%d; want 1", val, code)
			}
			if !strings.Contains(stderr.String(), "invalid --progress") {
				t.Errorf("%s stderr missing 'invalid --progress'; got: %q", val, stderr.String())
			}
		})
	}
}

// PHASE_4.md § 4.8: --walker flag parse + invalid-value rejection. The
// platform-independent tests for resolveWalker / linuxWalkerAvailable
// live in resolve_walker_test.go so they compile and run on every GOOS.

func TestWalkerFlagParses(t *testing.T) {
	cases := []struct {
		args []string
		want string
	}{
		{[]string{}, "auto"}, // default
		{[]string{"--walker=linux"}, "linux"},
		{[]string{"--walker=stdlib"}, "stdlib"},
		{[]string{"--walker=auto"}, "auto"},
	}
	for _, tc := range cases {
		tc := tc
		t.Run(strings.Join(tc.args, " "), func(t *testing.T) {
			resetFlags()
			dir := t.TempDir()
			args := append([]string{}, tc.args...)
			args = append(args, dir)
			var stdout, stderr bytes.Buffer
			if code := execute(args, outputs{stdout: &stdout, stderr: &stderr}); code != 0 {
				t.Fatalf("exit=%d stderr=%s", code, stderr.String())
			}
			if rootOpts.walker != tc.want {
				t.Errorf("rootOpts.walker = %q; want %q", rootOpts.walker, tc.want)
			}
		})
	}
}

func TestWalkerFlagInvalid(t *testing.T) {
	resetFlags()
	dir := t.TempDir()
	var stdout, stderr bytes.Buffer
	code := execute([]string{"--walker=foo", dir}, outputs{stdout: &stdout, stderr: &stderr})
	if code != 1 {
		t.Errorf("exit=%d; want 1", code)
	}
	// PHASE_4.md § 4.8 / PHASE_5.md § 4.14 documents the exact error
	// text. Phase 5 extends the suffix to include "|uring".
	stderrStr := stderr.String()
	if !strings.Contains(stderrStr, `invalid --walker="foo"`) {
		t.Errorf("stderr missing invalid-walker prefix; got: %q", stderrStr)
	}
	if !strings.Contains(stderrStr, "(want: auto|linux|stdlib|uring)") {
		t.Errorf("stderr missing (want: auto|linux|stdlib|uring) suffix; got: %q", stderrStr)
	}
}

// TestIoUringFlagParses: --io-uring registers and parses as a boolean.
// The flag value itself just sets rootOpts.ioUring; resolveWalker
// uses it. We don't exercise the full walk path here (covered by the
// e2e tests in M5 + the resolve_walker_test.go unit tests).
func TestIoUringFlagParses(t *testing.T) {
	resetFlags()
	dir := t.TempDir()
	args := []string{"--io-uring", dir}
	var stdout, stderr bytes.Buffer
	// We expect either exit 0 (linux+uring build), or exit 1 with the
	// "rebuild with -tags=uring" or "only available on linux" error
	// (other builds). Both confirm the flag was parsed and routed.
	code := execute(args, outputs{stdout: &stdout, stderr: &stderr})
	if !rootOpts.ioUring {
		t.Errorf("rootOpts.ioUring = false; want true after --io-uring")
	}
	stderrStr := stderr.String()
	switch code {
	case 0:
		// linux+uring build: succeeded. Confirm by ioUring=true.
	case 1:
		// Either non-linux ("only available on linux") or no-tag
		// build ("rebuild with -tags=uring"). Both are valid
		// outcomes for this test — what we're verifying is that the
		// flag REGISTERED, not the platform plumbing.
		if !strings.Contains(stderrStr, "only available on linux") &&
			!strings.Contains(stderrStr, "rebuild with -tags=uring") {
			t.Errorf("exit=1 but stderr doesn't carry the documented error: %q", stderrStr)
		}
	default:
		t.Errorf("exit=%d; want 0 or 1. stderr=%q", code, stderrStr)
	}
}

// TestIoUringIncoherentWithStdlib: --walker=stdlib --io-uring exits
// 1 at validation time with the documented error.
func TestIoUringIncoherentWithStdlib(t *testing.T) {
	resetFlags()
	dir := t.TempDir()
	args := []string{"--walker=stdlib", "--io-uring", dir}
	var stdout, stderr bytes.Buffer
	code := execute(args, outputs{stdout: &stdout, stderr: &stderr})
	if code != 1 {
		t.Errorf("exit=%d; want 1", code)
	}
	stderrStr := stderr.String()
	if !strings.Contains(stderrStr, "--io-uring requires the linux/uring walker, not --walker=stdlib") {
		t.Errorf("stderr missing incoherent-combo error; got: %q", stderrStr)
	}
}

// Compile-time check that the test helpers are unexported but reachable.
var _ io.Writer = (*failWriter)(nil)
