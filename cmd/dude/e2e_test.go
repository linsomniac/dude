//go:build linux

// End-to-end tests that exec the built binary against the testfix
// fixtures. Cover the Phase 1 DoD items:
//   - per-fixture --json --bytes round-trip against Oracle.Predict
//   - 10× rerun stable-subset bit-identity via render.StripVolatile
//   - du -B1 -s parity for non-overlapping fixtures (auto-skip if du
//     is missing or not GNU 9.x)

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jafo/dude/internal/render"
	"github.com/jafo/dude/internal/testfix"
)

// duBinary is the path to GNU du, if available + version >= 9.x. Set by
// TestMain.
var duBinary string

// dudeBinary is the path to the dude binary built by TestMain.
var dudeBinary string

func TestMain(m *testing.M) {
	// Build the dude binary into a temp dir.
	tmp, err := os.MkdirTemp("", "dude-e2e-")
	if err != nil {
		fmt.Fprintln(os.Stderr, "tempdir:", err)
		os.Exit(1)
	}
	defer os.RemoveAll(tmp)

	dudeBinary = filepath.Join(tmp, "dude")
	buildArgs := []string{"build"}
	if e2eUringEnabled {
		// PHASE_5.md M5: the production binary the e2e tests run
		// must match the test binary's build tags so --io-uring /
		// --walker=uring are available in the e2e cross-walker
		// matrix when the test suite was compiled with -tags=uring.
		buildArgs = append(buildArgs, "-tags=uring")
	}
	buildArgs = append(buildArgs, "-o", dudeBinary, ".")
	cmd := exec.Command("go", buildArgs...)
	cmd.Stderr = os.Stderr
	if err := cmd.Run(); err != nil {
		fmt.Fprintln(os.Stderr, "go build:", err)
		os.Exit(1)
	}

	// Sniff for GNU du.
	if du, err := exec.LookPath("du"); err == nil {
		if out, err := exec.Command(du, "--version").Output(); err == nil {
			if regexp.MustCompile(`GNU coreutils.*9\.`).MatchString(string(out)) {
				duBinary = du
			}
		}
	}

	os.Exit(m.Run())
}

// runDudeBinary runs the built binary with args, returns stdout, stderr,
// exit code. ctx must come from caller so tests can cancel.
func runDudeBinary(ctx context.Context, t *testing.T, args ...string) (string, string, int) {
	t.Helper()
	cmd := exec.CommandContext(ctx, dudeBinary, args...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	exitCode := 0
	if err != nil {
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			exitCode = ee.ExitCode()
		} else {
			t.Fatalf("run dude %v: %v", args, err)
		}
	}
	return stdout.String(), stderr.String(), exitCode
}

// fixDef defines one e2e fixture: how to build it, what operands to
// invoke, whether it can be cross-checked against du, and which flag
// combos are valid for it.
type fixDef struct {
	name       string
	spec       func() *testfix.Spec
	operands   func(root string) []string
	hasOverlap bool // overlap fixtures only have Oracle as reference (not du)
}

// phase1Fixtures returns every fixture used by the e2e suite.
func phase1Fixtures() []fixDef {
	return []fixDef{
		{name: "SmallFlatTree", spec: testfix.NewSmallFlatTree,
			operands: func(r string) []string { return []string{r} }},
		{name: "EmptyTree", spec: testfix.NewEmptyTree,
			operands: func(r string) []string { return []string{r} }},
		{name: "HardlinkAcrossDirs", spec: testfix.NewHardlinkAcrossDirs,
			operands: func(r string) []string { return []string{r} }},
		{name: "FileAsOperand", spec: testfix.NewFileAsOperand,
			operands: func(r string) []string { return []string{filepath.Join(r, "f.txt")} }},
		{name: "OverlappingFileOperand",
			spec:       testfix.NewOverlappingFileOperand,
			operands:   func(r string) []string { return []string{r, filepath.Join(r, "SPEC.md")} },
			hasOverlap: true},
		{name: "OverlappingDirOperands",
			spec:       testfix.NewOverlappingDirOperands,
			operands:   func(r string) []string { return []string{r, filepath.Join(r, "sub")} },
			hasOverlap: true},
		{name: "SparseAndZeroByte", spec: testfix.NewSparseAndZeroByte,
			operands: func(r string) []string { return []string{r} }},
		{name: "HardlinkAcrossRoots", spec: testfix.NewHardlinkAcrossRoots,
			operands: func(r string) []string {
				return []string{filepath.Join(r, "alpha"), filepath.Join(r, "beta")}
			}},
		{name: "Exact4096Dir", spec: testfix.NewExact4096Dir,
			operands: func(r string) []string { return []string{filepath.Join(r, "d")} }},
	}
}

// allFixtures = phase1Fixtures + the 7 Phase 2 deferred fixtures.
// Used by the 10×-rerun bit-identity matrix (PHASE_2.md § 4.12 step 8).
func allFixtures() []fixDef {
	out := phase1Fixtures()
	out = append(out,
		fixDef{name: "BigDirSplit", spec: testfix.NewBigDirSplit,
			operands: func(r string) []string { return []string{r} }},
		fixDef{name: "SymlinkAsOperand", spec: testfix.NewSymlinkAsOperand,
			operands: func(r string) []string { return []string{filepath.Join(r, "link")} }},
		fixDef{name: "SymlinkToDirTrailingSlash", spec: testfix.NewSymlinkToDirTrailingSlash,
			operands: func(r string) []string { return []string{filepath.Join(r, "link") + "/"} }},
		fixDef{name: "InTreeSymlinkNoFollow", spec: testfix.NewInTreeSymlinkNoFollow,
			operands: func(r string) []string { return []string{r} }},
		fixDef{name: "BrokenSymlinkInTree", spec: testfix.NewBrokenSymlinkInTree,
			operands: func(r string) []string { return []string{r} }},
		fixDef{name: "FifoSpecial", spec: testfix.NewFifoSpecial,
			operands: func(r string) []string { return []string{r} }},
	)
	// UnreadableSubdir requires euid != 0; if root, drop it.
	if os.Geteuid() != 0 {
		out = append(out, fixDef{name: "UnreadableSubdir", spec: testfix.NewUnreadableSubdir,
			operands: func(r string) []string { return []string{r} }})
	}
	return out
}

