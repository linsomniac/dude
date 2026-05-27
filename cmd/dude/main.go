package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"time"

	"github.com/spf13/cobra"

	"github.com/jafo/dude/internal/console"
	"github.com/jafo/dude/internal/histo"
	"github.com/jafo/dude/internal/model"
	"github.com/jafo/dude/internal/progress"
	"github.com/jafo/dude/internal/reduce"
	"github.com/jafo/dude/internal/render"
	"github.com/jafo/dude/internal/units"
	"github.com/jafo/dude/internal/version"
	"github.com/jafo/dude/internal/walk"
	"github.com/jafo/dude/internal/walk/stdlib"
)

// runOpts carries the parsed CLI flags into runDude.
type runOpts struct {
	bytesMode      bool
	human          bool
	si             bool
	topN           int
	apparentSize   bool
	jsonOutput     bool
	workers        int
	verbose        bool
	sortKey        string
	reverse        bool
	shallow        bool
	exclude        []string
	oneFS          bool
	countLinks     bool
	followSymlinks bool
	color          string
	quiet          bool
	progress       string
	bars           bool
	tree           bool
	depth          int
	histo          []string
	walker         string
	ioUring        bool
}

// rootOpts is the program-wide options struct backing the flag set.
var rootOpts runOpts

// outputs allow tests to substitute fakes for stdout / stderr / failure
// behaviors (write-error injection for exit-3 testing).
type outputs struct {
	stdout io.Writer
	stderr io.Writer
}

func newOutputs() outputs { return outputs{stdout: os.Stdout, stderr: os.Stderr} }

func main() {
	exitCode := execute(os.Args[1:], newOutputs())
	os.Exit(exitCode)
}

// execute is the testable entry point — returns the exit code rather than
// calling os.Exit so unit tests can drive the full pipeline.
func execute(args []string, out outputs) int {
	rootCmd := buildRootCmd(out)
	rootCmd.SetArgs(args)
	if err := rootCmd.Execute(); err != nil {
		var ec *exitCodeError
		if errors.As(err, &ec) {
			// runDude already wrote its own message — exit with its code.
			return ec.code
		}
		// cobra-detected error (unknown flag, missing arg etc.) — print
		// it to stderr ourselves since SilenceErrors suppresses cobra's
		// default rendering. Exit 1 per SPEC § 3.5 invalid-args clause.
		_, _ = fmt.Fprintln(out.stderr, "Error:", err.Error())
		return 1
	}
	return 0
}

// exitCodeError lets RunE propagate a specific exit code up to execute().
type exitCodeError struct {
	code int
	err  error
}

func (e *exitCodeError) Error() string {
	if e.err != nil {
		return e.err.Error()
	}
	return fmt.Sprintf("exit %d", e.code)
}

func (e *exitCodeError) Unwrap() error { return e.err }

