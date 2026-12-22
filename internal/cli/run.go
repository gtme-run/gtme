package cli

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/gtme-run/gtme/internal/adapters"
	"github.com/gtme-run/gtme/internal/bundle"
	"github.com/gtme-run/gtme/internal/httpx"
	"github.com/gtme-run/gtme/internal/ledger"
	"github.com/gtme-run/gtme/internal/pipeline"
	"github.com/gtme-run/gtme/internal/planner"
	"github.com/gtme-run/gtme/internal/runner"
)

// cmdRun executes a pipeline file.
func cmdRun(ctx context.Context, env Env, args []string) error {
	fs := flag.NewFlagSet("run", flag.ContinueOnError)
	fs.SetOutput(env.Stderr)
	resume := fs.String("resume", "", "resume an existing run by id (or 'last')")
	concurrency := fs.Int("concurrency", 0, "worker pool size per step (default 4 or $GTME_CONCURRENCY)")
	dryRun := fs.Bool("dry-run", false, "hold deliver steps back: resolve and receipt their variables, send nothing")
	var resend, settle heldKeys
	fs.Var(&resend, "resend-unconfirmed", "with --resume: send the run's held deliveries, the ones that may have reached the target before it stopped (=KEY,… for some)")
	fs.Var(&settle, "settle-unconfirmed", "with --resume: mark the run's held deliveries settled, found at the target, and send nothing (=KEY,… for some)")
	simulate := fs.Bool("simulate", false, "execute the whole pipeline offline from recorded responses: no network, no spend, nothing sends, nothing persists")
	positional, err := parseFlags(fs, args)
	if err != nil {
		return err
	}
	if len(positional) != 1 {
		return fail(ExitValidation, "usage: gtme run pipeline.yaml [--resume RUN_ID [--resend-unconfirmed[=KEYS]] [--settle-unconfirmed[=KEYS]]] [--dry-run] [--simulate]")
	}
	if (resend.set || settle.set) && *resume == "" {
		return fail(ExitValidation, "--resend-unconfirmed and --settle-unconfirmed act on a resumed run's held deliveries; add --resume RUN_ID")
	}
	if *simulate && *dryRun {
		return fail(ExitValidation, "--simulate already withholds delivery; drop --dry-run")
	}
	if *simulate && *resume != "" {
		return fail(ExitValidation, "--simulate runs are ephemeral and cannot be resumed")
	}

	p, done, err := loadPipeline(env, positional[0])
	if err != nil {
		return err
	}
	defer done()
	l, err := openLedger(ctx)
	if err != nil {
		return err
	}
	defer l.Close()

	// The plan reads the ledger (SPEC §7, ADR-037): config values resolve,
	// SQL steps EXPLAIN — read-only, before anything runs.
	plan, err := planner.Build(ctx, p, l)
	if err != nil {
		// A simulated run touches no live API, so a missing credential must not
		// block it (SPEC §8: an agent validates offline before anyone sets keys);
		// every other plan problem still does.
		if !*simulate || !onlyCredentialProblems(err) {
			return planFailure(err)
		}
		fmt.Fprintf(env.Stderr, "simulate: ignoring missing credentials (%v)\n", err)
	}

	// Group references resolve against the ledger before anything runs
	// (SPEC §7, ADR-021) — enforced under --simulate too: a missing group is
	// a contract error, not a credential.
	// Always: the terminus and every group/deliver are checked against
	// their group's type when it exists (SPEC §7, ADR-054).
	if err := plan.CheckGroups(ctx, l); err != nil {
		return planFailure(err)
	}

	if *simulate {
		// Ephemerality is the durability exclusion (SPEC §8): the simulated run
		// executes against a throwaway copy of the ledger, so its writes cannot
		// reach projection or cache and it never appears in `gtme runs`.
		tmp, cleanup, err := ephemeralLedger(ctx, l)
		if err != nil {
			return fail(ExitOther, "%v", err)
		}
		defer cleanup()
		l.Close()
		l = tmp
	}

	// Collect first (SPEC §8, ADR-038): when this pipeline's latest run ended
	// with a step in flight, a plain `gtme run` resumes it rather than
	// sourcing anew — nothing is submitted twice by habit. --simulate runs
	// against a throwaway ledger and never defers, so it is exempt.
	if *resume == "" && !*simulate {
		if last, err := l.LastRunForPipeline(ctx, p.Name); err == nil {
			switch status, _ := liveness(l, last); {
			case last.Status == ledger.StatusPending:
				*resume = last.ID
				fmt.Fprintf(env.Stderr, "collecting run %s — the latest run of %q ended with a step in flight\n", last.ID, p.Name)
			case status == statusInterrupted:
				// Never resumed by habit (ADR-061): a crashed deliver step may
				// hold records a person should check first (ADR-060).
				fmt.Fprintf(env.Stderr, "run %s of %q was interrupted; this starts a new run. To finish that one instead: gtme run %s --resume %s\n",
					last.ID, p.Name, positional[0], last.ID)
			}
		}
	}
	if *dryRun {
		for i := range plan.Steps {
			if plan.Steps[i].Deferred {
				fmt.Fprintf(env.Stderr, "warning: --dry-run has nothing to hold back here — a deferred pipeline carries no deliver step; the judgment defers as an armed run would\n")
				break
			}
		}
	}
	runID, err := resolveRunID(ctx, l, p.Name, *resume)
	if err != nil {
		return err
	}

	res, runErr := runner.Execute(ctx, runner.Options{
		Ledger:      l,
		Plan:        plan,
		Stderr:      env.Stderr,
		Concurrency: *concurrency,
		ResumeRunID: runID,
		// Held deliveries go out only on this explicit release (ADR-060).
		ResendUnconfirmed: resend.set,
		ResendKeys:        resend.keys,
		SettleUnconfirmed: settle.set,
		SettleKeys:        settle.keys,
		PipelinePath:      positional[0],
		DryRun:            *dryRun,
		Simulate:          *simulate,
		// The in-run walk of a human/* step needs someone to ask (SPEC §8,
		// ADR-049): with a terminal on stdin the run asks, otherwise the
		// records wait in the ledger for `gtme answer`.
		Stdin:       env.Stdin,
		Interactive: stdinIsTerminal(env),
	})
	if res != nil {
		runner.PrintReceipt(env.Stderr, res)
	}
	if runErr != nil {
		var refused *runner.RefusedError
		if errors.As(runErr, &refused) {
			return fail(ExitValidation, "%v", refused)
		}
		// A provider that rejected our credentials or rate-limited us deserves its
		// own exit code, not a generic failure (SPEC §8).
		if code := httpx.ExitCodeFor(runErr); code != 0 {
			return exitError{code: code, err: runErr}
		}
		return fail(ExitOther, "%v", runErr)
	}
	return nil
}