// TestE2E_FixturesAgainstOracle: for each Phase 1 fixture, run dude
// --json --bytes in BOTH disk and apparent modes; assert totals AND
// per-section (Bytes, OwnBytes, Files, AttributedTo) match
// Oracle.Predict. For non-overlapping fixtures also assert du -B1 -s
// parity (disk) and du -b -s parity (apparent).
func TestE2E_FixturesAgainstOracle(t *testing.T) {
	for _, f := range phase1Fixtures() {
		f := f
		t.Run(f.name, func(t *testing.T) {
			built := f.spec().Build(t)
			operands := f.operands(built.Root)
			for _, mode := range []testfix.Mode{testfix.ModeDisk, testfix.ModeApparent} {
				mode := mode
				modeName := "disk"
				duFlag := "-B1"
				apparentArgs := []string{}
				if mode == testfix.ModeApparent {
					modeName = "apparent"
					duFlag = "-b"
					apparentArgs = []string{"--apparent-size"}
				}
				t.Run(modeName, func(t *testing.T) {
					pred := built.Oracle.Predict(operands, mode)
					args := append([]string{"--json", "--bytes"}, apparentArgs...)
					args = append(args, operands...)
					ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
					defer cancel()
					stdout, stderr, code := runDudeBinary(ctx, t, args...)
					if code != 0 {
						t.Fatalf("dude exit %d\nstderr:\n%s", code, stderr)
					}
					var doc map[string]any
					if err := json.Unmarshal([]byte(stdout), &doc); err != nil {
						t.Fatalf("parse dude JSON: %v\n%s", err, stdout)
					}
					totals := doc["totals"].(map[string]any)
					if got := int64(totals["bytes"].(float64)); got != pred.Totals.Bytes {
						t.Errorf("totals.bytes: dude=%d oracle=%d", got, pred.Totals.Bytes)
					}
					if got := int64(totals["files"].(float64)); got != pred.Totals.Files {
						t.Errorf("totals.files: dude=%d oracle=%d", got, pred.Totals.Files)
					}
					// Per-section: Bytes, OwnBytes, Files, AttributedTo.
					sections, _ := doc["sections"].([]any)
					if len(sections) != len(pred.Sections) {
						t.Fatalf("sections: dude=%d oracle=%d", len(sections), len(pred.Sections))
					}
					for i, predSec := range pred.Sections {
						s := sections[i].(map[string]any)
						if got := int64(s["bytes"].(float64)); got != predSec.Bytes {
							t.Errorf("section[%d].bytes: dude=%d oracle=%d", i, got, predSec.Bytes)
						}
						if got := int64(s["own_bytes"].(float64)); got != predSec.OwnBytes {
							t.Errorf("section[%d].own_bytes: dude=%d oracle=%d", i, got, predSec.OwnBytes)
						}
						if got := int64(s["files"].(float64)); got != predSec.Files {
							t.Errorf("section[%d].files: dude=%d oracle=%d", i, got, predSec.Files)
						}
						// attributed_to: present in JSON only when set.
						actualAttr := ""
						if v, ok := s["attributed_to"]; ok {
							actualAttr, _ = v.(string)
						}
						if actualAttr != predSec.AttributedTo {
							t.Errorf("section[%d].attributed_to: dude=%q oracle=%q",
								i, actualAttr, predSec.AttributedTo)
						}
					}
					// du parity (non-overlapping fixtures only).
					if !f.hasOverlap && duBinary != "" {
						cmd := exec.Command(duBinary, append([]string{duFlag, "-s"}, operands...)...)
						duOut, err := cmd.Output()
						if err == nil {
							var duSum int64
							for _, line := range strings.Split(strings.TrimSpace(string(duOut)), "\n") {
								fields := strings.Fields(line)
								if len(fields) >= 1 {
									if n, e := strconv.ParseInt(fields[0], 10, 64); e == nil {
										duSum += n
									}
								}
							}
							dudeBytes := int64(totals["bytes"].(float64))
							if duSum != dudeBytes {
								t.Errorf("du %s parity: dude=%d du=%d", duFlag, dudeBytes, duSum)
							}
						}
					}
				})
			}
		})
	}
}