func buildRootCmd(out outputs) *cobra.Command {
	rootCmd := &cobra.Command{
		Use:   "dude [flags] [path...]",
		Short: "Fast parallel disk usage",
		Long:  "dude is a multithreaded du-like tool. See SPEC.md for the design.",
		RunE: func(cmd *cobra.Command, args []string) error {
			return runDude(cmd, args, out)
		},
		SilenceUsage: true,
		// Silence cobra's default error rendering — runDude prints errors
		// to stderr via fmt.Fprintln already; without this we'd see the
		// message twice ("err\nError: err\n").
		SilenceErrors: true,
	}
	rootCmd.Version = version.Version
	rootCmd.SetVersionTemplate("dude {{.Version}}\n")
	rootCmd.CompletionOptions.DisableDefaultCmd = true

	// Output flags.
	rootCmd.Flags().BoolVar(&rootOpts.human, "human", true, "Human-readable sizes (default; --bytes to disable)")
	rootCmd.Flags().BoolVar(&rootOpts.bytesMode, "bytes", false, "Raw bytes")
	rootCmd.Flags().BoolVar(&rootOpts.si, "si", false, "Use SI (1000) prefixes instead of IEC (1024)")
	rootCmd.Flags().IntVarP(&rootOpts.topN, "top", "n", 0, "Show only the top N entries per section (0 = no limit)")
	rootCmd.Flags().BoolVar(&rootOpts.apparentSize, "apparent-size", false, "Sum st_size instead of st_blocks*512")
	rootCmd.Flags().BoolVar(&rootOpts.jsonOutput, "json", false, "Emit JSON output")
	rootCmd.Flags().IntVar(&rootOpts.workers, "workers", runtime.NumCPU(), "Walker concurrency")
	rootCmd.Flags().BoolVar(&rootOpts.verbose, "verbose", false, "Per-entry error logging")
	rootCmd.Flags().StringVar(&rootOpts.sortKey, "sort", "size", "Sort key: size|name|count")
	rootCmd.Flags().BoolVarP(&rootOpts.reverse, "reverse", "r", false, "Reverse primary sort order")
	rootCmd.Flags().BoolVar(&rootOpts.shallow, "shallow", false, "Don't roll up subdirectories")
	rootCmd.Flags().StringArrayVar(&rootOpts.exclude, "exclude", nil, "Glob pattern; repeatable")
	rootCmd.Flags().BoolVarP(&rootOpts.oneFS, "one-file-system", "x", false, "Skip subdirs on a different filesystem")
	rootCmd.Flags().BoolVarP(&rootOpts.countLinks, "count-links", "l", false, "Count each hardlink (no dedup)")
	rootCmd.Flags().BoolVarP(&rootOpts.followSymlinks, "dereference", "L", false, "Follow symlinks (du -L)")
	rootCmd.Flags().StringVar(&rootOpts.color, "color", "auto", "Color mode: auto|always|never")
	rootCmd.Flags().BoolVarP(&rootOpts.quiet, "quiet", "q", false, "Suppress progress UI")
	rootCmd.Flags().StringVar(&rootOpts.progress, "progress", "auto", "Progress mode: auto|always|never")
	rootCmd.Flags().BoolVar(&rootOpts.bars, "bars", false, "Inline size bars")
	rootCmd.Flags().BoolVar(&rootOpts.tree, "tree", false, "Tree output (indented hierarchy)")
	rootCmd.Flags().IntVar(&rootOpts.depth, "depth", 3, "Max depth for tree output (default 3)")
	rootCmd.Flags().StringSliceVar(&rootOpts.histo, "histo", nil, "Append histogram block: size,ext,tree,all (repeatable)")
	rootCmd.Flags().StringVar(&rootOpts.walker, "walker", "auto", "Walker implementation: auto|linux|stdlib|uring")
	rootCmd.Flags().BoolVar(&rootOpts.ioUring, "io-uring", false, "Use io_uring batched statx backend (Linux only; requires -tags=uring build)")

	rootCmd.SetOut(out.stdout)
	rootCmd.SetErr(out.stderr)
	return rootCmd
}