// stringListFlag collects repeatable string flags (e.g. --trace a --trace b).
type stringListFlag []string

func (f *stringListFlag) String() string { return strings.Join(*f, ",") }
func (f *stringListFlag) Set(v string) error {
	*f = append(*f, v)
	return nil
}

// openBrowser launches the OS default browser for a local HTML file.
// Replaced in tests so CLI tests never spawn a real browser.
var openBrowser = func(path string) error {
	abs, err := filepath.Abs(path)
	if err != nil {
		return err
	}
	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "darwin":
		cmd = exec.Command("open", abs)
	default:
		cmd = exec.Command("xdg-open", abs)
	}
	return cmd.Start()
}

// cmdPlan validates one or more pipelines (in execution order) and prints the
// resolved plan or its field-level lineage without executing anything.
func cmdPlan(ctx context.Context, env Env, args []string) error {
	fs := flag.NewFlagSet("plan", flag.ContinueOnError)
	fs.SetOutput(env.Stderr)
	// ADR-051: two renderings of the same resolved plan, never a second plan.
	viz := fs.Bool("viz", false, "append a diagram of the resolved plan")
	vizOnly := fs.Bool("viz-only", false, "print the diagram in place of the listing")
	// Field-level lineage interfaces over the resolved plan(s).
	unused := fs.Bool("unused", false, "print fields and typesafe/ask questions read by no later step")
	var traces stringListFlag
	fs.Var(&traces, "trace", "trace a field or question forwards and backwards (repeatable)")
	lineageJSON := fs.Bool("lineage-json", false, "write the field-level lineage graph as JSON to stdout")
	htmlPath := fs.String("html", "", "write an interactive field-level lineage webpage to PATH (or '-' for stdout)")
	openFlag := fs.Bool("open", false, "with --html PATH, open the generated webpage in the default browser")

	positional, err := parseFlags(fs, args)
	if err != nil {
		return err
	}
	if len(positional) < 1 {
		return fail(ExitValidation, "usage: gtme plan pipeline.yaml [pipeline2.yaml ...] [--viz|--viz-only] [--unused] [--trace FIELD] [--lineage-json] [--html PATH [--open]]")
	}
	if *viz && *vizOnly {
		return fail(ExitValidation, "--viz and --viz-only contradict each other: --viz appends the diagram to the listing, --viz-only prints it alone")
	}
	if *openFlag && *htmlPath == "" {
		return fail(ExitValidation, "--open requires --html PATH")
	}
	if *openFlag && *htmlPath == "-" {
		return fail(ExitValidation, "--open cannot be used with --html - (stdout)")
	}
	if *lineageJSON && *htmlPath == "-" {
		return fail(ExitValidation, "--lineage-json and --html - both write to stdout; pass a file path to --html")
	}

	// The ledger is read at plan time (SPEC §7: group references, config
	// values, SQL EXPLAIN — all read-only, zero network, zero spend). It is
	// opened here the way `gtme run` opens it; a fresh one is empty, which
	// the checks report as what it is.
	l, err := openLedger(ctx)
	if err != nil {
		return err
	}
	defer l.Close()

	// Resolve every pipeline in order, carrying upstream terminus/deliver
	// groups forward so composed multi-pipeline runs validate end-to-end
	// even before the first pipeline has run.
	plans := make([]*planner.Plan, 0, len(positional))
	plannedGroups := map[string]string{}
	for _, path := range positional {
		plan, err := buildOnePlan(ctx, env, path, l, plannedGroups)
		if err != nil {
			return err
		}
		plans = append(plans, plan)
		for gname, et := range plan.OutputGroups() {
			plannedGroups[gname] = et
		}
	}

	hasLineageMode := *unused || len(traces) > 0 || *lineageJSON || *htmlPath != ""
	// Default listing / --viz / --viz-only: preserved identically whenever
	// no lineage-only flag is passed, or when --viz/--viz-only is explicitly requested.
	if !hasLineageMode || *viz || *vizOnly {
		for i, plan := range plans {
			if i > 0 {
				fmt.Fprintln(env.Stderr)
			}
			if !*vizOnly {
				planner.Print(env.Stderr, plan)
			}
			if *viz || *vizOnly {
				if *viz {
					fmt.Fprintln(env.Stderr)
				}
				planner.Viz(env.Stderr, plan)
			}
		}
	}

	if !hasLineageMode {
		return nil
	}

	g := planner.BuildLineage(plans, positional)

	if *lineageJSON {
		if err := planner.WriteLineageJSON(env.Stdout, g); err != nil {
			return fail(ExitOther, "writing lineage json: %v", err)
		}
	}
	if *htmlPath != "" {
		if *htmlPath == "-" {
			if err := planner.WriteLineageHTML(env.Stdout, g); err != nil {
				return fail(ExitOther, "writing lineage html: %v", err)
			}
		} else {
			if dir := filepath.Dir(*htmlPath); dir != "" && dir != "." {
				if err := os.MkdirAll(dir, 0o755); err != nil {
					return fail(ExitOther, "creating directory for %s: %v", *htmlPath, err)
				}
			}
			f, err := os.Create(*htmlPath)
			if err != nil {
				return fail(ExitOther, "creating %s: %v", *htmlPath, err)
			}
			werr := planner.WriteLineageHTML(f, g)
			cerr := f.Close()
			if werr != nil {
				return fail(ExitOther, "writing %s: %v", *htmlPath, werr)
			}
			if cerr != nil {
				return fail(ExitOther, "closing %s: %v", *htmlPath, cerr)
			}
			fmt.Fprintf(env.Stderr, "lineage html → %s\n", *htmlPath)
			if *openFlag {
				if err := openBrowser(*htmlPath); err != nil {
					return fail(ExitOther, "opening %s: %v", *htmlPath, err)
				}
			}
		}
	}
	if *unused {
		if *viz || *vizOnly {
			fmt.Fprintln(env.Stderr)
		}
		planner.WriteUnused(env.Stderr, g)
	}
	for i, q := range traces {
		if i > 0 || *unused || *viz || *vizOnly {
			fmt.Fprintln(env.Stderr)
		}
		planner.WriteTrace(env.Stderr, g, q)
	}
	return nil
}