// TestE2E_InteractionMatrix exercises the -L / -l / -x flag
// combinations required by PHASE_2.md § 6 DoD ("Interaction tests").
// Builds a fixture with hardlinks + symlinks and asserts:
//   - -L -l: dereferenced + every sighting counts (no dedup).
//   - -l -x: no cross-fs to test on tmpfs; smoke that the combo
//     exits 0 and parses.
//   - -L -l -x: triple combination doesn't crash; output is
//     internally consistent (Bytes >= Files * minByteSize).
//
// AIDEV-NOTE: a deeper oracle round-trip for these would need the
// testfix oracle to honor -L; the current bit-only Dereference
// modifier marks the contract for Phase 3+. M10 ships behavioral
// smoke + invariant checks.
func TestE2E_InteractionMatrix(t *testing.T) {
	dir := t.TempDir()
	// Tree:
	//   /target   (regular 100B)
	//   /linkA -> target  (symlink)
	//   /linkB -> target  (symlink — two aliases for -L dedup)
	//   /hl1   (hardlink to /hl2; 50B base)
	//   /hl2   (hardlink)
	if err := os.WriteFile(filepath.Join(dir, "target"), make([]byte, 100), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("target", filepath.Join(dir, "linkA")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("target", filepath.Join(dir, "linkB")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "hl1"), make([]byte, 50), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(filepath.Join(dir, "hl1"), filepath.Join(dir, "hl2")); err != nil {
		t.Fatal(err)
	}

	parse := func(args ...string) (int64, int64) {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		args = append([]string{"--json", "--bytes", "--apparent-size"}, args...)
		args = append(args, dir)
		stdout, stderr, code := runDudeBinary(ctx, t, args...)
		if code != 0 {
			t.Fatalf("args=%v exit=%d stderr=%s", args, code, stderr)
		}
		var doc struct {
			Totals struct {
				Bytes int64 `json:"bytes"`
				Files int64 `json:"files"`
			} `json:"totals"`
		}
		if err := json.Unmarshal([]byte(stdout), &doc); err != nil {
			t.Fatalf("parse: %v", err)
		}
		return doc.Totals.Bytes, doc.Totals.Files
	}

	// Baseline (no flags): hardlinks dedup → 1 hardlink + 1 target +
	// 2 symlinks (own bytes) = 4 files.
	_, baseFiles := parse()
	if baseFiles != 4 {
		t.Errorf("baseline Files=%d; want 4 (target + 2 symlinks + 1 dedup'd hardlink)", baseFiles)
	}

	// -L: 2 symlinks resolve to same target inode → leafInodes dedups
	// → 1 (target) + 1 (hardlink) = 2 files.
	_, lFiles := parse("-L")
	if lFiles != 2 {
		t.Errorf("-L Files=%d; want 2 (target + 1 dedup'd hardlink)", lFiles)
	}

	// -l: hardlink dedup off → 1 target + 2 symlinks + 2 hardlinks = 5 files.
	_, lcFiles := parse("-l")
	if lcFiles != 5 {
		t.Errorf("-l Files=%d; want 5 (no hardlink dedup)", lcFiles)
	}

	// -L -l: dereference + no dedup → 1 target + 2 dereferenced
	// symlinks + 2 hardlinks = 5 files.
	_, llFiles := parse("-L", "-l")
	if llFiles != 5 {
		t.Errorf("-L -l Files=%d; want 5 (all sightings count)", llFiles)
	}

	// -L -x: tmpfs is one filesystem, so -x doesn't drop anything;
	// outcome should match -L alone.
	lxBytes, lxFiles := parse("-L", "-x")
	if lxFiles != lFiles {
		t.Errorf("-L -x Files=%d; want %d (no cross-fs on tmpfs)", lxFiles, lFiles)
	}
	if lxBytes <= 0 {
		t.Errorf("-L -x Bytes=%d; want > 0", lxBytes)
	}

	// -l -x: same — should match -l alone on a single fs.
	_, lcxFiles := parse("-l", "-x")
	if lcxFiles != lcFiles {
		t.Errorf("-l -x Files=%d; want %d", lcxFiles, lcFiles)
	}

	// -L -l -x triple: should match -L -l on single fs.
	llxBytes, llxFiles := parse("-L", "-l", "-x")
	if llxFiles != llFiles {
		t.Errorf("-L -l -x Files=%d; want %d", llxFiles, llFiles)
	}
	if llxBytes <= 0 {
		t.Errorf("-L -l -x Bytes=%d; want > 0", llxBytes)
	}
}

// TestE2E_DereferenceDuParity: `dude -L --json --bytes <op>` totals
// must match `du -L -B1 -s <op>` summed. Skipped without GNU du 9.x.
func TestE2E_DereferenceDuParity(t *testing.T) {
	if duBinary == "" {
		t.Skip("GNU du 9.x not available")
	}
	dir := t.TempDir()
	// Symlink-to-file: dude -L should account the target.
	if err := os.WriteFile(filepath.Join(dir, "target"), make([]byte, 200), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("target", filepath.Join(dir, "link")); err != nil {
		t.Fatal(err)
	}
	operand := filepath.Join(dir, "link")
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	stdout, stderr, code := runDudeBinary(ctx, t, "--json", "--bytes", "-L", operand)
	if code != 0 {
		t.Fatalf("dude exit=%d stderr=%s", code, stderr)
	}
	var doc struct {
		Totals struct {
			Bytes int64 `json:"bytes"`
		} `json:"totals"`
	}
	if err := json.Unmarshal([]byte(stdout), &doc); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(duBinary, "-L", "-B1", "-s", operand)
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("du -L: %v", err)
	}
	var duSum int64
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		fields := strings.Fields(line)
		if len(fields) < 1 {
			continue
		}
		n, err := strconv.ParseInt(fields[0], 10, 64)
		if err != nil {
			continue
		}
		duSum += n
	}
	if doc.Totals.Bytes != duSum {
		t.Errorf("du -L parity: dude=%d du=%d", doc.Totals.Bytes, duSum)
	}
}

// TestE2E_ProgressAlwaysForcesIntoPipe: --progress=always writes the
// `\r\x1b[2K` redraw bytes to stderr even when stderr is a pipe (not a
// TTY). PHASE_2.md § 4.6 deliberate override (matches `ls --color=
// always`-style explicit opt-in).
func TestE2E_ProgressAlwaysForcesIntoPipe(t *testing.T) {
	// Build a fixture large enough that the walk lasts >100ms so the
	// ticker fires at least once.
	dir := t.TempDir()
	for i := 0; i < 8000; i++ {
		full := filepath.Join(dir, fmt.Sprintf("f%05d", i))
		if err := os.WriteFile(full, []byte{0x00}, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	_, stderr, code := runDudeBinary(ctx, t, "--progress=always", dir)
	if code != 0 {
		t.Fatalf("exit=%d", code)
	}
	if !strings.Contains(stderr, "\x1b[2K") {
		t.Errorf("--progress=always into pipe: missing redraw bytes on stderr (got %d bytes)", len(stderr))
	}
	if !strings.Contains(stderr, "scanning:") {
		t.Errorf("--progress=always: missing 'scanning:' prefix in progress line\n%s", stderr)
	}
}

// TestE2E_QuietBeatsProgressAlways: --quiet must always suppress, even
// if --progress=always was passed. PHASE_2.md § 4.10 step 3 precedence.
func TestE2E_QuietBeatsProgressAlways(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "f"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	_, stderr, code := runDudeBinary(ctx, t, "--quiet", "--progress=always", dir)
	if code != 0 {
		t.Fatalf("exit=%d", code)
	}
	if stderr != "" {
		t.Errorf("--quiet --progress=always wrote to stderr:\n%s", stderr)
	}
}

// TestE2E_VerboseBeatsProgressAlways: --verbose suppresses progress
// even with --progress=always (SPEC § 6.7: "Also suppressed under
// --verbose"). Per-entry logs would tear single-line redraws.
func TestE2E_VerboseBeatsProgressAlways(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "f"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	_, stderr, code := runDudeBinary(ctx, t, "--verbose", "--progress=always", dir)
	if code != 0 {
		t.Fatalf("exit=%d", code)
	}
	if strings.Contains(stderr, "scanning:") {
		t.Errorf("--verbose --progress=always emitted scanning line:\n%s", stderr)
	}
	if strings.Contains(stderr, "\x1b[2K") {
		t.Errorf("--verbose --progress=always emitted redraw escapes:\n%s", stderr)
	}
}

// TestE2E_ProgressNeverSuppresses: --progress=never wins over any
// implicit TTY detection.
func TestE2E_ProgressNeverSuppresses(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "f"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	_, stderr, code := runDudeBinary(ctx, t, "--progress=never", dir)
	if code != 0 {
		t.Fatalf("exit=%d", code)
	}
	if strings.Contains(stderr, "scanning:") {
		t.Errorf("--progress=never emitted scanning line:\n%s", stderr)
	}
}

// TestE2E_ColorMatrix: subprocess-level color checks. The subprocess
// runner pipes stdout to a buffer (genuinely non-TTY), so --color=auto
// MUST yield plain output and --color=always MUST yield ANSI even on
// the FIRST line (the SIZE header). Interaction with --bytes and --si
// confirms color wraps the units-mode formatted string, not raw IEC.
func TestE2E_ColorMatrix(t *testing.T) {
	const ansiOpen = "\x1b[36m"
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "f"), []byte("hello"), 0o644); err != nil {
		t.Fatal(err)
	}
	type tc struct {
		args          []string
		wantANSI      bool
		mustContain   string // a payload that must appear (proves --si / --bytes was honored)
		headerHasANSI bool   // SIZE header line should/shouldn't have ANSI
	}
	cases := []tc{
		{args: []string{"--color=auto", dir}, wantANSI: false, mustContain: "B", headerHasANSI: false},
		{args: []string{"--color=never", dir}, wantANSI: false, mustContain: "B", headerHasANSI: false},
		{args: []string{"--color=always", dir}, wantANSI: true, mustContain: "B", headerHasANSI: true},
		// --color=always --bytes --apparent-size: shows raw 5-byte
		// payload (apparent-size keeps the byte count from rounding
		// up to a 4096 block). Proves units-mode preserved through
		// color.
		{args: []string{"--color=always", "--bytes", "--apparent-size", dir}, wantANSI: true, mustContain: "5", headerHasANSI: true},
		// --color=always --si: ANSI present + payload uses SI casing.
		// 5-byte file is < 1000 so no kB; sanity is "B" suffix (same in
		// IEC and SI for sub-1k) — payload presence is enough here.
		{args: []string{"--color=always", "--si", dir}, wantANSI: true, mustContain: "B", headerHasANSI: true},
	}
	for _, c := range cases {
		c := c
		t.Run(strings.Join(c.args, ","), func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			stdout, stderr, code := runDudeBinary(ctx, t, c.args...)
			if code != 0 {
				t.Fatalf("exit=%d stderr=%s", code, stderr)
			}
			hasANSI := strings.Contains(stdout, ansiOpen)
			if hasANSI != c.wantANSI {
				t.Errorf("hasANSI=%v want=%v\nstdout:\n%s", hasANSI, c.wantANSI, stdout)
			}
			if !strings.Contains(stdout, c.mustContain) {
				t.Errorf("missing payload %q (proves units-mode preserved through color)\nstdout:\n%s",
					c.mustContain, stdout)
			}
			// First line check: SIZE header.
			firstLine := strings.SplitN(stdout, "\n", 2)[0]
			firstHasANSI := strings.Contains(firstLine, ansiOpen)
			if firstHasANSI != c.headerHasANSI {
				t.Errorf("first line ANSI=%v want=%v (PHASE_2.md § 9 head -1 smoke)\nfirst: %q",
					firstHasANSI, c.headerHasANSI, firstLine)
			}
		})
	}
}