// runDude is the Phase 1 pipeline implementation.
//
// AIDEV-NOTE: exit-code matrix per SPEC § 3.5:
//   - 0 success (including permission skips)
//   - 1 root failure / invalid args
//   - 2 SIGINT / ctx.Canceled
//   - 3 non-EPIPE write error from the renderer
func runDude(cmd *cobra.Command, args []string, out outputs) error {
	// Step 1: defaults + validation.
	if rootOpts.workers < 1 {
		return &exitCodeError{code: 1, err: fmt.Errorf("--workers must be >= 1; got %d", rootOpts.workers)}
	}
	sortOpts, err := render.ParseSortOpts(rootOpts.sortKey, rootOpts.reverse)
	if err != nil {
		_, _ = fmt.Fprintln(out.stderr, err.Error())
		return &exitCodeError{code: 1, err: err}
	}
	// PHASE_3.md § 4.8 step 1: --depth validation.
	if rootOpts.depth < 0 {
		err := fmt.Errorf("--depth must be >= 0; got %d", rootOpts.depth)
		_, _ = fmt.Fprintln(out.stderr, err.Error())
		return &exitCodeError{code: 1, err: err}
	}
	if cmd.Flags().Changed("depth") && !rootOpts.tree {
		err := fmt.Errorf("--depth is only meaningful with --tree")
		_, _ = fmt.Fprintln(out.stderr, err.Error())
		return &exitCodeError{code: 1, err: err}
	}
	// PHASE_3.md § 4.8 step 1: --histo validation.
	histoSet, err := parseHistoSet(rootOpts.histo)
	if err != nil {
		_, _ = fmt.Fprintln(out.stderr, err.Error())
		return &exitCodeError{code: 1, err: err}
	}
	// PHASE_4.md § 4.8 / PHASE_5.md § 4.14: --walker + --io-uring
	// validation + resolution. resolveWalker returns the concrete
	// walker name ("linux", "stdlib", or "uring").
	resolvedWalker, err := resolveWalker(rootOpts.walker, rootOpts.ioUring)
	if err != nil {
		_, _ = fmt.Fprintln(out.stderr, err.Error())
		return &exitCodeError{code: 1, err: err}
	}
	excludes, err := stdlib.CompileExclude(rootOpts.exclude)
	if err != nil {
		_, _ = fmt.Fprintln(out.stderr, err.Error())
		return &exitCodeError{code: 1, err: err}
	}
	colorMode, err := render.ParseColorMode(rootOpts.color)
	if err != nil {
		_, _ = fmt.Fprintln(out.stderr, err.Error())
		return &exitCodeError{code: 1, err: err}
	}
	progressMode, err := parseProgressMode(rootOpts.progress)
	if err != nil {
		_, _ = fmt.Fprintln(out.stderr, err.Error())
		return &exitCodeError{code: 1, err: err}
	}
	if len(args) == 0 {
		args = []string{"."}
	}

	// Step 2: signal-aware context. SIGINT / SIGTERM → ctx.Cancel.
	ctx, stop := contextWithCancelSignals()
	defer stop()

	// Step 3 + 4: normalize and pre-stat each operand.
	roots := make([]reduce.RootDescriptor, 0, len(args))
	for i, op := range args {
		rd, err := prepareOperand(op, i, rootOpts.apparentSize, rootOpts.followSymlinks)
		if err != nil {
			_, _ = fmt.Fprintln(out.stderr, err.Error())
			return &exitCodeError{code: 1, err: err}
		}
		roots = append(roots, rd)
	}

	// Step 5: console writer, walker options.
	stderrIsTTY := render.StderrIsTerminal()
	cw := console.New(out.stdout, out.stderr, stderrIsTTY, rootOpts.verbose)
	// Progress instantiation precedence (PHASE_2.md § 4.10 step 3 / § 6.7):
	//   --quiet || --verbose       → progress nil (always suppressed)
	//   --progress=never           → nil
	//   --progress=always          → New + force
	//   --progress=auto (default)  → New iff stderrIsTTY else nil
	var prog *progress.Progress
	switch {
	case rootOpts.quiet || rootOpts.verbose:
		prog = nil
	case progressMode == progressNever:
		prog = nil
	case progressMode == progressAlways:
		prog = progress.New(cw)
		cw.SetForceProgress(true)
	default: // progressAuto
		if stderrIsTTY {
			prog = progress.New(cw)
		}
	}
	if prog != nil {
		prog.Start()
		defer prog.Stop() // belt-and-suspenders for panic / early-exit
	}
	walkOpts := model.WalkOptions{
		Workers:        rootOpts.workers,
		ApparentSize:   rootOpts.apparentSize,
		OneFS:          rootOpts.oneFS,
		FollowSymlinks: rootOpts.followSymlinks,
	}
	// CompileExclude returns a typed nil *CompiledExclude when the
	// pattern list is empty; assigning it to an ExcludeMatcher
	// interface would produce a non-nil interface that the walker
	// would still dispatch to (Match's nil receiver guard handles it).
	// Be explicit: leave Excludes as a nil interface when there's no
	// matcher, so `opts.Excludes != nil` short-circuits cleanly.
	if excludes != nil {
		walkOpts.Excludes = excludes
	}
	startedAt := time.Now()

	// Step 6: sink channel — owned by the CLI, closed after the last
	// operand has been dispatched.
	sink := make(chan model.ReducerInput, 1024)

	// Step 7: start reducer goroutine.
	reducerDone := make(chan struct{})
	var (
		result    *reduce.Result
		reduceErr error
	)
	// Note: ReducerOptions.Progress is the interface ProgressHook; a
	// typed nil *progress.Progress wrapped in the interface would be
	// non-nil. Guard explicitly.
	var progHook reduce.ProgressHook
	if prog != nil {
		progHook = prog
	}
	go func() {
		defer close(reducerDone)
		// PHASE_3.md § 4.8 step 4: under --tree, RenderDepth = max(1, opts.depth).
		// pruneLeaves drops Leaves at depth >= RenderDepth; a leaf attached to
		// a dir at depth K renders at depth K+1, so for visible depths up to N
		// we want to keep leaves on dirs at depth ≤ N-1, i.e. RenderDepth = N.
		renderDepth := 1
		if rootOpts.tree {
			renderDepth = rootOpts.depth
			if renderDepth < 1 {
				renderDepth = 1
			}
		}
		r := reduce.New(reduce.ReducerOptions{
			ApparentSize: rootOpts.apparentSize,
			RenderDepth:  renderDepth,
			Shallow:      rootOpts.shallow,
			CountLinks:   rootOpts.countLinks,
			Progress:     progHook,
			Histo:        histoSet,
		})
		result, reduceErr = r.Run(ctx, sink, roots)
	}()

	// Step 8: per-operand dispatch.
	// PHASE_4.md § 4.8 / PHASE_5.md § 4.14: select the walker
	// implementation based on the already-validated resolvedWalker
	// ("linux", "stdlib", or "uring").
	var walker walk.Walker
	switch resolvedWalker {
	case "linux":
		if !linuxWalkerAvailable() {
			// Unreachable on the happy path — resolveWalker rejects
			// --walker=linux on non-linux at flag-validation time.
			// Defensive check in case a future refactor bypasses
			// validation. Close sink + wait for reducer so the
			// reducer goroutine drains before we exit.
			err := fmt.Errorf("--walker=linux is not built into this binary")
			close(sink)
			<-reducerDone
			if prog != nil {
				prog.Stop()
			}
			cw.Errf("%s", err.Error())
			return &exitCodeError{code: 1, err: err}
		}
		walker = newLinuxWalker()
	case "uring":
		if !uringWalkerAvailable() {
			// Unreachable — resolveWalker rejects --walker=uring /
			// --io-uring on non-uring builds at flag-validation
			// time. Same defensive sink-close + reducer-drain
			// ritual as the linux branch.
			err := fmt.Errorf("--walker=uring (and --io-uring) is not built into this binary")
			close(sink)
			<-reducerDone
			if prog != nil {
				prog.Stop()
			}
			cw.Errf("%s", err.Error())
			return &exitCodeError{code: 1, err: err}
		}
		walker = newUringWalker()
	case "stdlib":
		walker = stdlib.NewWalker()
	default:
		// Unreachable — resolveWalker validates above. Surface as an
		// internal error rather than silently treating any value as
		// stdlib. Same sink-close + reducer-drain ritual as the
		// defensive linux branch.
		err := fmt.Errorf("internal error: unresolved walker %q", resolvedWalker)
		close(sink)
		<-reducerDone
		if prog != nil {
			prog.Stop()
		}
		cw.Errf("%s", err.Error())
		return &exitCodeError{code: 1, err: err}
	}
	walker.SetPermReporter(cw.ReportPerm)
	walker.SetVerboseLogger(func(path string, err error) {
		cw.ReportVerbose("walk error: %s: %v", path, err)
	})
	walker.SetBrokenSymlinkReporter(func(path string) {
		// cw.Errf appends its own newline; do not include one here.
		cw.Errf("cannot access %s: No such file or directory", path)
	})
	walker.SetCycleReporter(func(path string) {
		// Silent skip on the wire (no counter bump); --verbose surfaces it
		// as a skip note, NOT a walk error.
		cw.ReportVerbose("skip %s: directory cycle", path)
	})
	for _, rd := range roots {
		if ctx.Err() != nil {
			break // SIGINT received; don't start more operands.
		}
		if rd.Spec.Kind == model.KindDir {
			if err := walker.WalkRoot(ctx, walkOpts, rd.Spec, sink); err != nil {
				// Root-fatal error: print and exit 1 — unless it's a
				// ctx.Canceled (then we proceed to render the partial
				// result with exit 2).
				if !errors.Is(err, context.Canceled) {
					close(sink)
					<-reducerDone
					// Stop progress before the diagnostic so the line
					// doesn't trail off into garbled stderr (PHASE_2.md
					// § 4.6 redraw protocol).
					if prog != nil {
						prog.Stop()
					}
					cw.Errf("%s", err.Error())
					return &exitCodeError{code: 1, err: err}
				}
			}
		} else {
			// Non-directory root: send RootEntry directly to the sink.
			select {
			case sink <- model.RootEntry{Spec: rd.Spec}:
			case <-ctx.Done():
			}
		}
	}

	// Step 9: close sink, wait for reducer.
	close(sink)
	<-reducerDone
	if reduceErr != nil {
		if prog != nil {
			prog.Stop()
		}
		cw.Errf("%s", reduceErr.Error())
		return &exitCodeError{code: 1, err: reduceErr}
	}

	// Stop the progress ticker BEFORE rendering. A deferred Stop()
	// fires only at function return — after the renderer has already
	// written to stdout — and a final ticker fire could splat
	// `\r\x1b[2K…` over the rendered table. This explicit call is the
	// documented synchronization barrier (PHASE_2.md § 4.5 / § 4.10);
	// the defer at instantiation covers panic / early-exit only.
	if prog != nil {
		prog.Stop()
	}

	// Step 11: render.
	normalizedOperands := make([]string, len(roots))
	for i, rd := range roots {
		normalizedOperands[i] = rd.Spec.Path
	}
	if renderErr := renderResult(out.stdout, result, normalizedOperands, sortOpts, colorMode, startedAt); renderErr != nil {
		// Step 12.3/4: classify write error.
		if errors.Is(renderErr, syscall.EPIPE) {
			return nil // exit 0
		}
		return &exitCodeError{code: 3, err: renderErr}
	}

	// Step 12.2: SIGINT → exit 2 (after rendering partial output).
	// Check BOTH result.Interrupted (cancellation during Phase A) AND
	// ctx.Err() (cancellation arriving between Phase A and end of render
	// — reducer's snapshot would be false in that window).
	if result.Interrupted || errors.Is(ctx.Err(), context.Canceled) {
		return &exitCodeError{code: 2, err: errors.New("interrupted")}
	}
	return nil
}