func buildOnePlan(ctx context.Context, env Env, path string, l *ledger.Ledger, plannedGroups map[string]string) (*planner.Plan, error) {
	p, done, err := loadPipeline(env, path)
	if err != nil {
		return nil, err
	}
	defer done()
	plan, err := planner.BuildWithGroups(ctx, p, l, plannedGroups)
	if err != nil {
		return nil, planFailure(err)
	}
	if err := plan.CheckGroupsWith(ctx, l, plannedGroups); err != nil {
		return nil, planFailure(err)
	}
	return plan, nil
}

// loadPipeline loads a pipeline file or a campaign bundle. A bundle path is
// accepted wherever a pipeline path is (SPEC §8, ADR-029): hashes verify, the
// pipeline loads from inside, and the bundle's own bindings resolve first —
// nothing outside it except credentials. done undoes that resolution order.
func loadPipeline(env Env, path string) (*pipeline.Pipeline, func(), error) {
	if bundle.IsBundle(path) {
		m, p, err := bundle.Load(path)
		if err != nil {
			return nil, nil, fail(ExitValidation, "%v", err)
		}
		adapters.BundleDir = bundle.AdaptersDir(path)
		fmt.Fprintf(env.Stderr, "bundle %s (frozen from run %s) — hashes verified\n", m.Name, m.SourceRunID)
		return p, func() { adapters.BundleDir = "" }, nil
	}
	p, err := pipeline.Load(path)
	if err != nil {
		return nil, nil, fail(ExitValidation, "%v", err)
	}
	return p, func() {}, nil
}