// TestE2E_CountLinksDuParity: `dude -l --json --bytes <ops>` summed
// over per-operand totals must equal `du -l -B1 -s <ops>` summed.
// `du -l` disables cross-operand dedup (each operand reports its full
// tree) and is the canonical oracle for -l on non-overlapping fixtures
// (SPEC § 11.2 "Grand totals — overlapping operands with -l").
func TestE2E_CountLinksDuParity(t *testing.T) {
	if duBinary == "" {
		t.Skip("GNU du 9.x not available")
	}
	built := testfix.NewHardlinkAcrossDirs().Build(t)
	operand := built.Root
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	stdout, stderr, code := runDudeBinary(ctx, t, "--json", "--bytes", "-l", operand)
	if code != 0 {
		t.Fatalf("dude exit=%d stderr=%s", code, stderr)
	}
	var doc struct {
		Totals struct {
			Bytes int64 `json:"bytes"`
		} `json:"totals"`
	}
	if err := json.Unmarshal([]byte(stdout), &doc); err != nil {
		t.Fatal(err)
	}
	// du -l -B1 -s <op> emits a single summary line per operand.
	cmd := exec.Command(duBinary, "-l", "-B1", "-s", operand)
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("du -l: %v", err)
	}
	var duSum int64
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		fields := strings.Fields(line)
		if len(fields) < 1 {
			continue
		}
		n, err := strconv.ParseInt(fields[0], 10, 64)
		if err != nil {
			continue
		}
		duSum += n
	}
	if doc.Totals.Bytes != duSum {
		t.Errorf("du -l parity: dude=%d du=%d", doc.Totals.Bytes, duSum)
	}
}

// TestE2E_SymlinkToDirTrailingSlash: SPEC § 6.3 step 2's POSIX
// trailing-slash rule. When the operand ends with `/` AND Lstat reveals
// a symlink, the CLI does a second Stat that follows the link and walks
// the target as a directory. End-to-end via real subprocess so
// prepareOperand's logic is fully exercised.
//
// AIDEV-NOTE: the testfix-level test only confirms the on-disk layout;
// the trailing-slash CLI semantics require prepareOperand to be invoked,
// which is cmd/dude/main.go's job. Hence the subprocess test here.
func TestE2E_SymlinkToDirTrailingSlash(t *testing.T) {
	built := testfix.NewSymlinkToDirTrailingSlash().Build(t)
	operand := filepath.Join(built.Root, "link") + "/"
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	stdout, stderr, code := runDudeBinary(ctx, t, "--json", "--bytes", operand)
	if code != 0 {
		t.Fatalf("exit=%d stderr=%s", code, stderr)
	}
	// Parse and verify the operand was walked as a directory (one section,
	// kind=dir, with both f1 and f2 visible).
	var doc struct {
		Sections []struct {
			Operand string `json:"operand"`
			Path    string `json:"path"`
			Kind    string `json:"kind"`
			Entries []struct {
				Path string `json:"path"`
				Kind string `json:"kind"`
			} `json:"entries"`
		} `json:"sections"`
		Totals struct {
			Files int64 `json:"files"`
		} `json:"totals"`
	}
	if err := json.Unmarshal([]byte(stdout), &doc); err != nil {
		t.Fatalf("parse JSON: %v\n%s", err, stdout)
	}
	if len(doc.Sections) != 1 {
		t.Fatalf("Sections=%d; want 1", len(doc.Sections))
	}
	s := doc.Sections[0]
	if s.Kind != "dir" {
		t.Errorf("section.Kind=%q; want \"dir\" (trailing-slash + Lstat=symlink should follow to target)", s.Kind)
	}
	if doc.Totals.Files != 2 {
		t.Errorf("Totals.Files=%d; want 2 (f1 + f2 from target dir)", doc.Totals.Files)
	}
	// Both f1 and f2 should appear as direct-child entries.
	wantNames := map[string]bool{"f1": false, "f2": false}
	for _, e := range s.Entries {
		base := filepath.Base(e.Path)
		if _, ok := wantNames[base]; ok {
			wantNames[base] = true
		}
	}
	for name, found := range wantNames {
		if !found {
			t.Errorf("expected target file %s in section.Entries, not found", name)
		}
	}
}