// renderResult dispatches to JSON or flat based on flags.
//
// AIDEV-NOTE: JSON output is unaffected by --si / --bytes / --human /
// --color — SPEC § 9.4 schema v1 always emits raw int64; machine
// consumers don't need color. Units mode + color only influence flat
// rendering (PHASE_2.md § 4.7 / § 4.9).
func renderResult(w io.Writer, result *reduce.Result, operands []string, sortOpts render.SortOpts, colorMode render.ColorMode, startedAt time.Time) error {
	if rootOpts.jsonOutput {
		return render.JSON(w, result, operands, render.JSONOpts{
			TopN: rootOpts.topN,
			Sort: sortOpts,
		}, startedAt)
	}
	unitsMode := chooseUnitsMode(rootOpts.bytesMode, rootOpts.si)
	stdoutIsTTY := render.StdoutIsTerminal()
	if rootOpts.tree {
		if err := render.Tree(w, result, render.TreeOpts{
			UnitsMode:   unitsMode,
			TopN:        rootOpts.topN,
			Sort:        sortOpts,
			Color:       colorMode,
			StdoutIsTTY: stdoutIsTTY,
			Bars:        rootOpts.bars,
			Depth:       rootOpts.depth,
		}, startedAt); err != nil {
			return err
		}
	} else {
		if err := render.Flat(w, result, render.FlatOpts{
			UnitsMode:   unitsMode,
			TopN:        rootOpts.topN,
			Sort:        sortOpts,
			Color:       colorMode,
			StdoutIsTTY: stdoutIsTTY,
			Bars:        rootOpts.bars,
		}, startedAt); err != nil {
			return err
		}
	}
	// Append histogram blocks below the main output (PHASE_3.md § 4.6 / § 4.8 step 3).
	if result.Histo != nil {
		if err := render.Histograms(w, result.Histo, render.HistoOpts{
			UnitsMode:   unitsMode,
			Color:       colorMode,
			StdoutIsTTY: stdoutIsTTY,
		}); err != nil {
			return err
		}
	}
	return nil
}