// onlyCredentialProblems reports whether every plan problem is a missing
// credential.
func onlyCredentialProblems(err error) bool {
	var pe *planner.Errors
	if !errors.As(err, &pe) || len(pe.Problems) == 0 {
		return false
	}
	for _, p := range pe.Problems {
		if p.Kind != planner.KindCredential {
			return false
		}
	}
	return true
}

// ephemeralLedger copies the ledger into a throwaway file (VACUUM INTO — a
// consistent snapshot even under WAL) and opens it. cleanup removes it.
func ephemeralLedger(ctx context.Context, l *ledger.Ledger) (*ledger.Ledger, func(), error) {
	f, err := os.CreateTemp("", "gtme-simulate-*.db")
	if err != nil {
		return nil, nil, err
	}
	path := f.Name()
	f.Close()
	os.Remove(path) // VACUUM INTO refuses an existing file
	if _, err := l.DB().ExecContext(ctx, "VACUUM INTO ?", path); err != nil {
		return nil, nil, fmt.Errorf("copying ledger for simulation: %w", err)
	}
	tmp, err := ledger.Open(ctx, path)
	if err != nil {
		return nil, nil, err
	}
	cleanup := func() {
		tmp.Close()
		os.Remove(path)
		os.Remove(path + "-wal")
		os.Remove(path + "-shm")
	}
	return tmp, cleanup, nil
}

// planFailure maps plan problems onto exit codes (SPEC §8): contract and config
// problems are validation errors, missing credentials are auth errors.
func planFailure(err error) error {
	var pe *planner.Errors
	if errors.As(err, &pe) {
		return exitError{code: pe.ExitCode(), err: err}
	}
	return exitError{code: ExitValidation, err: err}
}

// resolveRunID turns a --resume value into a run id. `last` is the newest run
// of the named pipeline — the explicit form of collect-first (SPEC §8), which
// is scoped the same way — never another pipeline's run (#122).
func resolveRunID(ctx context.Context, l *ledger.Ledger, pipeline, resume string) (string, error) {
	switch resume {
	case "":
		return "", nil
	case "last":
		run, err := l.LastRunForPipeline(ctx, pipeline)
		if err != nil {
			if errors.Is(err, ledger.ErrNotFound) {
				return "", fail(ExitValidation, "no runs to resume for pipeline %q", pipeline)
			}
			return "", fail(ExitOther, "%v", err)
		}
		return run.ID, nil
	default:
		if _, err := l.GetRun(ctx, resume); err != nil {
			if errors.Is(err, ledger.ErrNotFound) {
				return "", fail(ExitValidation, "unknown run %s", resume)
			}
			return "", fail(ExitOther, "%v", err)
		}
		return resume, nil
	}
}

// openLedger opens the ledger, telling the operator to run init when it is
// missing rather than silently creating a half-configured home.
func openLedger(ctx context.Context) (*ledger.Ledger, error) {
	l, err := ledger.Open(ctx, "")
	if err != nil {
		return nil, fail(ExitOther, "%v", err)
	}
	return l, nil
}

// heldKeys is --resend-unconfirmed / --settle-unconfirmed (ADR-064): given
// bare it means every held record, given =KEY,… those identity keys only.
type heldKeys struct {
	set  bool
	keys []string
}

func (h *heldKeys) String() string   { return strings.Join(h.keys, ",") }
func (h *heldKeys) IsBoolFlag() bool { return true }

func (h *heldKeys) Set(v string) error {
	h.set = true
	if v == "true" {
		return nil
	}
	for _, k := range strings.Split(v, ",") {
		if k = strings.TrimSpace(k); k != "" {
			h.keys = append(h.keys, k)
		}
	}
	return nil
}