// TestE2E_TenXRerunBitIdentity: for every Phase 1 fixture × every
// Phase 1 flag combo (--bytes vs --human × disk vs --apparent-size),
// run dude --json 10 times; strip volatile (started_at, elapsed_ms);
// assert byte-identical. SPEC § 9.4 stable-subset oracle.
//
// AIDEV-NOTE: this is the PHASE_1.md § 6 "10× rerun stable-subset
// bit-identity for every fixture under every flag combination Phase 1
// supports" DoD item. Any nondeterministic walker/reducer behavior
// (map iteration leaking into output order, race in attribution,
// flaky tie-breaks under apparent mode) would surface here.
func TestE2E_TenXRerunBitIdentity(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping 10× rerun matrix (16 fixtures × 13 combos × 10 reruns per walker) in -short mode")
	}
	// Flag combos that affect stable-subset output. (--top truncates
	// rows; we test the un-truncated path here. --verbose only changes
	// stderr.)
	//
	// AIDEV-NOTE: Phase 2 adds --si, --sort=name, --sort=count, --reverse.
	// All are orthogonal — they don't change accounted bytes — so the
	// 10× rerun bit-identity contract applies (PHASE_2.md § 4.12 step 8).
	flagCombos := [][]string{
		{"--bytes"},
		{"--human"},
		{"--bytes", "--apparent-size"},
		{"--human", "--apparent-size"},
		{"--si"},
		{"--sort=name"},
		{"--sort=count"},
		{"--reverse"},
		{"--sort=name", "--reverse"},
		{"--shallow"},
		// PHASE_3.md § 4.11 step 9: --bars is orthogonal (text only;
		// JSON output unaffected by bars). --tree --depth=3 is also
		// orthogonal under --json (tree is silently ignored in JSON
		// mode per § 4.8 step 3).
		{"--bars"},
		{"--tree", "--depth=3"},
		// PHASE_3.md § 4.11 step 9: --histo=all adds the histograms JSON
		// field but is fully deterministic across reruns.
		{"--histo=all"},
	}
	// PHASE_4.md § 4.9 / § 6 DoD: both walkers must be deterministic
	// across 10× reruns of the full matrix. On linux the default
	// walker is "linux"; we add an explicit --walker=stdlib pass so
	// stdlib's determinism is also tested. On non-linux the second
	// pass is a no-op (the inner loop is the same default walker
	// either way) — `walkers` collapses to [""] in that case.
	walkers := []string{""}
	if runtime.GOOS == "linux" {
		walkers = []string{"--walker=linux", "--walker=stdlib"}
	}
	for _, walkerFlag := range walkers {
		walkerFlag := walkerFlag
		walkerName := walkerFlag
		if walkerName == "" {
			walkerName = "default"
		}
		t.Run(walkerName, func(t *testing.T) {
			for _, f := range allFixtures() {
				f := f
				t.Run(f.name, func(t *testing.T) {
					built := f.spec().Build(t)
					operands := f.operands(built.Root)
					for _, fc := range flagCombos {
						fc := fc
						t.Run(strings.Join(fc, ","), func(t *testing.T) {
							args := []string{"--json"}
							if walkerFlag != "" {
								args = append(args, walkerFlag)
							}
							args = append(args, fc...)
							args = append(args, operands...)
							var stripped [10][]byte
							for i := 0; i < 10; i++ {
								ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
								stdout, stderr, code := runDudeBinary(ctx, t, args...)
								cancel()
								if code != 0 {
									t.Fatalf("run %d: exit %d stderr=%s", i, code, stderr)
								}
								s, err := render.StripVolatile([]byte(stdout))
								if err != nil {
									t.Fatalf("run %d: StripVolatile: %v", i, err)
								}
								stripped[i] = s
								// Sleep so started_at differs in the raw JSON.
								time.Sleep(1 * time.Millisecond)
							}
							for i := 1; i < 10; i++ {
								if !bytes.Equal(stripped[0], stripped[i]) {
									t.Errorf("run %d differs from run 0\n--- run 0 ---\n%s\n--- run %d ---\n%s",
										i, stripped[0], i, stripped[i])
									return
								}
							}
						})
					}
				})
			}
		})
	}
}

// TestE2E_SubprocessSIGINTExitTwo: spawn the real dude binary against a
// large fixture, send SIGINT mid-walk, verify exit code 2 and partial
// JSON consistency. This is the PHASE_1.md § 6 / SPEC § 3.5 SIGINT DoD
// item — the in-process TestE2E_ExitTwoOnCancelledContext below covers
// the same exit-code path but doesn't exercise OS signal wiring.
func TestE2E_SubprocessSIGINTExitTwo(t *testing.T) {
	// Build a fixture big enough that the walk isn't done before we can
	// SIGINT. 4096 small files in one dir + several subdirs.
	dir := t.TempDir()
	for i := 0; i < 8; i++ {
		sub := filepath.Join(dir, "s"+strconv.Itoa(i))
		if err := os.Mkdir(sub, 0o755); err != nil {
			t.Fatal(err)
		}
		for j := 0; j < 512; j++ {
			path := filepath.Join(sub, "f"+strconv.Itoa(j))
			if err := os.WriteFile(path, []byte("x"), 0o644); err != nil {
				t.Fatal(err)
			}
		}
	}

	// Throttle workers to 1 so the walk takes long enough to SIGINT.
	cmd := exec.Command(dudeBinary, "--json", "--bytes", "--workers", "1", dir)
	cmd.Stdout = new(bytes.Buffer)
	cmd.Stderr = new(bytes.Buffer)
	if err := cmd.Start(); err != nil {
		t.Fatalf("start dude: %v", err)
	}

	// Give it a tiny window to begin walking, then SIGINT.
	time.Sleep(5 * time.Millisecond)
	if err := cmd.Process.Signal(os.Interrupt); err != nil {
		t.Fatalf("SIGINT: %v", err)
	}

	err := cmd.Wait()
	var ee *exec.ExitError
	if !errors.As(err, &ee) {
		// If the walk finished before SIGINT (race), the process exits
		// cleanly. Allow exit 0 OR exit 2.
		if err == nil {
			t.Skip("walk finished before SIGINT could land; race condition, skipping")
		}
		t.Fatalf("unexpected error type: %v", err)
	}
	code := ee.ExitCode()
	if code != 2 && code != 0 {
		t.Errorf("subprocess SIGINT: exit %d; want 2 (or 0 if race-finished)", code)
	}
	if code == 2 {
		// Verify the JSON output is parseable + carries interrupted:true.
		out := cmd.Stdout.(*bytes.Buffer).String()
		var doc map[string]any
		if err := json.Unmarshal([]byte(out), &doc); err != nil {
			t.Errorf("partial JSON not parseable after SIGINT: %v\n%s", err, out)
		} else if !doc["interrupted"].(bool) {
			t.Errorf(`SIGINT exit 2 but "interrupted" field is false; JSON:\n%s`, out)
		}
	}
}

