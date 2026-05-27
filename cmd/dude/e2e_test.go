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
	cmd := exec.Command("go", "build", "-o", dudeBinary, ".")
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

// TestE2E_FixturesAgainstOracle: for each Phase 1 fixture, run dude
// --json --bytes and assert totals.{bytes, files} match Oracle.Predict.
func TestE2E_FixturesAgainstOracle(t *testing.T) {
	type fix struct {
		name     string
		spec     func() *testfix.Spec
		operands func(root string) []string
		// hasOverlap: oracle prediction is the only valid reference (du
		// dedups differently across overlap). Non-overlap fixtures should
		// also match du -B1 -s.
		hasOverlap bool
	}
	fixes := []fix{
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
	}
	for _, f := range fixes {
		t.Run(f.name, func(t *testing.T) {
			built := f.spec().Build(t)
			operands := f.operands(built.Root)
			pred := built.Oracle.Predict(operands, testfix.ModeDisk)

			args := append([]string{"--json", "--bytes"}, operands...)
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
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

			// du parity (non-overlapping only). du -B1 -s gives per-operand
			// summaries; sum them.
			if !f.hasOverlap && duBinary != "" {
				cmd := exec.Command(duBinary, append([]string{"-B1", "-s"}, operands...)...)
				duOut, err := cmd.Output()
				if err != nil {
					t.Logf("du run failed (may have unreadable bits); skipping parity")
					return
				}
				var duSum int64
				for _, line := range strings.Split(strings.TrimSpace(string(duOut)), "\n") {
					fields := strings.Fields(line)
					if len(fields) >= 1 {
						if n, err := strconv.ParseInt(fields[0], 10, 64); err == nil {
							duSum += n
						}
					}
				}
				dudeBytes := int64(totals["bytes"].(float64))
				if duSum != dudeBytes {
					t.Errorf("du parity: dude=%d du=%d (delta=%d)", dudeBytes, duSum, dudeBytes-duSum)
				}
			}
		})
	}
}

// TestE2E_TenXRerunBitIdentity: run dude --json against the same fixture
// 10 times, strip volatile fields (started_at, elapsed_ms), assert all 10
// outputs are byte-identical.
func TestE2E_TenXRerunBitIdentity(t *testing.T) {
	built := testfix.NewHardlinkAcrossDirs().Build(t)
	var stripped [10][]byte
	for i := 0; i < 10; i++ {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		stdout, stderr, code := runDudeBinary(ctx, t, "--json", "--bytes", built.Root)
		cancel()
		if code != 0 {
			t.Fatalf("run %d: exit %d stderr=%s", i, code, stderr)
		}
		s, err := render.StripVolatile([]byte(stdout))
		if err != nil {
			t.Fatalf("run %d: StripVolatile: %v", i, err)
		}
		stripped[i] = s
		// Sleep briefly so started_at differs.
		time.Sleep(2 * time.Millisecond)
	}
	for i := 1; i < 10; i++ {
		if !bytes.Equal(stripped[0], stripped[i]) {
			t.Errorf("10× rerun: run %d differs from run 0\n=== run 0 ===\n%s\n=== run %d ===\n%s",
				i, stripped[0], i, stripped[i])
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