// parseHistoSet validates --histo flag values and returns the requested
// histogram set. Returns (nil, nil) when no --histo was given. Accepts
// any subset of {size, ext, tree, all}; `all` expands; duplicates collapse.
func parseHistoSet(values []string) (*histo.Set, error) {
	if len(values) == 0 {
		return nil, nil
	}
	want := make(map[string]bool, 3)
	for _, v := range values {
		switch v {
		case "size", "ext", "tree":
			want[v] = true
		case "all":
			want["size"], want["ext"], want["tree"] = true, true, true
		default:
			return nil, fmt.Errorf("invalid --histo=%q (want: size|ext|tree|all)", v)
		}
	}
	set := &histo.Set{}
	if want["size"] {
		set.Size = &histo.Size{}
	}
	if want["ext"] {
		set.Ext = &histo.Ext{}
	}
	if want["tree"] {
		set.Tree = &histo.Tree{}
	}
	return set, nil
}

// resolveWalker validates the --walker flag and the --io-uring opt-in,
// returning the concrete walker name ("linux", "stdlib", or "uring").
//
// PHASE_4.md § 4.8: "auto" resolves to "linux" on linux and "stdlib"
// elsewhere. "linux" on a non-linux build is rejected with a
// descriptive error.
//
// PHASE_5.md § 4.14:
//   - --io-uring is a boolean opt-in. When true, normalize
//     --walker={auto, linux, uring} → "uring" (the canonical walker
//     name). --walker=stdlib --io-uring is rejected.
//   - "uring" requires linux GOOS AND the uring build tag. Without
//     either, exit 1 with a descriptive error at flag-validation time.
//   - "auto" does NOT pick "uring" by default — uring is opt-in only.
//     Operators must pass --io-uring or --walker=uring explicitly.
func resolveWalker(name string, ioUring bool) (string, error) {
	if ioUring {
		switch name {
		case "auto", "linux", "uring":
			name = "uring" // unify to the canonical walker name
		case "stdlib":
			return "", fmt.Errorf("--io-uring requires the linux/uring walker, not --walker=stdlib")
		default:
			// Fall through to the default invalid-walker branch
			// below, which carries the right error message.
		}
	}
	switch name {
	case "auto":
		if runtime.GOOS == "linux" {
			return "linux", nil // auto does NOT pick uring; opt-in only
		}
		return "stdlib", nil
	case "linux":
		if runtime.GOOS != "linux" {
			return "", fmt.Errorf("--walker=linux is only available on linux (this binary was built for %s)", runtime.GOOS)
		}
		return "linux", nil
	case "uring":
		if runtime.GOOS != "linux" {
			return "", fmt.Errorf("--walker=uring (and --io-uring) is only available on linux (this binary was built for %s)", runtime.GOOS)
		}
		if !uringWalkerAvailable() {
			return "", fmt.Errorf("--walker=uring (and --io-uring) require the uring backend; rebuild with -tags=uring")
		}
		return "uring", nil
	case "stdlib":
		return "stdlib", nil
	default:
		return "", fmt.Errorf("invalid --walker=%q (want: auto|linux|stdlib|uring)", name)
	}
}