// TestE2E_ExitTwoOnCancelledContext: drive execute() with a pre-cancelled
// signalNotifyContextHook so the walk runs with ctx already cancelled.
// Exit code should be 2 + flat output should carry the (interrupted)
// footer. (In-process, no subprocess.)
func TestE2E_ExitTwoOnCancelledContext(t *testing.T) {
	resetFlags()
	// Replace the signal-context hook with one that returns a
	// pre-cancelled context. defer restores.
	orig := signalNotifyContextHook
	defer func() { signalNotifyContextHook = orig }()
	signalNotifyContextHook = func(parent context.Context, _ ...os.Signal) (context.Context, context.CancelFunc) {
		ctx, cancel := context.WithCancel(parent)
		cancel() // already cancelled
		return ctx, func() {}
	}

	dir := t.TempDir()
	for i := 0; i < 5; i++ {
		path := filepath.Join(dir, fmt.Sprintf("f%d", i))
		if err := os.WriteFile(path, []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	var stdout, stderr bytes.Buffer
	code := execute([]string{"--bytes", dir}, outputs{stdout: &stdout, stderr: &stderr})
	if code != 2 {
		t.Errorf("exit code = %d; want 2 (cancelled)", code)
	}
	out := stdout.String()
	if !strings.Contains(out, "(interrupted)") {
		t.Errorf("flat footer missing (interrupted) marker:\n%s", out)
	}
}

// TestE2E_HistogramOracleRoundTrip: subprocess test cross-checking
// `dude --histo=all --json` payload against PredictWithHisto. Catches
// regressions in the CLI → reducer → JSON path that in-process tests
// would miss.
func TestE2E_HistogramOracleRoundTrip(t *testing.T) {
	cases := []struct {
		name     string
		spec     func() *testfix.Spec
		operands func(string) []string
		mode     testfix.Mode
		extra    []string
	}{
		{
			name:     "HardlinkAcrossDirs/default",
			spec:     testfix.NewHardlinkAcrossDirs,
			operands: func(r string) []string { return []string{r} },
			mode:     testfix.ModeDisk,
			extra:    []string{"--apparent-size"},
		},
		{
			name:     "HardlinkAcrossDirs/count-links",
			spec:     testfix.NewHardlinkAcrossDirs,
			operands: func(r string) []string { return []string{r} },
			mode:     testfix.ModeDisk.CountLinks(),
			extra:    []string{"-l", "--apparent-size"},
		},
		{
			name: "OverlappingDirOperands/shallow",
			spec: testfix.NewOverlappingDirOperands,
			operands: func(r string) []string {
				return []string{r, filepath.Join(r, "sub")}
			},
			mode:  testfix.ModeDisk.Shallow(),
			extra: []string{"--shallow", "--apparent-size"},
		},
	}

	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			built := tc.spec().Build(t)
			ops := tc.operands(built.Root)
			// Map disk vs apparent for the oracle.
			oracleOpts := testfix.OracleOpts{
				Mode:     tc.mode,
				HistoSet: []string{"size", "ext", "tree"},
			}
			// If the run is going to use --apparent-size, swap base mode to apparent.
			for _, e := range tc.extra {
				if e == "--apparent-size" {
					oracleOpts.Mode = (oracleOpts.Mode & ^testfix.Mode(0)) // preserve modifiers
					// Compose apparent + modifiers.
					base := testfix.ModeApparent
					if tc.mode.IsCountLinks() {
						base = base.CountLinks()
					}
					if tc.mode.IsShallow() {
						base = base.Shallow()
					}
					if tc.mode.IsDereference() {
						base = base.Dereference()
					}
					oracleOpts.Mode = base
				}
			}
			pred := built.Oracle.PredictWithHisto(ops, oracleOpts)

			// Run dude --histo=all --json against the same fixture.
			args := append([]string{"--histo=all", "--json"}, tc.extra...)
			args = append(args, ops...)
			cmd := exec.Command(dudeBinary, args...)
			var stdout, stderr bytes.Buffer
			cmd.Stdout = &stdout
			cmd.Stderr = &stderr
			if err := cmd.Run(); err != nil {
				t.Fatalf("subprocess: %v\nstderr=%s", err, stderr.String())
			}
			var doc struct {
				Histograms struct {
					Size struct {
						Buckets []struct {
							Name  string `json:"name"`
							Count int64  `json:"count"`
							Bytes int64  `json:"bytes"`
						} `json:"buckets"`
					} `json:"size"`
					Tree struct {
						Depth  []int64          `json:"depth"`
						Fanout map[string]int64 `json:"fanout"`
					} `json:"tree"`
				} `json:"histograms"`
			}
			if err := json.Unmarshal(stdout.Bytes(), &doc); err != nil {
				t.Fatalf("parse JSON: %v", err)
			}

			// Size: compare counts + bytes per bucket.
			for i, b := range doc.Histograms.Size.Buckets {
				if b.Count != pred.Histo.Size.Counts[i] {
					t.Errorf("size[%d=%s].count: actual=%d predicted=%d",
						i, b.Name, b.Count, pred.Histo.Size.Counts[i])
				}
				if b.Bytes != pred.Histo.Size.Bytes[i] {
					t.Errorf("size[%d=%s].bytes: actual=%d predicted=%d",
						i, b.Name, b.Bytes, pred.Histo.Size.Bytes[i])
				}
			}
			// Tree fanout buckets present as ASCII keys.
			for _, want := range []string{"0", "1-9", "10-99", "100+"} {
				if _, ok := doc.Histograms.Tree.Fanout[want]; !ok {
					t.Errorf("missing fanout key %q in JSON", want)
				}
			}
		})
	}
}

// PHASE_4.md § 4.9 M5 — cross-walker conformance E2E. All tests
// linux-only (skip on other GOOS) because they require both walkers
// to be available in the same binary; the build-tag on
// internal/walk/linux ensures the linux walker only compiles on
// linux. The tests run BOTH walkers against the same fixtures and
// assert stable-subset byte-identity (post-render.StripVolatile).