// progressMode is the parsed `--progress=...` value.
type progressMode int

const (
	progressAuto progressMode = iota
	progressAlways
	progressNever
)

func parseProgressMode(s string) (progressMode, error) {
	switch s {
	case "auto":
		return progressAuto, nil
	case "always":
		return progressAlways, nil
	case "never":
		return progressNever, nil
	default:
		return progressAuto, fmt.Errorf("invalid --progress=%q (want: auto|always|never)", s)
	}
}

// chooseUnitsMode picks the flat-renderer display format. --bytes wins
// (raw int64), then --si (1000-based), else IEC (1024-based). --human
// is the implicit default and doesn't need to be tested directly here.
func chooseUnitsMode(bytesMode, si bool) units.Mode {
	switch {
	case bytesMode:
		return units.ModeBytes
	case si:
		return units.ModeSI
	default:
		return units.ModeIEC
	}
}

// prepareOperand normalizes one operand and pre-stats it into a
// RootDescriptor per SPEC § 6.3 step 1-2.
//
// AIDEV-NOTE: RequireDir captures the POSIX trailing-slash rule BEFORE
// filepath.Clean strips it (SPEC § 6.3 v3.3 fix). Inputs like `file/`,
// `file/.`, `file/..` must error with ENOTDIR even after Clean rewrites
// them to a bare basename. Under -L (followSymlinks=true), the operand
// itself is dereferenced — a symlink-to-file root becomes that file
// (SPEC § 3.4 / § 6.3 step 2 stat selector); a broken `-L` root exits 1
// (root-stat failure per § 3.5 / § 6.3 step 4).
func prepareOperand(operand string, idx int, apparent, followSymlinks bool) (reduce.RootDescriptor, error) {
	requireDir := hasPosixDirRequiredSuffix(operand)

	abs, err := filepath.Abs(operand)
	if err != nil {
		return reduce.RootDescriptor{}, fmt.Errorf("operand %q: %w", operand, err)
	}
	abs = filepath.Clean(abs)

	// Under -L: use Stat (follow) directly. Otherwise: Lstat first,
	// then optionally re-stat under the POSIX trailing-slash rule.
	var (
		fi      fs.FileInfo
		statErr error
	)
	if followSymlinks {
		fi, statErr = os.Stat(abs)
	} else {
		fi, statErr = os.Lstat(abs)
	}
	if statErr != nil {
		return reduce.RootDescriptor{}, fmt.Errorf("operand %q: %w", operand, statErr)
	}

	// If RequireDir is set and the lstat'd object is a symlink, follow it
	// once (SPEC § 6.3 step 2 selector). Skipped under -L because Stat
	// already followed. POSIX trailing-slash special case.
	if !followSymlinks && requireDir && fi.Mode()&fs.ModeSymlink != 0 {
		if fi2, e2 := os.Stat(abs); e2 == nil {
			fi = fi2
		} else {
			return reduce.RootDescriptor{}, fmt.Errorf("operand %q: %w", operand, e2)
		}
	}

	if requireDir && !fi.IsDir() {
		return reduce.RootDescriptor{}, fmt.Errorf("operand %q: %w", operand, syscall.ENOTDIR)
	}

	kind := classifyKindFromFileInfo(fi)
	dev, ino, blocks, size, ok := platformStat(fi)
	if !ok {
		return reduce.RootDescriptor{}, fmt.Errorf("operand %q: stat returned non-syscall.Stat_t (unsupported platform?)", operand)
	}

	return reduce.RootDescriptor{
		Operand: operand,
		Spec: model.RootSpec{
			Path:   abs,
			Idx:    idx,
			Dev:    dev,
			Ino:    ino,
			Blocks: blocks * 512, // BYTES per types.go contract
			Size:   size,
			Kind:   kind,
		},
	}, nil
}

func hasPosixDirRequiredSuffix(operand string) bool {
	if operand == "" {
		return false
	}
	if strings.HasSuffix(operand, "/") {
		return true
	}
	if strings.HasSuffix(operand, "/.") || strings.HasSuffix(operand, "/..") {
		return true
	}
	return false
}

func classifyKindFromFileInfo(fi fs.FileInfo) model.EntryKind {
	if fi.IsDir() {
		return model.KindDir
	}
	m := fi.Mode()
	if m&fs.ModeSymlink != 0 {
		return model.KindSymlink
	}
	if m&(fs.ModeNamedPipe|fs.ModeSocket|fs.ModeDevice|fs.ModeCharDevice|fs.ModeIrregular) != 0 {
		return model.KindSpecial
	}
	return model.KindFile
}

// contextWithCancelSignals returns a ctx that is cancelled on
// SIGINT/SIGTERM.
func contextWithCancelSignals() (context.Context, context.CancelFunc) {
	// signal.NotifyContext is the standard library pattern for this; the
	// indirection allows test-time override.
	return signalNotifyContextHook(context.Background(), os.Interrupt, syscall.SIGTERM)
}