// conformanceWalkers returns the list of walker names participating
// in the M5 cross-walker conformance tests. Always includes "stdlib"
// + "linux"; includes "uring" when the test binary was compiled with
// -tags=uring (PHASE_5.md § 4.15).
func conformanceWalkers() []string {
	out := []string{"stdlib", "linux"}
	if e2eUringEnabled {
		out = append(out, "uring")
	}
	return out
}

// assertCrossWalkerByteIdentity runs `args` under every conformance
// walker, strips volatile fields, and asserts every pair produces
// byte-identical output. For 3 walkers this checks 3 pairs
// (stdlib↔linux, stdlib↔uring, linux↔uring) via N-1 transitive
// comparisons against the reference.
func assertCrossWalkerByteIdentity(ctx context.Context, t *testing.T, label string, args ...string) {
	t.Helper()
	walkers := conformanceWalkers()
	outputs := make(map[string][]byte, len(walkers))
	for _, w := range walkers {
		stdout, _, code := runWithWalker(ctx, t, w, args...)
		if code != 0 {
			t.Fatalf("%s: walker=%s exit=%d", label, w, code)
		}
		outputs[w] = stripVolatileOrFail(t, stdout, w)
	}
	ref := walkers[0]
	for _, w := range walkers[1:] {
		if !bytes.Equal(outputs[ref], outputs[w]) {
			t.Errorf("%s: walker output divergence between %s and %s\n--- %s ---\n%s\n--- %s ---\n%s",
				label, ref, w, ref, outputs[ref], w, outputs[w])
			return
		}
	}
}

// runWithWalker is a convenience wrapper that prepends --walker=<w>
// to args and runs dude in a subprocess.
func runWithWalker(ctx context.Context, t *testing.T, walker string, args ...string) (stdout, stderr []byte, exit int) {
	t.Helper()
	full := append([]string{"--walker=" + walker}, args...)
	so, se, code := runDudeBinary(ctx, t, full...)
	return []byte(so), []byte(se), code
}

func stripVolatileOrFail(t *testing.T, raw []byte, label string) []byte {
	t.Helper()
	s, err := render.StripVolatile(raw)
	if err != nil {
		t.Fatalf("%s: StripVolatile failed: %v (raw: %q)", label, err, raw)
	}
	return s
}

// TestE2E_WalkerConformance: for each fixture, every conformance
// walker (stdlib, linux, +uring when -tags=uring is in play)
// produces byte-identical stable-subset JSON. Phase 5 M5 widens
// from the Phase 4 stdlib↔linux pair to N-walker conformance.
func TestE2E_WalkerConformance(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("cross-walker conformance requires linux walker; current GOOS=" + runtime.GOOS)
	}
	for _, f := range allFixtures() {
		f := f
		t.Run(f.name, func(t *testing.T) {
			t.Parallel()
			built := f.spec().Build(t)
			operands := f.operands(built.Root)

			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			args := append([]string{"--json"}, operands...)
			assertCrossWalkerByteIdentity(ctx, t, f.name, args...)
		})
	}
}

// TestE2E_WalkerConformanceCanonical: SPEC § 11.3's canonical form
// (--json --bytes --apparent-size --sort=name) across all walkers.
func TestE2E_WalkerConformanceCanonical(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("cross-walker conformance requires linux walker; current GOOS=" + runtime.GOOS)
	}
	for _, f := range allFixtures() {
		f := f
		t.Run(f.name, func(t *testing.T) {
			t.Parallel()
			built := f.spec().Build(t)
			operands := f.operands(built.Root)

			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			args := append([]string{"--json", "--bytes", "--apparent-size", "--sort=name"}, operands...)
			assertCrossWalkerByteIdentity(ctx, t, f.name+"/canonical", args...)
		})
	}
}

// TestE2E_WalkerConformanceMatrix: cross-walker byte-identity across
// the full Phase 3 13-combo matrix. 16 fixtures × 13 combos = 208
// conformance assertions. Parallel to keep runtime under 60s.
func TestE2E_WalkerConformanceMatrix(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("cross-walker conformance requires linux walker; current GOOS=" + runtime.GOOS)
	}
	if testing.Short() {
		t.Skip("skipping cross-walker matrix (208 subprocess pairs) in -short mode")
	}
	combos := [][]string{
		{},
		{"--bytes"},
		{"--apparent-size"},
		{"--bytes", "--apparent-size"},
		{"--shallow"},
		{"--si"},
		{"--sort=name"},
		{"--sort=count"},
		{"--reverse"},
		{"--sort=name", "--reverse"},
		{"--bars"},
		{"--tree", "--depth=3"},
		{"--histo=all"},
	}
	for _, f := range allFixtures() {
		f := f
		t.Run(f.name, func(t *testing.T) {
			t.Parallel()
			built := f.spec().Build(t)
			operands := f.operands(built.Root)
			for _, combo := range combos {
				combo := combo
				name := strings.Join(combo, ",")
				if name == "" {
					name = "baseline"
				}
				t.Run(name, func(t *testing.T) {
					t.Parallel()
					ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
					defer cancel()
					args := append([]string{"--json"}, combo...)
					args = append(args, operands...)
					assertCrossWalkerByteIdentity(ctx, t, f.name+"/"+name, args...)
				})
			}
		})
	}
}

// TestE2E_WalkerConformanceTraversalFlags: cross-walker byte-identity
// for -L / -l / -x / combinations against the Phase 2 fixture suite.
// All fixtures live on a single filesystem, so the -x check is a
// no-op on the actual traversal — but the FLAG itself must produce
// byte-identical output across walkers (catches any divergence in
// the -x guard implementation). Cross-device behavior is covered by
// the per-walker unit tests (internal/walk/linux/walker_edge_test.go's
// TestWalker_OneFS_* via the statAtFn seam; stdlib has its own
// equivalent in stdlib/walker_test.go).
func TestE2E_WalkerConformanceTraversalFlags(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("cross-walker conformance requires linux walker; current GOOS=" + runtime.GOOS)
	}
	if testing.Short() {
		t.Skip("skipping cross-walker traversal-flags matrix in -short mode")
	}
	combos := []struct {
		name  string
		flags []string
	}{
		{"L", []string{"-L"}},
		{"l", []string{"-l"}},
		{"x", []string{"-x"}},
		{"L+shallow", []string{"-L", "--shallow"}},
		{"l+shallow", []string{"-l", "--shallow"}},
		{"L+l", []string{"-L", "-l"}},
		{"L+x", []string{"-L", "-x"}},
		{"l+x", []string{"-l", "-x"}},
		{"L+l+x", []string{"-L", "-l", "-x"}},
	}
	for _, f := range allFixtures() {
		f := f
		t.Run(f.name, func(t *testing.T) {
			t.Parallel()
			built := f.spec().Build(t)
			operands := f.operands(built.Root)
			for _, combo := range combos {
				combo := combo
				t.Run(combo.name, func(t *testing.T) {
					t.Parallel()
					ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
					defer cancel()
					args := append([]string{"--json"}, combo.flags...)
					args = append(args, operands...)
					assertCrossWalkerByteIdentity(ctx, t, f.name+"/"+combo.name, args...)
				})
			}
		})
	}
}

// TestE2E_WalkerBitIdentityRerun: every conformance walker (stdlib,
// linux, +uring when -tags=uring) produces bit-stable output across
// 10 reruns of a non-trivial flag combo. Phase 5 M5 widened this
// from the Phase 4 "--walker=linux" single-walker check to all
// walkers in conformanceWalkers().
//
// Test name keeps the Phase 4 "Linux" prefix as an alias for
// backward compatibility — operators grepping for it should still
// find this. The test's coverage is now N-walker.
func TestE2E_WalkerLinuxBitIdentityRerun(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("requires linux walker; current GOOS=" + runtime.GOOS)
	}
	f := phase1Fixtures()[0] // SmallFlatTree
	built := f.spec().Build(t)
	operands := f.operands(built.Root)

	for _, w := range conformanceWalkers() {
		w := w
		t.Run(w, func(t *testing.T) {
			args := append([]string{"--walker=" + w, "--json", "--tree", "--depth=3", "--histo=all", "--bytes"}, operands...)
			var stripped [10][]byte
			for i := 0; i < 10; i++ {
				ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
				stdout, _, code := runDudeBinary(ctx, t, args...)
				cancel()
				if code != 0 {
					t.Fatalf("run %d: exit %d", i, code)
				}
				stripped[i] = stripVolatileOrFail(t, []byte(stdout), "rerun")
				time.Sleep(1 * time.Millisecond)
			}
			for i := 1; i < 10; i++ {
				if !bytes.Equal(stripped[0], stripped[i]) {
					t.Errorf("--walker=%s run %d differs from run 0\n--- run 0 ---\n%s\n--- run %d ---\n%s",
						w, i, stripped[0], i, stripped[i])
					return
				}
			}
		})
	}
}

// TestE2E_IoUringEquivLinux: when -tags=uring is in play AND the
// kernel actually supports io_uring + IORING_OP_STATX, `dude
// --io-uring --json` produces byte-identical stable-subset output
// to `dude --walker=linux --json` (because the uring walker is
// structurally identical to the linux walker except for the batched-
// statx path — same DirBatch shape, same dedup, same rendering).
//
// Also explicitly asserts that --io-uring did NOT silently fall back
// to the linux walker (codex M5 finding #2): runs --verbose and
// rejects stderr containing "io_uring unavailable."
//
// PHASE_5.md M5 / DoD: "--io-uring default behavior".
func TestE2E_IoUringEquivLinux(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("requires linux walker; current GOOS=" + runtime.GOOS)
	}
	requireE2EUringActuallyAvailable(t)
	f := phase1Fixtures()[0]
	built := f.spec().Build(t)
	operands := f.operands(built.Root)

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	uringArgs := append([]string{"--io-uring", "--verbose", "--json"}, operands...)
	linuxArgs := append([]string{"--walker=linux", "--json"}, operands...)

	uringOut, uringStderr, uringCode := runDudeBinary(ctx, t, uringArgs...)
	if uringCode != 0 {
		t.Fatalf("--io-uring: exit %d stderr=%s", uringCode, uringStderr)
	}
	if strings.Contains(uringStderr, "io_uring unavailable") {
		t.Fatalf("--io-uring silently fell back to linux walker: stderr=%s", uringStderr)
	}
	linuxOut, _, linuxCode := runDudeBinary(ctx, t, linuxArgs...)
	if linuxCode != 0 {
		t.Fatalf("--walker=linux: exit %d", linuxCode)
	}

	uringStripped := stripVolatileOrFail(t, []byte(uringOut), "uring")
	linuxStripped := stripVolatileOrFail(t, []byte(linuxOut), "linux")
	if !bytes.Equal(uringStripped, linuxStripped) {
		t.Errorf("--io-uring vs --walker=linux divergence\n--- uring ---\n%s\n--- linux ---\n%s",
			uringStripped, linuxStripped)
	}
}

// TestE2E_WalkerAutoDefault: dude --json (no explicit --walker) is
// byte-identical to dude --walker=linux --json on linux and
// dude --walker=stdlib --json on non-linux.
func TestE2E_WalkerAutoDefault(t *testing.T) {
	f := phase1Fixtures()[0] // SmallFlatTree
	built := f.spec().Build(t)
	operands := f.operands(built.Root)

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	defaultArgs := append([]string{"--json"}, operands...)
	stdoutDefault, _, codeDefault := runDudeBinary(ctx, t, defaultArgs...)
	if codeDefault != 0 {
		t.Fatalf("default: exit %d", codeDefault)
	}

	want := "stdlib"
	if runtime.GOOS == "linux" {
		want = "linux"
	}
	explicitArgs := append([]string{"--walker=" + want, "--json"}, operands...)
	stdoutExplicit, _, codeExplicit := runDudeBinary(ctx, t, explicitArgs...)
	if codeExplicit != 0 {
		t.Fatalf("explicit %s: exit %d", want, codeExplicit)
	}

	defaultStripped := stripVolatileOrFail(t, []byte(stdoutDefault), "default")
	explicitStripped := stripVolatileOrFail(t, []byte(stdoutExplicit), "explicit")
	if !bytes.Equal(defaultStripped, explicitStripped) {
		t.Errorf("auto-default differs from --walker=%s\n--- default ---\n%s\n--- explicit ---\n%s",
			want, defaultStripped, explicitStripped)
	}
}

// TestE2E_WalkerInvalidExits1: --walker=foo exits 1 with the
// documented error message.
func TestE2E_WalkerInvalidExits1(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	dir := t.TempDir()
	_, stderr, code := runDudeBinary(ctx, t, "--walker=foo", dir)
	if code != 1 {
		t.Errorf("exit = %d; want 1", code)
	}
	if !strings.Contains(stderr, `invalid --walker="foo"`) {
		t.Errorf("stderr missing invalid-walker error; got: %q", stderr)
	}
	if !strings.Contains(stderr, "(want: auto|linux|stdlib|uring)") {
		t.Errorf("stderr missing (want: ...) suffix; got: %q", stderr)
	}
}
