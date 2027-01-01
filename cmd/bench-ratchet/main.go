// Command bench-ratchet runs Go benchmarks, normalizes results against
// a calibration anchor benchmark, and compares them to a stored
// baseline. The goal is to catch perf regressions in CI without
// requiring the CI machine to match the developer's machine: we report
// every benchmark as a multiple of BenchmarkRatchetAnchor's ns/op,
// which is a tight CPU loop with no allocations and no project code.
//
// # Architecture
//
// Two phases, each independently runnable:
//
//  1. capture — runs `go test -bench` per package, streams each
//     parsed benchmark line as one JSON object to a .jsonl file as
//     it arrives. Resilient: if a later benchmark hangs or panics,
//     earlier results are already on disk.
//  2. aggregate — reads one or more .jsonl files, normalizes against
//     the anchor, emits the consolidated baseline JSON.
//
// The check/update/show one-shot modes are wrappers: capture →
// aggregate → (compare | write | print).
//
// Modes:
//
//	bench-ratchet check     (default)   capture, aggregate, compare to baseline
//	bench-ratchet update                capture, aggregate, write baseline
//	bench-ratchet show                  capture, aggregate, print baseline
//	bench-ratchet capture               capture only, write .jsonl
//	bench-ratchet aggregate             aggregate prior .jsonl(s) into baseline
//	bench-ratchet snapshot              capture, aggregate, write immutable snapshot
//
// Flags:
//
//	-baseline string    baseline JSON path; with snapshot, snapshot output path
//	                    (default docs/perf/baseline.json)
//	-budget float       fractional regression tolerated (default 0.05)
//	-packages string    space-sep go packages to bench (default: discover)
//	-count int          go test -count (default 1)
//	-benchtime string   go test -benchtime (default 1s)
//	-filter string      regexp filter on bench names (default: all)
//	-profile string     named profile (e.g. pr-fast): a fixed job list plus
//	                    default count/benchtime/budget; excludes manual flags
//	-timeout string     go test -timeout per package (default 10m)
//	-out string         capture .jsonl output path
//	                    (default docs/perf/.runs/<sha>-<ts>.jsonl)
//	-in string          aggregate .jsonl input path (default = -out path)
//
// The baseline records both absolute ns/op (useful when same-machine
// drift is what matters) and ratio_to_anchor (machine-portable). The
// check is anchor-normalized: a slowdown is flagged only when the
// CURRENT ratio_to_anchor exceeds the BASELINE ratio_to_anchor by more
// than -budget. If the CPU model differs from the baseline, we still
// compare (that's the whole point of the anchor), but we print a
// warning so a confused reader has context.
package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/nooga/let-go/pkg/perfdata"
	"golang.org/x/perf/benchfmt"
)

const (
	defaultBaselinePath = "docs/perf/baseline.json"
	defaultRunsDir      = "docs/perf/.runs"
	defaultBudget       = 0.05
	// allocBudget is the tolerance for the machine-independent allocs/bytes
	// gate. These metrics are deterministic (no CPU-dependent noise), so the
	// budget is tight — it only absorbs rare boundary effects (e.g. a map
	// resize landing one element differently).
	allocBudget = 0.02
	// 4 reps minimum: the first is discarded as warmup by reduceSamples,
	// leaving >=3 for a meaningful median (a median of 2 doesn't exist).
	defaultCount     = 4
	defaultBenchtime = "1s"
	defaultTimeout   = "10m"
	defaultTags      = "gogen_ir"
	anchorName       = "BenchmarkRatchetAnchor"
	anchorPackage    = "github.com/nooga/let-go/pkg/vm"
	schemaVersion    = 2

	// The default (CI-gating) scope: the end-to-end jank suite and targeted
	// IR compile benchmark measured under both VM variants, plus the
	// calibration anchor. This is deliberately tiny (~1 min) — the pkg/vm
	// micro-benchmark fleet is only run under -full.
	suitePackage     = "github.com/nooga/let-go/test"
	suiteFilter      = "^BenchmarkClojureTestSuite$"
	suiteTotalFilter = "^BenchmarkClojureTestSuiteCompileAndRun$"
	anchorFilter     = "^BenchmarkRatchetAnchor$"

	// IR-compile throughput: the IR-optimizing compile path (build →
	// optimize-fn → bytecode) over a fixed corpus, measured under both VM
	// variants. Unlike the jank suite (runtime execution of unlowered
	// clojure.core), this is the workload the gogen_ir pass overrides
	// actually run — the yardstick for "is the lowered-Go IR usable?".
	// Its pkg/ir test binary links the lowered tree via the generated
	// zz_gogen_ir_wire_test.go, so the gogen_ir variant dispatches native.
	irCompilePackage = "github.com/nooga/let-go/pkg/ir"
	irCompileFilter  = "^BenchmarkIRCompile$"

	// Startup cost: the compiler's bundle-boot path — decode the precompiled
	// core bundle, run clojure.core, the lg baseline and the hybrid
	// namespaces, and mark the rest needs-load — exactly what `lg -e nil`
	// does minus process spawn. A namespace left needs-load keeps its chunks
	// undecoded until its first require (bytecode.DecodeBundle), so code
	// added there does not move this gate; code added to core, a baseline or
	// a hybrid does, as a real process pays for it. This is the guard for
	// startup regressions (the per-instruction source-map / local-var realloc
	// churn that doubled cold-start). Its B/op and allocs/op are deterministic
	// and machine-independent, so the ratchet catches a reintroduction even
	// when ns/op is noisy.
	initPackage = "github.com/nooga/let-go/pkg/compiler"
	initFilter  = "^BenchmarkInitFromLGB$"
)

// defaultPackages is the scope when no -packages flag is given.
//
//   - pkg/vm: VM-runtime micro-benchmarks (FrameAlloc, FuncInvoke,
//     IsTruthy, vector/seq ops, …) and the anchor itself.
//   - ./test: BenchmarkClojureTestSuite — the end-to-end "real Lisp
//     at scale" wall-time measurement over the full
//     clojure-test-suite corpus. Catches compile + run regressions
//     that pkg/vm micro-benches don't see.
//
// We deliberately keep the -full default scope narrow: no broad
// compile-time (pkg/compiler) or bytecode-decode (pkg/bytecode)
// fleet. The ONE IR-pipeline benchmark we do gate is the targeted
// BenchmarkIRCompile (pkg/ir), and only in the fast gate under both VM
// variants — it is the yardstick for native-IR usability and the number
// Part-2 (direct-call rewrite) must move. Everything else in pkg/ir
// internals stays measured by other tooling (parity scripts, `make
// build`). Narrow scope means a slow compiler change doesn't trip the
// ratchet AND each in-scope bench gets more of the sample budget.
var defaultPackages = []string{
	"github.com/nooga/let-go/pkg/vm",
	"github.com/nooga/let-go/test",
}

type Baseline = perfdata.Baseline
type Machine = perfdata.Machine
type AnchorRecord = perfdata.Anchor
type MachineBaseline = perfdata.MachineBaseline
type BenchmarkEntry = perfdata.BenchmarkEntry
type BenchmarkSample = perfdata.BenchmarkSample
type StreamRecord = perfdata.StreamRecord

// Result is the in-memory parse of one benchmark line.
type Result struct {
	Package     string
	Name        string
	Iterations  int64
	NSPerOp     float64
	BytesPerOp  int64
	AllocsPerOp int64
	Samples     []BenchmarkSample
}

// FullName is "<package>.<benchmark name without -N suffix>".
func (r Result) FullName() string {
	return r.Package + "." + r.Name
}

func parseMode(flags *flag.FlagSet, args []string) (string, error) {
	// Remove the first positional mode so FlagSet can parse both sides of
	// it. Leave an explicit "--" and its trailing arguments for FlagSet.
	var mode string
	hasMode := false
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			break
		}
		if len(arg) < 2 || arg[0] != '-' {
			mode, hasMode = arg, true
			args = slices.Concat(args[:i], args[i+1:])
			break
		}
		name, _, attached := strings.Cut(strings.TrimPrefix(arg[1:], "-"), "=")
		f := flags.Lookup(name)
		if f == nil {
			break // FlagSet handles unknown flags and implicit help.
		}
		if attached {
			continue
		}
		if boolean, ok := f.Value.(interface{ IsBoolFlag() bool }); ok && boolean.IsBoolFlag() {
			continue
		}
		i++ // A non-boolean flag consumes the next argument as its value.
	}

	if err := flags.Parse(args); err != nil {
		return "", err
	}
	rest := flags.Args()
	if !hasMode && len(rest) > 0 {
		mode, hasMode = rest[0], true
		rest = rest[1:]
	}
	if len(rest) > 0 {
		return "", fmt.Errorf("unexpected argument %q", rest[0])
	}
	if !hasMode {
		mode = "check"
	}
	switch mode {
	case "check", "update", "show", "capture", "aggregate", "snapshot", "machine-key", "seed-baseline":
		return mode, nil
	default:
		return "", fmt.Errorf("unknown mode %q (want check / update / show / capture / aggregate / snapshot / machine-key / seed-baseline)", mode)
	}
}

func main() {
	var (
		baselinePath     = flag.String("baseline", defaultBaselinePath, "baseline JSON path")
		budget           = flag.Float64("budget", defaultBudget, "fractional regression tolerated before flagging (0.05 = 5%)")
		packages         = flag.String("packages", "", "space-separated go packages to bench (default: discover)")
		count            = flag.Int("count", defaultCount, "go test -count")
		benchtime        = flag.String("benchtime", defaultBenchtime, "go test -benchtime")
		filter           = flag.String("filter", "", "regexp filter on benchmark names (default: all)")
		timeout          = flag.String("timeout", defaultTimeout, "go test -timeout per package")
		outPath          = flag.String("out", "", "capture .jsonl output path (default: docs/perf/.runs/<sha>-<ts>.jsonl)")
		inPath           = flag.String("in", "", "aggregate .jsonl input path (default: most recent under docs/perf/.runs/)")
		force            = flag.Bool("force", false, "with update: bypass the ratchet — replace current-machine timing and rebase global deterministic metrics. Use sparingly for accepted regressions.")
		acceptDet        = flag.Bool("accept-deterministic", false, "with update -force: also write allocs/op and bytes/op the run measured WORSE than the stored bar. Without it a forced rebaseline moves timing only, since allocs/bytes are a property of the code rather than of this host and every profile is gated against them.")
		shaOverride      = flag.String("sha", "", "override the SHA recorded for this run (default: git rev-parse HEAD of cwd). Use when aggregating a capture from a worktree that differs from cwd.")
		tags             = flag.String("tags", defaultTags, "go test -tags. Default 'gogen_ir' so the lowered-to-Go VM is compiled into the test binary alongside the bytecode VM. Has no effect on releases that pre-date the lowered-Go work (the build tag matches no files there).")
		format           = flag.String("format", "text", "report format: text (default, ANSI terminal), markdown (GitHub/Slack-friendly table), json (the raw baseline)")
		full             = flag.Bool("full", false, "run the FULL benchmark profile: pkg/vm fleet under -tags plus jank + IR compile under both VM variants. Slow (~25 min) — for mainline profiling and manual deep-dives.")
		profile          = flag.String("profile", "", "named benchmark profile (e.g. 'pr-fast'). Mutually exclusive with -packages/-filter/-full. Sets the job list plus default count/benchtime/budget; explicit flags still override.")
		wasm             = flag.Bool("wasm", false, "run benchmarks under GOOS=js/wasm via the go_js_wasm_exec shim (Node), reporting the machine as js/wasm. Forces -tags off (the wasm bundle ships the bytecode VM, not the lowered-Go path). Slower and noisier than native; for the wasm A/B gate.")
		perfDataDir      = flag.String("perf-data-dir", "", "seed-baseline only: directory containing perf-data timeline snapshots (e.g., /path/to/perf-data/timeline)")
		seedWindow       = flag.Int("seed-window", defaultSeedWindow, "seed-baseline only: how many recent snapshots per machine key to reduce. One snapshot is one CI run; seeding from a single run pins whatever that run happened to measure.")
		seedCoherenceTol = flag.Float64("seed-coherence-tolerance", defaultSeedCoherenceTolerance, "seed-baseline only: reject a snapshot whose ratio_to_anchor values sit, in median, further than this fraction off the rest of its window. Catches a mixed capture; deliberately NOT a check on the anchor's absolute drift, which moves without the ratios moving.")
		seedIterTol      = flag.Float64("seed-iteration-tolerance", defaultSeedIterationTolerance, "seed-baseline only: report a benchmark whose b.N spread across the window exceeds this fraction. Reported, not excluded.")
		seedMinIters     = flag.Int64("seed-min-iterations", defaultSeedMinIterations, "seed-baseline only: report a benchmark whose median b.N falls below this. Reported, not excluded.")
		seedArch         = flag.String("seed-arch", defaultSeedArch, "seed-baseline only: architecture to seed from (#651: amd64-only initial seed).")
		seedMinWindow    = flag.Int("seed-min-window", defaultSeedMinWindow, "seed-baseline only: skip a machine key with fewer snapshots than this. A tier seeded from one or two runs has no window to disagree with, so every floor is a single observation.")
	)
	mode, err := parseMode(flag.CommandLine, os.Args[1:])
	if err != nil {
		die("%v", err)
	}

	// Wasm mode: resolve the exec shim and pin the reported machine to js/wasm.
	// The benchmark bundle xsofy ships runs the bytecode interpreter, so drop the
	// gogen_ir tag — it also sidesteps building the lowered-Go tree under js/wasm.
	if *wasm {
		shim, err := resolveWasmExec()
		if err != nil {
			die("wasm: %v", err)
		}
		wasmExec = shim
		*tags = ""
	}

	// machine-key: print the canonical machine token ("<arch>-<cpumodel>",
	// slugified) and exit — no benchmarks. The perf-timeline workflow uses it
	// to name timeline snapshots so two machine classes that share a GOARCH
	// (e.g. Apple M1 vs M2, both arm64) get DISTINCT filenames and cannot
	// overwrite each other's snapshot on the perf-data branch. Keeping this
	// here (vs a shell reimplementation) makes the filename dimension track the
	// exact "<arch>/<CPUModel>" partition the timeline groups snapshots by.
	if mode == "machine-key" {
		fmt.Println(machineKey())
		return
	}

	// seed-baseline: derive the baseline from perf-data timeline snapshots per
	// #651. Filters to one architecture, preserves the existing M3 profile, and
	// reduces a WINDOW of recent snapshots per machine key rather than trusting
	// the newest one — see seed.go for why a single snapshot is not a baseline.
	if mode == "seed-baseline" {
		if *perfDataDir == "" {
			die("seed-baseline requires -perf-data-dir <path>")
		}
		if *seedWindow < 1 {
			die("-seed-window must be at least 1")
		}
		if *seedMinWindow < 1 || *seedMinWindow > *seedWindow {
			die("-seed-min-window must be between 1 and -seed-window (%d)", *seedWindow)
		}
		seedBaseline(*baselinePath, *perfDataDir, seedOptions{
			window:             *seedWindow,
			coherenceTolerance: *seedCoherenceTol,
			iterationTolerance: *seedIterTol,
			minIterations:      *seedMinIters,
			archPrefix:         *seedArch,
			minWindow:          *seedMinWindow,
		})
		return
	}

	// aggregate-only mode reads an existing .jsonl, no benchmarks run.
	if mode == "aggregate" || (mode == "snapshot" && *inPath != "") {
		path := *inPath
		if path == "" {
			var err error
			path, err = mostRecentRun()
			if err != nil {
				die("locate input: %v\n  hint: pass -in <file.jsonl>", err)
			}
		}
		fmt.Printf("bench-ratchet: aggregate from %s\n", path)
		current, err := aggregateFromFile(path)
		if err != nil {
			die("aggregate: %v", err)
		}
		if *shaOverride != "" {
			current.CapturedAtSHA = *shaOverride
		}
		if mode == "snapshot" {
			writeSnapshot(*baselinePath, current)
		} else {
			writeOrCheck(*baselinePath, current, "update", *budget, *force, *acceptDet, *format, nil)
		}
		return
	}

	// check / update / show / capture / snapshot all need a capture phase.
	manual := *packages != "" || *filter != ""
	filterRE, err := compileFilter(*filter)
	if err != nil {
		die("invalid -filter regexp: %v", err)
	}

	// Effective tuning: a profile's count/benchtime/budget apply only where the
	// flag wasn't set explicitly, so an operator can still override per run.
	set := map[string]bool{}
	flag.Visit(func(f *flag.Flag) { set[f.Name] = true })
	effCount, effBenchtime, effBudget := *count, *benchtime, *budget

	var jobs []captureJob
	var scope string
	if *profile != "" {
		if manual || *full {
			die("-profile can't be combined with -packages/-filter/-full")
		}
		p, ok := profiles[*profile]
		if !ok {
			die("unknown profile %q (have: %s)", *profile, profileNames())
		}
		jobs, err = p.jobs(*tags)
		if err != nil {
			die("profile %q: %v", *profile, err)
		}
		scope = "profile " + *profile
		if p.count != 0 && !set["count"] {
			effCount = p.count
		}
		if p.benchtime != "" && !set["benchtime"] {
			effBenchtime = p.benchtime
		}
		if p.budget != 0 && !set["budget"] {
			effBudget = p.budget
		}
	} else {
		jobs, scope, err = buildJobs(*packages, *tags, *full, manual, filterRE)
		if err != nil {
			die("%v", err)
		}
	}

	// The reduction needs at least 3 reps for a true median (count >= 4 gets
	// warmup-discard + median, count 3 a plain median-of-3). Below that it
	// degenerates to a single sample; runs that accept the tradeoff for
	// wall-clock reasons still work, but the degradation must never be silent.
	if effCount < 3 && mode != "show" {
		fmt.Fprintf(os.Stderr, "bench-ratchet: WARNING: -count %d cannot form a median; "+
			"use -count >= 3 (>= 4 adds a discarded warmup rep). Results are more outlier-sensitive.\n",
			effCount)
	}

	if *outPath == "" {
		*outPath = defaultRunPath()
	}
	if dir := filepath.Dir(*outPath); dir != "" {
		_ = os.MkdirAll(dir, 0o755)
	}

	fmt.Printf("bench-ratchet: %s mode, %s, %d job(s), budget=%.1f%%\n",
		mode, scope, len(jobs), effBudget*100)
	for _, j := range jobs {
		variant := ""
		if j.variant != "" {
			variant = " [" + j.variant + "]"
		}
		tagNote := ""
		if j.tags != "" {
			tagNote = " -tags " + j.tags
		}
		fmt.Printf("  - %s%s%s  (bench %s)\n", j.pkg, variant, tagNote, j.filter.String())
	}
	fmt.Printf("  raw .jsonl: %s\n", *outPath)

	if err := captureJobs(jobs, effCount, effBenchtime, *timeout, *outPath); err != nil {
		die("capture: %v", err)
	}

	if mode == "capture" {
		fmt.Printf("\ncaptured → %s\n", *outPath)
		return
	}

	current, err := aggregateFromFile(*outPath)
	if err != nil {
		die("aggregate: %v", err)
	}
	if *shaOverride != "" {
		current.CapturedAtSHA = *shaOverride
	}

	if mode == "snapshot" {
		writeSnapshot(*baselinePath, current)
	} else {
		writeOrCheck(*baselinePath, current, mode, effBudget, *force, *acceptDet, *format, jobs)
	}
}

func writeSnapshot(path string, current MachineBaseline) {
	if path == defaultBaselinePath {
		die("snapshot mode needs -baseline <snapshot.json>; refusing to write %s", defaultBaselinePath)
	}
	if _, err := os.Stat(path); err == nil {
		die("snapshot %s already exists; refusing to overwrite immutable perf history", path)
	} else if err != nil && !os.IsNotExist(err) {
		die("stat snapshot %s: %v", path, err)
	}
	stampAll(&current)
	key := perfdata.MachineKey(current.Machine)
	b := Baseline{Version: schemaVersion, Machines: map[string]MachineBaseline{key: current}}
	if err := writeBaseline(path, b); err != nil {
		die("write snapshot: %v", err)
	}
	fmt.Printf("\nwrote snapshot → %s (%d benchmarks for %s)\n", path, len(current.Benchmarks), key)
}

// writeOrCheck dispatches the post-aggregate action. jobs is the capture
// scope of THIS run (nil when aggregating from a pre-recorded .jsonl, where
// the scope is unknown); check reporting uses it to suppress out-of-scope
// baseline entries instead of listing them as MISSING.
func writeOrCheck(baselinePath string, current MachineBaseline, mode string, budget float64, force, acceptDeterministic bool, format string, jobs []captureJob) {
	switch mode {
	case "show":
		switch format {
		case "markdown":
			printBaselineMarkdown(current)
		case "json", "text", "":
			printBaseline(current)
		default:
			die("unknown -format %q (want text / markdown / json)", format)
		}
	case "update":
		// Ratchet semantics are scoped to THIS machine's profile: metrics only
		// move toward faster / fewer-allocs / fewer-bytes, an M1 run never
		// tightens an M3 timing bar, and -force replaces only this profile. The
		// six known-unstable b.N=1 suite variants remain observational only,
		// matching seed-baseline policy.
		current = filterUnstableBenchmarks(current)
		key := perfdata.MachineKey(current.Machine)
		existing, err := readBaseline(baselinePath)
		if err != nil {
			if !os.IsNotExist(err) {
				die("read baseline (%s): %v", baselinePath, err)
			}
			fmt.Printf("  no existing baseline at %s — writing current (%s) as the initial bar.\n", baselinePath, key)
			existing = Baseline{Version: schemaVersion, Machines: map[string]MachineBaseline{}}
		}
		prof, ok := existing.Machines[key]
		switch {
		case force:
			fmt.Printf("  -force: writing current %s timing as the new bar, bypassing ratchet.\n", key)
			printDeterministicRejections(forceRebaseline(&existing, key, current, acceptDeterministic))
		case !ok:
			fmt.Printf("  new machine profile %s — seeding its baseline.\n", key)
			stampAll(&current)
			existing.Machines[key] = current
		default:
			merged, summary := ratchetMerge(prof, current)
			printRatchetSummary(summary)
			existing.Machines[key] = merged
		}
		if err := writeBaseline(baselinePath, existing); err != nil {
			die("write baseline: %v", err)
		}
		fmt.Printf("\nwrote baseline → %s (%d benchmarks for %s)\n", baselinePath, len(existing.Machines[key].Benchmarks), key)
	case "check":
		key := perfdata.MachineKey(current.Machine)
		baseline, err := readBaseline(baselinePath)
		if err != nil {
			die("read baseline (%s): %v\n  hint: run `bench-ratchet update` to seed it",
				baselinePath, err)
		}
		exit := 0
		// Machine-independent gate: allocs/bytes are deterministic, so they are
		// checked against the newest row any profile carries — catching an
		// allocation regression on any machine, even one with no timing bar.
		if compareDeterministic(machineIndependentBar(baseline), current, allocBudget) > 0 {
			exit = 1
		}
		// Timing gate: ns/op and ratio_to_anchor are CPU-dependent, so gate
		// them ONLY against this machine's own profile.
		if prof, ok := baseline.Machines[key]; ok {
			if e := compareAndReport(prof, current, budget, format, jobs); e != 0 {
				exit = e
			}
		} else {
			fmt.Printf("note: no timing baseline for machine profile %q (have: %s) — gated deterministic metrics only; run `bench-ratchet update` here to seed timing.\n",
				key, strings.Join(profileKeys(baseline), ", "))
		}
		if exit != 0 {
			os.Exit(exit)
		}
	}
}

// forceRebaseline replaces this machine's TIMING numbers with the accepted
// ones, stamped with this run's commit. Entries the run did not measure are
// retained: a fast-gate rebaseline must not erase the full-profile benchmark
// history.
//
// Timing is where -force belongs. ns/op and ratio_to_anchor are properties of
// the host, so a machine may legitimately re-declare its own; allocs/op and
// bytes/op are properties of the code at a commit, and every profile is gated
// against them, so a local recapture that allocates more is a regression on
// every machine rather than a number this one gets to reset. Such values are
// kept with their provenance and returned as rejections for the caller to
// report; acceptDeterministic (-accept-deterministic) is the deliberate
// override for a regression that has been justified on its own terms. An
// improvement needs no override — it ratchets, as anywhere else.
//
// It writes only this profile. Accepted deterministic metrics reach the gate by
// being the newest measurement of them, which machineIndependentBar selects on
// its own — so no other profile needs to be told. Copying them into the other
// profiles would record one machine's local capture as every other tier's
// stored floor under this run's commit, which is both untrue of those tiers and
// outside the window discipline their numbers are otherwise held to.
func forceRebaseline(existing *Baseline, key string, current MachineBaseline, acceptDeterministic bool) []deterministicRejection {
	stampAll(&current)
	var rejected []deterministicRejection
	// The bar every profile is gated against, resolved BEFORE this write. A
	// value can be an improvement over THIS machine's stale row and still be a
	// regression against the newest row any profile carries; since selection
	// is by newest provenance, adopting and stamping it would make the worse
	// value the bar and the regression would stop being reported. So a forced
	// timing update is gated on both: the local row (below) and this.
	globalBar := machineIndependentBar(*existing)
	if previous, ok := existing.Machines[key]; ok {
		for name, entry := range previous.Benchmarks {
			cur, measured := current.Benchmarks[name]
			if !measured {
				current.Benchmarks[name] = entry
				continue
			}
			if acceptDeterministic {
				continue
			}
			// A stored value's date can be implicit in the profile it sat in,
			// and this write re-stamps the profile, so resolve it now or it is
			// gone. Each metric keeps or adopts on its own, so each keeps or
			// adopts its own date with it. Only a metric measured WORSE keeps
			// the stored value and its date; one measured equal or better
			// carries this run's stamp from stampAll, the same confirmation
			// rule ratchetMerge applies.
			keptAllocsSHA, keptAllocsAt := allocsProvenance(previous, entry)
			keptBytesSHA, keptBytesAt := bytesProvenance(previous, entry)
			bar, barred := globalBar[name]
			// A metric better than this machine's stale row can still be worse
			// than the bar every profile is gated against. Adopting it would
			// stamp it as the newest provenance and RAISE that bar, so the
			// regression it represents would stop being reported. Either
			// violation keeps the stored value and its date; the rejection
			// names whichever bar was actually exceeded.
			overGlobalAllocs := barred && bar.AllocsPerOp > 0 && cur.AllocsPerOp > bar.AllocsPerOp
			overGlobalBytes := barred && bar.BytesPerOp > 0 && cur.BytesPerOp > bar.BytesPerOp
			if cur.AllocsPerOp > entry.AllocsPerOp {
				rejected = append(rejected, deterministicRejection{
					Name: name, Metric: "allocs/op",
					Kept: entry.AllocsPerOp, Measured: cur.AllocsPerOp,
					SinceSHA: keptAllocsSHA,
				})
				cur.AllocsPerOp = entry.AllocsPerOp
				cur.AllocsSinceSHA, cur.AllocsSinceAt = keptAllocsSHA, keptAllocsAt
			} else if overGlobalAllocs {
				rejected = append(rejected, deterministicRejection{
					Name: name, Metric: "allocs/op",
					Kept: bar.AllocsPerOp, Measured: cur.AllocsPerOp,
					SinceSHA: bar.AllocsSinceSHA,
				})
				cur.AllocsPerOp = entry.AllocsPerOp
				cur.AllocsSinceSHA, cur.AllocsSinceAt = keptAllocsSHA, keptAllocsAt
			}
			if cur.BytesPerOp > entry.BytesPerOp {
				rejected = append(rejected, deterministicRejection{
					Name: name, Metric: "bytes/op",
					Kept: entry.BytesPerOp, Measured: cur.BytesPerOp,
					SinceSHA: keptBytesSHA,
				})
				cur.BytesPerOp = entry.BytesPerOp
				cur.BytesSinceSHA, cur.BytesSinceAt = keptBytesSHA, keptBytesAt
			} else if overGlobalBytes {
				rejected = append(rejected, deterministicRejection{
					Name: name, Metric: "bytes/op",
					Kept: bar.BytesPerOp, Measured: cur.BytesPerOp,
					SinceSHA: bar.BytesSinceSHA,
				})
				cur.BytesPerOp = entry.BytesPerOp
				cur.BytesSinceSHA, cur.BytesSinceAt = keptBytesSHA, keptBytesAt
			}
			current.Benchmarks[name] = cur
		}
	}
	if !acceptDeterministic {
		// A benchmark this machine has no prior row for is never visited by
		// the loop above, so stampAll would publish it as the newest
		// provenance unchecked. There is no local value to fall back to here,
		// so a metric over the bar keeps the bar's own value and date.
		previous := existing.Machines[key]
		for name, cur := range current.Benchmarks {
			if _, hadLocal := previous.Benchmarks[name]; hadLocal {
				continue
			}
			bar, ok := globalBar[name]
			if !ok {
				continue
			}
			if bar.AllocsPerOp > 0 && cur.AllocsPerOp > bar.AllocsPerOp {
				rejected = append(rejected, deterministicRejection{
					Name: name, Metric: "allocs/op",
					Kept: bar.AllocsPerOp, Measured: cur.AllocsPerOp,
					SinceSHA: bar.AllocsSinceSHA,
				})
				cur.AllocsPerOp = bar.AllocsPerOp
				cur.AllocsSinceSHA, cur.AllocsSinceAt = bar.AllocsSinceSHA, bar.AllocsSinceAt
			}
			if bar.BytesPerOp > 0 && cur.BytesPerOp > bar.BytesPerOp {
				rejected = append(rejected, deterministicRejection{
					Name: name, Metric: "bytes/op",
					Kept: bar.BytesPerOp, Measured: cur.BytesPerOp,
					SinceSHA: bar.BytesSinceSHA,
				})
				cur.BytesPerOp = bar.BytesPerOp
				cur.BytesSinceSHA, cur.BytesSinceAt = bar.BytesSinceSHA, bar.BytesSinceAt
			}
			current.Benchmarks[name] = cur
		}
	}
	existing.Machines[key] = current
	sort.Slice(rejected, func(i, j int) bool {
		if rejected[i].Name != rejected[j].Name {
			return rejected[i].Name < rejected[j].Name
		}
		return rejected[i].Metric < rejected[j].Metric
	})
	return rejected
}

// printDeterministicRejections reports the allocs/bytes a -force run measured
// worse than the stored bar. They are named in full because a forced timing
// rebaseline is precisely when an allocation regression would otherwise be
// written to disk unannounced.
func printDeterministicRejections(rejected []deterministicRejection) {
	if len(rejected) == 0 {
		return
	}
	fmt.Printf("\n  NOT ACCEPTED (deterministic regression; stored bar kept — re-run with -accept-deterministic to record it):\n")
	for _, r := range rejected {
		fmt.Printf("    ! %-60s %-9s kept %d (since %s), measured %d\n",
			short(r.Name, 60), r.Metric, r.Kept, shortSHA(r.SinceSHA), r.Measured)
	}
}

// deterministicRejection is one allocs/bytes value a -force run measured worse
// than the stored bar and therefore did not write.
type deterministicRejection struct {
	Name     string
	Metric   string
	Kept     int64
	Measured int64
	SinceSHA string
}

// RatchetSummary describes what ratchetMerge changed. Each named bench
// falls into one of these buckets per metric. Each entry remembers the
// post-merge ns_per_op (the new bar's wall-clock per outer iteration)
// so the printed summary can include it as a derived "wall" column.
type RatchetSummary struct {
	Tightened []SummaryEntry // at least one metric moved toward "better"
	Pinned    []SummaryEntry // current was worse on at least one metric; baseline kept
	NewBench  []SummaryEntry // not in baseline; adopted as-is
	Missing   []SummaryEntry // in baseline but not in current; kept (rename guard)
}

// SummaryEntry is one line of the ratchet summary report.
type SummaryEntry struct {
	Name    string
	NSPerOp float64
}

// ratchetMerge produces a baseline whose per-benchmark metrics are the
// MIN of existing and current. Top-level fields (machine, anchor,
// captured_at, sha) are taken from current — those describe the run
// that produced this file, not the historical bar.
//
// Per-benchmark provenance (BestSinceSHA / BestSinceAt) tracks WHICH
// commit set the current bar for each benchmark:
//
//   - new benchmark (not in existing)        → stamp = current run
//   - tightened (any metric improved)        → stamp = current run
//   - all metrics ≥ baseline (no improvement) → stamp = unchanged
//   - missing from current                   → stamp = unchanged (entry kept)
//
// Returns a summary so the caller can print what moved.
func ratchetMerge(existing, current MachineBaseline) (MachineBaseline, RatchetSummary) {
	out := current // machine, anchor, captured_at, version, sha — all current
	out.Benchmarks = make(map[string]BenchmarkEntry, len(current.Benchmarks))
	var summary RatchetSummary

	for name, cur := range current.Benchmarks {
		base, ok := existing.Benchmarks[name]
		if !ok {
			cur.BestSinceSHA = current.CapturedAtSHA
			cur.BestSinceAt = current.CapturedAt
			cur.AllocsSinceSHA, cur.AllocsSinceAt = current.CapturedAtSHA, current.CapturedAt
			cur.BytesSinceSHA, cur.BytesSinceAt = current.CapturedAtSHA, current.CapturedAt
			out.Benchmarks[name] = cur
			summary.NewBench = append(summary.NewBench, SummaryEntry{Name: name, NSPerOp: cur.NSPerOp})
			continue
		}
		merged := BenchmarkEntry{
			NSPerOp:       minF(cur.NSPerOp, base.NSPerOp),
			AllocsPerOp:   minI(cur.AllocsPerOp, base.AllocsPerOp),
			BytesPerOp:    minI(cur.BytesPerOp, base.BytesPerOp),
			RatioToAnchor: minF(cur.RatioToAnchor, base.RatioToAnchor),
		}
		// Each deterministic metric carries its own stamp, moved by any run that
		// CONFIRMS that metric — measures it equal to or better than the stored
		// value — regardless of whether the value itself changed. A run that
		// only remeasures the same allocs/bytes is still current evidence that
		// this code state holds that floor, and the gate ranks rows by newest
		// evidence, not by whichever run last changed the number. Only a run
		// that measures a metric WORSE leaves that metric's value and stamp
		// alone — the ratchet only tightens. Sharing one stamp across both
		// metrics would date a value this run never produced — the timing stamp
		// dates a run that only got faster, and a pair stamp dates a kept metric
		// to the run that moved the other one — so the two are judged
		// independently against the run that actually measured them (cur), not
		// against the merged (already-minimized) value.
		if cur.AllocsPerOp <= base.AllocsPerOp {
			merged.AllocsSinceSHA, merged.AllocsSinceAt = current.CapturedAtSHA, current.CapturedAt
		} else {
			merged.AllocsSinceSHA, merged.AllocsSinceAt = base.AllocsSinceSHA, base.AllocsSinceAt
		}
		if cur.BytesPerOp <= base.BytesPerOp {
			merged.BytesSinceSHA, merged.BytesSinceAt = current.CapturedAtSHA, current.CapturedAt
		} else {
			merged.BytesSinceSHA, merged.BytesSinceAt = base.BytesSinceSHA, base.BytesSinceAt
		}
		tightened := merged.RatioToAnchor < base.RatioToAnchor ||
			merged.AllocsPerOp < base.AllocsPerOp ||
			merged.BytesPerOp < base.BytesPerOp
		regressedOnSome := cur.RatioToAnchor > base.RatioToAnchor ||
			cur.AllocsPerOp > base.AllocsPerOp ||
			cur.BytesPerOp > base.BytesPerOp
		if tightened {
			merged.BestSinceSHA = current.CapturedAtSHA
			merged.BestSinceAt = current.CapturedAt
			merged.Samples = cur.Samples
			summary.Tightened = append(summary.Tightened, SummaryEntry{Name: name, NSPerOp: merged.NSPerOp})
		} else {
			merged.BestSinceSHA = base.BestSinceSHA
			merged.BestSinceAt = base.BestSinceAt
			merged.Samples = base.Samples
		}
		out.Benchmarks[name] = merged
		if regressedOnSome {
			summary.Pinned = append(summary.Pinned, SummaryEntry{Name: name, NSPerOp: merged.NSPerOp})
		}
	}

	// Baseline entries not in current — keep them, including their
	// provenance. A removed/renamed benchmark shouldn't release the
	// bar; use -force to drop intentionally.
	for name, base := range existing.Benchmarks {
		if _, ok := out.Benchmarks[name]; !ok {
			out.Benchmarks[name] = base
			summary.Missing = append(summary.Missing, SummaryEntry{Name: name, NSPerOp: base.NSPerOp})
		}
	}
	sortByName := func(a []SummaryEntry) { sort.Slice(a, func(i, j int) bool { return a[i].Name < a[j].Name }) }
	sortByName(summary.Tightened)
	sortByName(summary.Pinned)
	sortByName(summary.NewBench)
	sortByName(summary.Missing)
	return out, summary
}

func printRatchetSummary(s RatchetSummary) {
	fmt.Println()
	fmt.Printf("ratchet: %d tightened, %d would-have-regressed-but-pinned, %d new, %d missing-and-kept\n",
		len(s.Tightened), len(s.Pinned), len(s.NewBench), len(s.Missing))
	printGroup := func(prefix, header string, entries []SummaryEntry) {
		if len(entries) == 0 {
			return
		}
		fmt.Println("  " + header)
		for _, e := range entries {
			fmt.Printf("    %s %-80s  %10s\n", prefix, short(e.Name, 80), formatWall(e.NSPerOp))
		}
	}
	printGroup("+", "TIGHTENED (new bar adopted):", s.Tightened)
	printGroup("!", "PINNED (current worse on some metric; baseline kept — use check to see drift):", s.Pinned)
	printGroup("*", "NEW (adopted, no prior bar):", s.NewBench)
	printGroup("-", "MISSING (kept from baseline; use -force to drop if intentional):", s.Missing)
}

func minF(a, b float64) float64 {
	if a < b {
		return a
	}
	return b
}
func minI(a, b int64) int64 {
	if a < b {
		return a
	}
	return b
}

// stampAll fills in per-entry provenance from the baseline's top-level
// commit/time. Used for initial writes and -force writes where every
// entry is being "newly set" rather than ratcheted.
func stampAll(b *MachineBaseline) {
	for name, e := range b.Benchmarks {
		e.BestSinceSHA = b.CapturedAtSHA
		e.BestSinceAt = b.CapturedAt
		e.AllocsSinceSHA, e.AllocsSinceAt = b.CapturedAtSHA, b.CapturedAt
		e.BytesSinceSHA, e.BytesSinceAt = b.CapturedAtSHA, b.CapturedAt
		b.Benchmarks[name] = e
	}
}

func defaultRunPath() string {
	ts := time.Now().UTC().Format("20060102T150405Z")
	sha := gitShortSHA()
	if sha == "" {
		sha = "nosha"
	}
	return filepath.Join(defaultRunsDir, fmt.Sprintf("%s-%s.jsonl", sha, ts))
}

// mostRecentRun returns the most recently-modified .jsonl under
// defaultRunsDir, or an error if none exist.
func mostRecentRun() (string, error) {
	ents, err := os.ReadDir(defaultRunsDir)
	if err != nil {
		return "", err
	}
	var best string
	var bestTime time.Time
	for _, e := range ents {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".jsonl") {
			continue
		}
		info, err := e.Info()
		if err != nil {
			continue
		}
		if info.ModTime().After(bestTime) {
			best = filepath.Join(defaultRunsDir, e.Name())
			bestTime = info.ModTime()
		}
	}
	if best == "" {
		return "", fmt.Errorf("no .jsonl files in %s", defaultRunsDir)
	}
	return best, nil
}

func compileFilter(pattern string) (*regexp.Regexp, error) {
	if pattern == "" {
		return regexp.MustCompile(`^Benchmark`), nil
	}
	return regexp.Compile(pattern)
}

// captureToFile invokes `go test -bench=<filter> -run=^$ -benchmem` for
// each package, streams each parsed benchmark line as a JSON record to
// outPath as it arrives. The .jsonl file is appended to incrementally
// and fsync'd per line so a hang or crash later in the sweep doesn't
// lose earlier results. Per-package -timeout caps any one benchmark
// from blocking the whole sweep forever.
//
// Non-zero exit from `go test` (panic, timeout, build failure) is
// surfaced as a warning but doesn't abort the sweep — we move on to
// the next package and whatever did emit lines is preserved.
// captureJob is one `go test -bench` invocation: a package under a specific
// build-tag set and benchmark filter, with an optional variant label folded
// into the recorded benchmark names so the same benchmark under two VM tags
// produces two distinct baseline entries.
type captureJob struct {
	pkg     string
	tags    string
	filter  *regexp.Regexp
	variant string
	// count overrides the CLI -count for this job. 0 means "use the
	// CLI/default count". Slow whole-corpus jobs (the Clojure test suite)
	// pin this to 1 so they don't run a multi-minute pass three times.
	count int
	// env is extra KEY=VALUE entries appended to the `go test` environment for
	// this job, e.g. "LG_SUITE_IR=1" to select an IR-compile suite variant.
	env []string
}

// effectiveCount returns the per-job count override when set, else def.
func (j captureJob) effectiveCount(def int) int {
	if j.count > 0 {
		return j.count
	}
	return def
}

// buildJobs decides what gets benchmarked:
//
//   - manual (-packages or -filter given): honor them verbatim across the
//     selected packages under -tags. Power-user escape hatch.
//   - -full: the broad profile used for timeline snapshots: pkg/vm
//     micro-benches under -tags, plus the suite and IR compile benchmark
//     under both bytecode and gogen_ir variants. Slow; for deep-dives and
//     scheduled/mainline profiling, not the PR gate.
//   - default: the fast gate — the calibration anchor plus the end-to-end jank
//     suite measured under BOTH VM variants (bytecode and gogen_ir-lowered),
//     which is the only thing the ratchet needs to catch a real regression.
//
// profile is a named, hardcoded benchmark selection plus its tuning defaults.
// It gives CI a stable name instead of an ad-hoc -filter per run, and a place
// to re-tier which benchmarks run on the PR gate vs the timeline without
// inventing a regexp per invocation. count/benchtime/budget of 0/"" fall back
// to the CLI defaults.
type profile struct {
	count     int
	benchtime string
	budget    float64
	jobs      func(tags string) ([]captureJob, error)
}

// prFastFilter selects the stable VM micro-benchmark families for the PR gate,
// at family granularity — no '/', so go test's segment matching stays simple
// and the whole set is one pkg/vm job. It includes the anchor so normalization
// works from that one job. It excludes StackOps, IsTruthy and ConsCreation,
// which measured under a nanosecond when the profile was added. It also
// excludes *Parallel variants, whose runner jitter swamps any real signal.
const prFastFilter = `^Benchmark(RatchetAnchor|FrameDispatch|FrameAlloc|FuncInvoke|MultiArity|VariadicInvoke|StructToRecord|RecordToStructFastPath|RecordToStructSlowPath|VarDerefRoot|VarDerefBound|MapAssoc|SeqIteration|VectorConj|VectorCreation)$`

var profiles = map[string]profile{
	"pr-fast": {
		// Sized for fast PR feedback, not absolute precision: ~53 cases ×
		// count 3 × 500ms keeps a two-pass A/B well under the old full-fleet
		// runtime, and the 12% budget sits above the residual sub-µs jitter.
		count:     4,
		benchtime: "500ms",
		budget:    0.12,
		jobs: func(tags string) ([]captureJob, error) {
			re, err := regexp.Compile(prFastFilter)
			if err != nil {
				return nil, err
			}
			return []captureJob{{pkg: anchorPackage, tags: tags, filter: re}}, nil
		},
	},
}

func profileNames() string {
	ns := make([]string, 0, len(profiles))
	for n := range profiles {
		ns = append(ns, n)
	}
	sort.Strings(ns)
	return strings.Join(ns, ", ")
}

func buildJobs(packages, tags string, full, manual bool, filterRE *regexp.Regexp) ([]captureJob, string, error) {
	switch {
	case manual:
		pkgList := strings.Fields(packages)
		if len(pkgList) == 0 {
			pkgList = append(pkgList, defaultPackages...)
		}
		var jobs []captureJob
		for _, p := range pkgList {
			jobs = append(jobs, captureJob{pkg: p, tags: tags, filter: filterRE})
		}
		return jobs, "manual scope", nil
	case full:
		suiteRE, err := regexp.Compile(suiteFilter)
		if err != nil {
			return nil, "", fmt.Errorf("suite filter: %w", err)
		}
		suiteTotalRE, err := regexp.Compile(suiteTotalFilter)
		if err != nil {
			return nil, "", fmt.Errorf("suite total filter: %w", err)
		}
		irCompileRE, err := regexp.Compile(irCompileFilter)
		if err != nil {
			return nil, "", fmt.Errorf("ir-compile filter: %w", err)
		}
		initRE, err := regexp.Compile(initFilter)
		if err != nil {
			return nil, "", fmt.Errorf("init filter: %w", err)
		}
		// The short jobs run before the suite, as in the fast gate, but the
		// anchor here is timed somewhere inside the whole vm fleet, so they
		// are not next to it. Only the fast gate guarantees that.
		jobs := []captureJob{
			{pkg: anchorPackage, tags: tags, filter: filterRE},
			{pkg: irCompilePackage, tags: "", filter: irCompileRE, variant: "bytecode"},
			{pkg: irCompilePackage, tags: "gogen_ir", filter: irCompileRE, variant: "gogen_ir"},
			{pkg: initPackage, tags: "", filter: initRE, variant: "bytecode"},
			{pkg: suitePackage, tags: "", filter: suiteRE, variant: "bytecode", count: 4},
			{pkg: suitePackage, tags: "", filter: suiteRE, variant: "ir_bytecode", count: 4, env: []string{"LG_SUITE_IR=1"}},
			{pkg: suitePackage, tags: "gogen_ir", filter: suiteRE, variant: "aot_native", count: 4, env: []string{"LG_SUITE_IR=1"}},
			{pkg: suitePackage, tags: "", filter: suiteTotalRE, variant: "total_bytecode", count: 4},
			{pkg: suitePackage, tags: "", filter: suiteTotalRE, variant: "total_ir_bytecode", count: 4, env: []string{"LG_SUITE_IR=1"}},
			{pkg: suitePackage, tags: "gogen_ir", filter: suiteTotalRE, variant: "total_aot_native", count: 4, env: []string{"LG_SUITE_IR=1"}},
		}
		return jobs, "full profile (vm fleet + ir-compile ×2 + startup-init + jank exec ×3 + jank total ×3)", nil
	default:
		anchorRE, err := regexp.Compile(anchorFilter)
		if err != nil {
			return nil, "", fmt.Errorf("anchor filter: %w", err)
		}
		suiteRE, err := regexp.Compile(suiteFilter)
		if err != nil {
			return nil, "", fmt.Errorf("suite filter: %w", err)
		}
		suiteTotalRE, err := regexp.Compile(suiteTotalFilter)
		if err != nil {
			return nil, "", fmt.Errorf("suite total filter: %w", err)
		}
		irCompileRE, err := regexp.Compile(irCompileFilter)
		if err != nil {
			return nil, "", fmt.Errorf("ir-compile filter: %w", err)
		}
		initRE, err := regexp.Compile(initFilter)
		if err != nil {
			return nil, "", fmt.Errorf("init filter: %w", err)
		}
		// The short jobs run right after the anchor and before the suite: the
		// anchor only normalizes jobs timed in its thermal state, and a fanless
		// laptop slows down over the suite's ~40 s.
		jobs := []captureJob{
			{pkg: anchorPackage, tags: "", filter: anchorRE},
			{pkg: irCompilePackage, tags: "", filter: irCompileRE, variant: "bytecode"},
			{pkg: irCompilePackage, tags: "gogen_ir", filter: irCompileRE, variant: "gogen_ir"},
			{pkg: initPackage, tags: "", filter: initRE, variant: "bytecode"},
			{pkg: suitePackage, tags: "", filter: suiteRE, variant: "bytecode", count: 4},
			{pkg: suitePackage, tags: "", filter: suiteRE, variant: "ir_bytecode", count: 4, env: []string{"LG_SUITE_IR=1"}},
			{pkg: suitePackage, tags: "gogen_ir", filter: suiteRE, variant: "aot_native", count: 4, env: []string{"LG_SUITE_IR=1"}},
			{pkg: suitePackage, tags: "", filter: suiteTotalRE, variant: "total_bytecode", count: 4},
			{pkg: suitePackage, tags: "", filter: suiteTotalRE, variant: "total_ir_bytecode", count: 4, env: []string{"LG_SUITE_IR=1"}},
			{pkg: suitePackage, tags: "gogen_ir", filter: suiteTotalRE, variant: "total_aot_native", count: 4, env: []string{"LG_SUITE_IR=1"}},
		}
		return jobs, "fast gate (anchor + ir-compile ×2 + startup-init + jank exec ×3 + jank total ×3)", nil
	}
}

func captureJobs(jobs []captureJob, count int, benchtime, timeout, outPath string) error {
	out, err := os.OpenFile(outPath, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o644)
	if err != nil {
		return fmt.Errorf("open %s: %w", outPath, err)
	}
	defer out.Close()
	enc := json.NewEncoder(out)

	for i, j := range jobs {
		label := j.pkg
		if j.variant != "" {
			label += " [" + j.variant + "]"
		}
		if j.tags != "" {
			label += " -tags " + j.tags
		}
		jobCount := j.effectiveCount(count)
		if jobCount != count {
			label += fmt.Sprintf(" (count=%d)", jobCount)
		}
		for _, e := range j.env {
			label += " " + e
		}
		fmt.Fprintf(os.Stderr, "  [%d/%d] %s ... ", i+1, len(jobs), label)
		n, err := captureOnePackage(j.pkg, jobCount, benchtime, timeout, j.tags, j.filter, j.variant, j.env, enc, out)
		if err != nil {
			fmt.Fprintf(os.Stderr, "warn: %v (%d records captured)\n", err, n)
			continue
		}
		fmt.Fprintf(os.Stderr, "%d records\n", n)
	}
	return nil
}

// captureOnePackage runs `go test -bench` on one package, reads its
// stdout incrementally via a pipe, parses each benchmark line, and
// writes a StreamRecord JSON line to enc/out per parsed line.
//
// Returns the number of records written. An error indicates the go
// test invocation itself failed (timeout, build error, missing
// package). Partial results before the failure are still flushed.
func captureOnePackage(pkg string, count int, benchtime, timeout, tags string, filter *regexp.Regexp, variant string, env []string, enc *json.Encoder, sync *os.File) (int, error) {
	args := []string{
		"test",
		"-run", "^$",
		"-bench", filter.String(),
		"-benchmem",
		"-count", strconv.Itoa(count),
		"-benchtime", benchtime,
		"-timeout", timeout,
	}
	if tags != "" {
		args = append(args, "-tags", tags)
	}
	if wasmExec != "" {
		args = append(args, "-exec", wasmExec)
	}
	args = append(args, pkg)
	cmd := exec.Command("go", args...)
	switch {
	case wasmExec != "":
		// A GOOS=js run needs a trimmed environment: the shim forwards the whole
		// env into the wasm sandbox via Node argv, overflowing Node's arg-length
		// limit when the parent env is large (CI, dev shells).
		cmd.Env = wasmTestEnv(env)
	case len(env) > 0:
		cmd.Env = append(os.Environ(), env...)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return 0, fmt.Errorf("stdout pipe: %w", err)
	}
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		return 0, fmt.Errorf("start: %w", err)
	}

	written := 0
	now := time.Now().UTC().Format(time.RFC3339)

	// benchfmt is the official Go-team parser for `go test -bench`
	// output (it's what benchstat uses internally). It tokenizes the
	// "ns/op", "B/op", "allocs/op" and any custom ReportMetric values
	// as a slice of (value, unit) pairs, sidestepping the regex
	// brittleness from having to know the column order — custom
	// metrics from b.ReportMetric land BETWEEN ns/op and B/op in
	// declaration order, which a hand-rolled regex can't anchor
	// against without listing every possible unit name.
	br := benchfmt.NewReader(stdout, pkg)
	for br.Scan() {
		rec, ok := br.Result().(*benchfmt.Result)
		if !ok {
			continue
		}
		// benchfmt strips the leading "Benchmark" from rec.Name.Full();
		// we re-prepend so the .jsonl + baseline see the standard form.
		// It also tags the result with a "-N" GOMAXPROCS suffix
		// (e.g. "RatchetAnchor-8"); strip via trimGoMaxProcsSuffix.
		name := "Benchmark" + trimGoMaxProcsSuffix(string(rec.Name.Full()))
		// Aligned keying: every measured benchmark carries its representation
		// label (bytecode / ir_bytecode / gogen_ir / aot_native) so each entry
		// self-describes the VM build it ran under and pairing is unambiguous.
		// bytecode is NOT special-cased. The anchor is the sole exception — it
		// is representation-independent and recorded variant-free so findAnchor
		// matches it (callers pass variant "" for the anchor job).
		if variant != "" {
			name = name + " [" + variant + "]"
		}

		// benchfmt canonicalizes time units to "sec/op" so values are
		// comparable across benchmarks that emit "ns/op" vs "ms/op".
		// We store ns/op in the StreamRecord schema, so multiply back.
		stream := StreamRecord{
			Package:    pkg,
			Name:       name,
			Iterations: int64(rec.Iters),
			CapturedAt: now,
		}
		for _, v := range rec.Values {
			switch v.Unit {
			case "sec/op", "ns/op":
				if v.Unit == "sec/op" {
					stream.NSPerOp = v.Value * 1e9
				} else {
					stream.NSPerOp = v.Value
				}
			case "B/op":
				stream.BytesPerOp = int64(v.Value)
			case "allocs/op":
				stream.AllocsPerOp = int64(v.Value)
			}
		}
		if err := enc.Encode(stream); err != nil {
			return written, fmt.Errorf("encode: %w", err)
		}
		_ = sync.Sync() // make sure it survives a crash mid-sweep
		written++
	}
	if err := br.Err(); err != nil {
		_ = cmd.Wait()
		return written, fmt.Errorf("benchfmt scan: %w", err)
	}
	if err := cmd.Wait(); err != nil {
		return written, fmt.Errorf("go test: %w", err)
	}
	return written, nil
}

// reduceSamples collapses chronological per-rep measurements into one
// robust value, hyperfine-style: with more than one rep, the FIRST is
// discarded as warmup (cold caches, first-touch var resolution, and
// CPU clock ramp make it the systematically slowest — the suite bench
// visibly climbs across in-process reps), and the median of the rest
// is taken. Median, not mean: a single contention spike or GC pause
// skews an average straight into the stored baseline, which is how a
// concurrently-running pass once manufactured six phantom regressions.
//
// Exactly three reps take the plain median of all three: the median
// already rejects the systematically-slow cold rep, whereas discarding
// it first would leave two samples and force a mean — the estimator
// this function exists to avoid. This keeps -count 3 callers (the
// perf-timeline ubuntu leg, whose measured budget can't fit count 4,
// see #573) on a true median. With one rep (legacy captures, -count 1)
// the value passes through.
func reduceSamples(vals []float64) float64 {
	if len(vals) == 0 {
		return 0
	}
	// n==2 still discards the cold rep (a single warm sample beats a mean
	// that averages the cold rep in).
	if len(vals) > 3 || len(vals) == 2 {
		vals = vals[1:]
	}
	s := append([]float64(nil), vals...)
	sort.Float64s(s)
	if n := len(s); n%2 == 1 {
		return s[n/2]
	} else {
		return (s[n/2-1] + s[n/2]) / 2
	}
}

// aggregateFromFile reads a .jsonl of StreamRecord lines and returns
// a Baseline computed from them. Same-named records (multiple -count
// repetitions, in capture order) reduce via reduceSamples: median, with
// the first rep discarded as warmup when enough reps allow it.
func aggregateFromFile(path string) (MachineBaseline, error) {
	f, err := os.Open(path)
	if err != nil {
		return MachineBaseline{}, fmt.Errorf("open %s: %w", path, err)
	}
	defer f.Close()

	type accum struct {
		pkg               string
		name              string
		ns, bytes, allocs []float64
		iters             int64
		samples           []BenchmarkSample
	}
	byName := map[string]*accum{}
	dec := json.NewDecoder(f)
	for dec.More() {
		var rec StreamRecord
		if err := dec.Decode(&rec); err != nil {
			return MachineBaseline{}, fmt.Errorf("decode: %w", err)
		}
		key := rec.Package + "." + rec.Name
		a := byName[key]
		if a == nil {
			a = &accum{pkg: rec.Package, name: rec.Name}
			byName[key] = a
		}
		a.ns = append(a.ns, rec.NSPerOp)
		a.bytes = append(a.bytes, float64(rec.BytesPerOp))
		a.allocs = append(a.allocs, float64(rec.AllocsPerOp))
		if rec.Iterations > a.iters {
			a.iters = rec.Iterations
		}
		a.samples = append(a.samples, rec.Sample())
	}

	var results []Result
	for _, a := range byName {
		results = append(results, Result{
			Package:     a.pkg,
			Name:        a.name,
			Iterations:  a.iters,
			NSPerOp:     reduceSamples(a.ns),
			BytesPerOp:  int64(reduceSamples(a.bytes)),
			AllocsPerOp: int64(reduceSamples(a.allocs)),
			Samples:     append([]BenchmarkSample(nil), a.samples...),
		})
	}
	sort.Slice(results, func(i, j int) bool { return results[i].FullName() < results[j].FullName() })

	anchor, ok := findAnchor(results)
	if !ok {
		return MachineBaseline{}, fmt.Errorf("anchor benchmark %q not found in %s", anchorName, path)
	}
	if anchor.NSPerOp <= 0 {
		return MachineBaseline{}, fmt.Errorf("anchor ns/op is %.3f — divide-by-zero protection", anchor.NSPerOp)
	}
	return buildCurrentBaseline(results, anchor), nil
}

func findAnchor(results []Result) (Result, bool) {
	for _, r := range results {
		if r.Name == anchorName {
			return r, true
		}
	}
	return Result{}, false
}

func buildCurrentBaseline(results []Result, anchor Result) MachineBaseline {
	m := detectMachine()
	bm := map[string]BenchmarkEntry{}
	for _, r := range results {
		if r.Name == anchorName {
			continue
		}
		samples := append([]BenchmarkSample(nil), r.Samples...)
		for i := range samples {
			samples[i].RatioToAnchor = samples[i].NSPerOp / anchor.NSPerOp
		}
		bm[r.FullName()] = BenchmarkEntry{
			NSPerOp:       r.NSPerOp,
			AllocsPerOp:   r.AllocsPerOp,
			BytesPerOp:    r.BytesPerOp,
			RatioToAnchor: r.NSPerOp / anchor.NSPerOp,
			Samples:       samples,
		}
	}
	return MachineBaseline{
		CapturedAt:    time.Now().UTC().Format(time.RFC3339),
		CapturedAtSHA: gitShortSHA(),
		Machine:       m,
		Anchor: AnchorRecord{
			Name:       anchor.Name,
			Package:    anchor.Package,
			NSPerOp:    anchor.NSPerOp,
			Iterations: anchor.Iterations,
			Samples:    append([]BenchmarkSample(nil), anchor.Samples...),
		},
		Benchmarks: bm,
	}
}

// wasmExec is the go_js_wasm_exec shim path when running under -wasm, else "".
// A package var (not threaded) because capture and machine detection both need
// it and it is set once at startup.
var wasmExec string

// resolveWasmExec locates the go_js_wasm_exec shim in the active GOROOT. Go 1.21+
// ships it under lib/wasm; older toolchains under misc/wasm.
func resolveWasmExec() (string, error) {
	out, err := exec.Command("go", "env", "GOROOT").Output()
	if err != nil {
		return "", fmt.Errorf("go env GOROOT: %w", err)
	}
	goroot := strings.TrimSpace(string(out))
	for _, rel := range []string{"lib/wasm/go_js_wasm_exec", "misc/wasm/go_js_wasm_exec"} {
		p := filepath.Join(goroot, rel)
		if _, statErr := os.Stat(p); statErr == nil {
			return p, nil
		}
	}
	return "", fmt.Errorf("go_js_wasm_exec not found under %s (lib/wasm or misc/wasm)", goroot)
}

// wasmTestEnv builds a minimal environment for a GOOS=js `go test` run, keeping
// only what the toolchain and the Node shim need. See the call site for why the
// full environment cannot be forwarded.
func wasmTestEnv(extra []string) []string {
	e := []string{"GOOS=js", "GOARCH=wasm"}
	for _, k := range []string{"HOME", "PATH", "GOROOT", "GOCACHE", "GOMODCACHE", "GOPATH", "TMPDIR"} {
		if v, ok := os.LookupEnv(k); ok {
			e = append(e, k+"="+v)
		}
	}
	return append(e, extra...)
}

func detectMachine() Machine {
	osName, arch := runtime.GOOS, runtime.GOARCH
	if wasmExec != "" {
		// The bench binary is native (it shells `go test`), but the benchmarks
		// execute under js/wasm — report that, so wasm numbers key to their own
		// machine profile and never mix with the native baseline.
		osName, arch = "js", "wasm"
	}
	return Machine{
		OS:        osName,
		Arch:      arch,
		NumCPU:    runtime.NumCPU(),
		CPUModel:  detectCPUModel(),
		GoVersion: runtime.Version(),
	}
}

// detectCPUModel returns a human-readable CPU model string (e.g.
// "Apple M3", "Intel(R) Xeon(R) Platinum 8275CL CPU @ 3.00GHz") or
// "unknown" if probing fails. macOS uses sysctl; Linux reads
// /proc/cpuinfo; everything else returns the GOARCH.
func detectCPUModel() string {
	switch runtime.GOOS {
	case "darwin":
		if out, err := exec.Command("sysctl", "-n", "machdep.cpu.brand_string").Output(); err == nil {
			if s := strings.TrimSpace(string(out)); s != "" {
				return s
			}
		}
	case "linux":
		if body, err := os.ReadFile("/proc/cpuinfo"); err == nil {
			for _, line := range strings.Split(string(body), "\n") {
				if strings.HasPrefix(line, "model name") {
					if idx := strings.Index(line, ":"); idx >= 0 {
						return strings.TrimSpace(line[idx+1:])
					}
				}
			}
		}
	}
	return "unknown"
}

// machineKey returns a filesystem-safe token identifying the machine CLASS a
// snapshot belongs to. It slugifies perfdata.MachineKey (the exact
// "<arch>/<CPUModel>" key the timeline groups snapshots by), so the filename
// dimension is derived from — and stays in lockstep with — the content
// partition. Machines that share a GOARCH but differ in CPU (Apple M1 vs M2 —
// both arm64) therefore get DISTINCT filenames and never overwrite one
// another's snapshot on the perf-data branch. Arch is runtime.GOARCH (matching
// the snapshot content), not `uname -m`, so filename and content agree.
func machineKey() string {
	key := slugify(perfdata.MachineKey(detectMachine()))
	if key == "" {
		return "unknown"
	}
	return key
}

// slugify lowercases s and collapses each run of non-[a-z0-9] characters into a
// single '-', trimming leading/trailing dashes. Deterministic and stable for a
// given CPU model string.
func slugify(s string) string {
	var b strings.Builder
	prevDash := false
	for _, r := range strings.ToLower(s) {
		switch {
		case (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9'):
			b.WriteRune(r)
			prevDash = false
		default:
			if !prevDash {
				b.WriteByte('-')
				prevDash = true
			}
		}
	}
	return strings.Trim(b.String(), "-")
}

// gitShortSHA reports the commit whose tree these benchmarks measured, as the
// 12-character id recorded in a capture filename and in a profile's
// CapturedAtSHA — which is provenance: machineIndependentBar selects a bar by
// it, so a wrong value silently attributes a measurement to code that did not
// produce it.
//
// `git rev-parse HEAD` cannot answer that in a jj repository. jj keeps ONE git
// HEAD for the whole colocated repo, tracking whatever the default workspace
// last exported, so every `jj workspace` shares it no matter which commit the
// workspace is actually on. Observed here: a workspace sitting on main
// (6cdeb6d0) with a clean working copy reported efcd30925663 — a bookmarkless
// local commit that is not an ancestor of main@upstream and never will be. The
// failure is silent and the recorded SHA looks plausible, so it survives
// review; baselines on this machine carried an unreachable stamp for days.
//
// So ask jj for the commit this workspace is on, and fall back to git only
// when jj is absent or errors (a plain git checkout, or a jj version whose
// template syntax differs).
func gitShortSHA() string {
	if sha := jjWorkspaceSHA(); sha != "" {
		warnUnpublishedSHA(sha)
		return sha
	}
	out, err := exec.Command("git", "rev-parse", "--short=12", "HEAD").Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

// unpublishedWarned keeps the notice to one line per run; gitShortSHA is
// called for both the capture filename and the profile's CapturedAtSHA.
var unpublishedWarned sync.Once

// warnUnpublishedSHA says so when the recorded provenance names a commit that
// exists only in this repository. Writing such a baseline is legitimate — it
// is how a local experiment is measured — but a reviewer reading the stamp
// later cannot fetch it, so the run is not reproducible by anyone else until
// the commit is pushed. Saying it at capture time is the only moment the
// operator can still act on it.
func warnUnpublishedSHA(sha string) {
	if capturedSHAIsPublished(sha) {
		return
	}
	unpublishedWarned.Do(func() {
		fmt.Fprintf(os.Stderr,
			"bench-ratchet: warning: recording SHA %s, which is not reachable from any remote-tracking ref.\n"+
				"  The measured tree exists only in this repository, so a baseline stamped with it\n"+
				"  cannot be reproduced by anyone who has not fetched that commit. Push it, or pass\n"+
				"  -sha <published commit> if this run represents one.\n", sha)
	})
}

// jjWorkspaceSHA returns this jj workspace's commit as a git-resolvable
// 12-character sha, or "" when the directory is not in a jj repository.
//
// jj stores its commits in the git object store, so a jj commit id IS a git
// sha: `git cat-file -t` reports "commit" for it, and jj pins it with a
// refs/jj/keep/<sha> ref so it survives gc. The conversion this function
// performs is therefore not a translation between id spaces — it is choosing
// WHICH commit describes the measured tree, which is the part `git rev-parse
// HEAD` gets wrong.
//
// It resolves to a STABLE commit rather than to @ unconditionally. jj rewrites
// the working-copy commit on every snapshot, and for a clean checkout @ is an
// empty commit that exists only in this repo. When @ is empty the tree being
// measured IS the parent's tree, so the parent is both the truthful and the
// durable answer — typically a pushed commit such as main's tip, which anyone
// can check out with plain git. When @ is non-empty the working copy genuinely
// differs from every named commit, and @'s own id is the only thing that
// identifies what ran; see capturedSHAIsPublished for what that costs.
//
// The command deliberately snapshots (no --ignore-working-copy): emptiness has
// to be judged against the files the benchmark just read, not a stale snapshot.
func jjWorkspaceSHA() string {
	const tmpl = `if(empty, parents.map(|p| p.commit_id().short(12)).join(" "), commit_id.short(12))`
	out, err := exec.Command("jj", "log", "--no-graph", "-r", "@", "-T", tmpl).Output()
	if err != nil {
		return ""
	}
	// An empty @ with several parents is a merge; no single commit describes
	// that tree, so fall through to @ itself rather than picking one arbitrarily.
	fields := strings.Fields(string(out))
	if len(fields) != 1 {
		out, err = exec.Command("jj", "log", "--no-graph", "-r", "@", "-T", "commit_id.short(12)").Output()
		if err != nil {
			return ""
		}
		fields = strings.Fields(string(out))
	}
	if len(fields) != 1 {
		return ""
	}
	sha := fields[0]

	// Guarantee plain git can resolve what we are about to record. jj exports
	// to git lazily, so ask it to sync before concluding the object is absent.
	if !gitHasCommit(sha) {
		_ = exec.Command("jj", "git", "export").Run()
		if !gitHasCommit(sha) {
			return ""
		}
	}
	return sha
}

// gitDir returns the path to the git directory for this repository, or ""
// if it cannot be determined. Handles jj workspaces that may not have .git
// in their working directory.
func gitDir() string {
	// Try jj first: it knows the git directory even for secondary workspaces
	// that don't have .git in their working tree.
	out, err := exec.Command("jj", "git", "root").Output()
	if err == nil && len(out) > 0 {
		return strings.TrimSpace(string(out))
	}
	// Fall back to git: works for plain git checkouts, and is the user's
	// configuration if jj is not in use.
	out, err = exec.Command("git", "rev-parse", "--git-dir").Output()
	if err == nil && len(out) > 0 {
		return strings.TrimSpace(string(out))
	}
	return ""
}

// gitHasCommit reports whether git can resolve sha to a commit object in
// this repository's git directory.
func gitHasCommit(sha string) bool {
	gdir := gitDir()
	if gdir == "" {
		return false
	}
	return exec.Command("git", "--git-dir="+gdir, "cat-file", "-e", sha+"^{commit}").Run() == nil
}

// capturedSHAIsPublished reports whether sha is reachable from a
// remote-tracking ref, i.e. whether someone who cloned this repository could
// check the commit out.
//
// This is the difference between a sha that documents a measurement and one
// that merely labels it. jj keeps every local commit alive under
// refs/jj/keep/<sha>, which makes it resolvable HERE and is never pushed, so
// reachability from refs/remotes/* is the only honest test of whether a
// non-jj user could reproduce the run.
func capturedSHAIsPublished(sha string) bool {
	gdir := gitDir()
	if gdir == "" {
		return true
	}
	out, err := exec.Command("git", "--git-dir="+gdir, "for-each-ref", "--contains", sha,
		"--format=%(refname)", "refs/remotes/").Output()
	if err != nil {
		// An older git without --contains on for-each-ref cannot answer;
		// stay silent rather than warn on a false negative.
		return true
	}
	return len(strings.Fields(string(out))) > 0
}

func writeBaseline(path string, b Baseline) error {
	if dir := filepath.Dir(path); dir != "" {
		_ = os.MkdirAll(dir, 0o755)
	}
	body, err := json.MarshalIndent(b, "", "  ")
	if err != nil {
		return err
	}
	body = append(body, '\n')
	dir := filepath.Dir(path)
	if dir == "" {
		dir = "."
	}
	tmp, err := os.CreateTemp(dir, "."+filepath.Base(path)+".tmp-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)
	if _, err := tmp.Write(body); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Chmod(tmpName, 0o644); err != nil {
		return err
	}
	return os.Rename(tmpName, path)
}

func readBaseline(path string) (Baseline, error) {
	var b Baseline
	body, err := os.ReadFile(path)
	if err != nil {
		return b, err
	}
	var probe struct {
		Version int `json:"version"`
	}
	if err := json.Unmarshal(body, &probe); err != nil {
		return b, err
	}
	switch probe.Version {
	case schemaVersion:
		if err := json.Unmarshal(body, &b); err != nil {
			return b, err
		}
	case 1:
		// Migrate the single-machine v1 baseline into a one-profile v2,
		// keyed by the machine it was captured on.
		var v1 perfdata.LegacyBaselineV1
		if err := json.Unmarshal(body, &v1); err != nil {
			return b, fmt.Errorf("migrate v1 baseline: %w", err)
		}
		b = Baseline{
			Version:  schemaVersion,
			Machines: map[string]MachineBaseline{perfdata.MachineKey(v1.Machine): v1.ToMachineBaseline()},
		}
	default:
		return b, fmt.Errorf("baseline version %d, want %d or 1 (regenerate with `update`)", probe.Version, schemaVersion)
	}
	if b.Machines == nil {
		b.Machines = map[string]MachineBaseline{}
	}
	// Align legacy benchmark keys WITHIN each machine profile (older captures
	// recorded the bytecode run un-suffixed and the suite gogen_ir run as
	// "[gogen_ir]"; see legacyKeyAlias).
	for k, prof := range b.Machines {
		prof.Benchmarks = canonicalizeBenchmarks(prof.Benchmarks)
		b.Machines[k] = prof
	}
	return b, nil
}

// profileKeys returns the machine-profile keys present in a baseline, sorted,
// for diagnostics.
func profileKeys(b Baseline) []string {
	ks := make([]string, 0, len(b.Machines))
	for k := range b.Machines {
		ks = append(ks, k)
	}
	sort.Strings(ks)
	return ks
}

// Aligned keying: every measured benchmark is keyed
// "<package>.<Benchmark> [<representation>]", where representation is the VM
// build it ran under (bytecode / ir_bytecode / gogen_ir / aot_native). bytecode
// is NOT special-cased — it carries its label like every other variant, so each
// entry self-describes its representation and pairing is unambiguous. (The
// calibration anchor is the sole exception; it is representation-independent and
// recorded variant-free so findAnchor matches it.)
//
// legacyKeyAlias migrates keys from the older mixed convention onto the aligned
// form on read: the bytecode runs of InitFromLGB and ClojureTestSuite were once
// recorded un-suffixed. These are the SAME workload, just relabeled, so aliasing
// (and MIN-merging metrics) is safe. Explicit per-key, not string surgery, so it
// can't corrupt a still-valid key such as IRCompile [gogen_ir].
var legacyKeyAlias = map[string]string{
	"github.com/nooga/let-go/pkg/compiler.BenchmarkInitFromLGB": "github.com/nooga/let-go/pkg/compiler.BenchmarkInitFromLGB [bytecode]",
	"github.com/nooga/let-go/test.BenchmarkClojureTestSuite":    "github.com/nooga/let-go/test.BenchmarkClojureTestSuite [bytecode]",
}

// legacyKeyDrop lists obsolete keys removed on read. The suite's old "[gogen_ir]"
// entry measured the pre-native-dispatch run (the "bytecode-vs-bytecode
// tautology") — a DIFFERENT, lower-alloc workload than today's "[aot_native]"
// native run. Aliasing it onto [aot_native] would wrongly tighten the
// deterministic allocs/bytes bar to an unreachable value, so drop it instead.
var legacyKeyDrop = map[string]bool{
	"github.com/nooga/let-go/test.BenchmarkClojureTestSuite [gogen_ir]": true,
}

func aliasBenchKey(name string) string {
	if a, ok := legacyKeyAlias[name]; ok {
		return a
	}
	return name
}

// canonicalizeBenchmarks rewrites legacy keys onto the aligned form via
// legacyKeyAlias, drops obsolete keys (legacyKeyDrop), and MIN-merges metrics
// when an alias collides with an existing key (the one-time migration from a
// mixed-convention baseline).
func canonicalizeBenchmarks(bm map[string]BenchmarkEntry) map[string]BenchmarkEntry {
	if bm == nil {
		return bm
	}
	out := make(map[string]BenchmarkEntry, len(bm))
	for k, e := range bm {
		if legacyKeyDrop[k] {
			continue
		}
		ck := aliasBenchKey(k)
		if prev, ok := out[ck]; ok {
			prev.NSPerOp = minF(prev.NSPerOp, e.NSPerOp)
			prev.AllocsPerOp = minI(prev.AllocsPerOp, e.AllocsPerOp)
			prev.BytesPerOp = minI(prev.BytesPerOp, e.BytesPerOp)
			prev.RatioToAnchor = minF(prev.RatioToAnchor, e.RatioToAnchor)
			out[ck] = prev
		} else {
			out[ck] = e
		}
	}
	return out
}

// allocsProvenance and bytesProvenance return the commit identity and time one
// entry's allocs/op, respectively bytes/op, was measured at. Each metric is
// asked separately because the ratchet keeps each one's minimum separately: a
// stored pair can hold this run's allocs beside an older run's bytes, and no
// single date describes that.
//
// Three cases, per metric:
//
//  1. the metric's own since_* stamp when set — the run that recorded it.
//  2. otherwise, for an entry with no best_since_* either: the profile's
//     captured_at_sha / captured_at. No best_since means the entry has never
//     been ratcheted, so seed or capture wrote every one of its numbers in the
//     run the profile records, and that run IS their provenance.
//  3. otherwise UNKNOWN, which sorts oldest.
//
// Case 3 is the one best_since cannot answer: it moves whenever ANY metric of
// the entry improves, so on a ratcheted row it may date a timing win while the
// allocs/bytes were pinned from an older run. The profile's captured_at is no
// better there — it dates the run that wrote the file, not the run that set a
// bar the ratchet has carried forward.
func allocsProvenance(prof MachineBaseline, e BenchmarkEntry) (sha, at string) {
	if e.AllocsSinceSHA != "" || e.AllocsSinceAt != "" {
		return e.AllocsSinceSHA, e.AllocsSinceAt
	}
	return unratchetedProvenance(prof, e)
}

func bytesProvenance(prof MachineBaseline, e BenchmarkEntry) (sha, at string) {
	if e.BytesSinceSHA != "" || e.BytesSinceAt != "" {
		return e.BytesSinceSHA, e.BytesSinceAt
	}
	return unratchetedProvenance(prof, e)
}

func unratchetedProvenance(prof MachineBaseline, e BenchmarkEntry) (sha, at string) {
	if e.BestSinceSHA == "" && e.BestSinceAt == "" {
		return prof.CapturedAtSHA, prof.CapturedAt
	}
	return "", ""
}

// machineIndependentBar collapses every machine profile into one bar of the
// DETERMINISTIC metrics (allocs/op, bytes/op) per benchmark.
//
// allocs/op and bytes/op are a property of the CODE at a commit, not of the CPU
// — which is why they can be gated on any machine, including one with no timing
// profile. That same fact is why a minimum ACROSS profiles is the wrong
// reduction. Profiles are captured at whatever commit their machine last ran at,
// and a tier keeps its last numbers indefinitely once its runner stops
// reporting, so the profiles present at any moment describe several different
// code states. A minimum over them answers "the least anyone has ever measured",
// which is a fact about the fleet's history rather than about any one commit,
// and gates current code against whichever code state happened to allocate
// least.
//
// So the reference for each benchmark is the value with the NEWEST provenance
// among the profiles that carry it — the most recent commit anyone measured it
// at — with same-commit rows reduced to their minimum, so the bar still
// ratchets across repeated measurements of one code state. A value with no
// provenance at all sorts oldest: it is only the reference when nothing better
// exists.
//
// allocs/op and bytes/op are selected SEPARATELY, because they are dated
// separately. A profile can hold a freshly measured allocs figure beside a
// bytes figure the ratchet kept from an older run, and taking both from
// whichever row won on one of them would either discard the fresh measurement
// or adopt the stale one.
//
// Same-commit rows are recognised by the SHA, not the clock. Two machines run
// one commit at whatever times their queues allow, so equal timestamps neither
// identify a shared code state nor are needed to: rows that name the same
// commit are two measurements of one code state and reduce to their minimum,
// while rows from different commits are ranked even when their timestamps
// collide, because mixing them would describe code that never existed. A merged
// group is then ranked by its NEWEST member, since its claim on describing
// current code rests on its latest capture, not on whichever profile happened to
// be read first.
//
// Ranking is by the recorded timestamp, not by commit topology — a SHA alone
// cannot be ordered without the repository, and a baseline is read on machines
// that may not have the history. Every timestamp this tool writes is
// time.RFC3339 in UTC, so a string compare orders them; the SHA breaks a
// remaining timestamp tie so the choice does not depend on map order.
func machineIndependentBar(b Baseline) map[string]BenchmarkEntry {
	type metricBar struct {
		value    int64
		sha, at  string
		selected bool
	}
	// consider folds one measurement into the running selection for one metric.
	consider := func(cur metricBar, value int64, sha, at string) metricBar {
		cand := metricBar{value: value, sha: sha, at: at, selected: true}
		switch {
		case !cur.selected:
			return cand
		case cand.sha == cur.sha:
			cur.value = minI(cur.value, cand.value)
			if cand.at > cur.at {
				cur.at = cand.at
			}
			return cur
		case cand.at != cur.at:
			if cand.at > cur.at {
				return cand
			}
			return cur
		case cand.sha > cur.sha:
			return cand
		default:
			return cur
		}
	}
	allocs := map[string]metricBar{}
	bytes := map[string]metricBar{}
	names := map[string]bool{}
	for _, key := range profileKeys(b) {
		prof := b.Machines[key]
		for name, e := range prof.Benchmarks {
			names[name] = true
			aSHA, aAt := allocsProvenance(prof, e)
			bSHA, bAt := bytesProvenance(prof, e)
			allocs[name] = consider(allocs[name], e.AllocsPerOp, aSHA, aAt)
			bytes[name] = consider(bytes[name], e.BytesPerOp, bSHA, bAt)
		}
	}
	bar := make(map[string]BenchmarkEntry, len(names))
	for name := range names {
		a, by := allocs[name], bytes[name]
		bar[name] = BenchmarkEntry{
			AllocsPerOp:    a.value,
			AllocsSinceSHA: a.sha,
			AllocsSinceAt:  a.at,
			BytesPerOp:     by.value,
			BytesSinceSHA:  by.sha,
			BytesSinceAt:   by.at,
		}
	}
	return bar
}

// compareDeterministic gates the machine-independent allocs/op and bytes/op of
// current against the bar machineIndependentBar selected — the value measured
// at the newest commit that has each benchmark — with allocBudget tolerance.
// Prints any regressions and returns their count. Runs regardless of whether a
// timing profile exists for this machine.
func compareDeterministic(bar map[string]BenchmarkEntry, current MachineBaseline, budget float64) int {
	type reg struct {
		name, metric string
		base, cur    int64
		delta        float64
		sinceSHA     string
	}
	var regs []reg
	names := make([]string, 0, len(current.Benchmarks))
	for n := range current.Benchmarks {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		cur := current.Benchmarks[n]
		base, ok := bar[n]
		if !ok {
			continue
		}
		check := func(metric string, b, c int64, sinceSHA string) {
			if b <= 0 {
				return
			}
			if d := float64(c-b) / float64(b); d > budget {
				regs = append(regs, reg{n, metric, b, c, d, sinceSHA})
			}
		}
		check("allocs/op", base.AllocsPerOp, cur.AllocsPerOp, base.AllocsSinceSHA)
		check("bytes/op", base.BytesPerOp, cur.BytesPerOp, base.BytesSinceSHA)
	}
	if len(regs) == 0 {
		fmt.Printf("deterministic (allocs/bytes, machine-independent): OK — within %.0f%% of the newest measured row\n", budget*100)
		return 0
	}
	fmt.Printf("\ndeterministic regressions (machine-independent, > %.0f%% of the newest measured row):\n", budget*100)
	for _, r := range regs {
		fmt.Printf("  %-55s %-10s %d -> %d  (%+.1f%%)  since %s\n",
			short(r.name, 55), r.metric, r.base, r.cur, r.delta*100, shortSHA(r.sinceSHA))
	}
	return len(regs)
}

func printBaseline(b MachineBaseline) {
	body, _ := json.MarshalIndent(b, "", "  ")
	fmt.Println(string(body))
}

// compareAndReport prints a per-benchmark drift report, returning a
// non-zero exit code when any benchmark exceeded the regression budget.
// format is "text" (default ANSI terminal) or "markdown" (a single
// GitHub/Slack-friendly table).
// jobsSelect reports whether fullName (Package + "." + Name, where Name may
// carry "/sub" segments and a " [variant]" suffix) is selected by any of this
// run's capture jobs. Check reporting uses it to distinguish a benchmark that
// is in scope but absent from the run (deleted/renamed — a real MISSING
// signal) from a baseline entry outside the active profile's scope (e.g. the
// pkg/vm micro fleet when running the fast gate), which was never going to be
// measured and must not be reported row-by-row.
func jobsSelect(jobs []captureJob, fullName string) bool {
	for _, j := range jobs {
		rest, ok := strings.CutPrefix(fullName, j.pkg+".")
		if !ok {
			continue
		}
		// Variant label must agree: variant jobs stamp " [v]" onto the name;
		// the variant-free anchor job records no label.
		if j.variant != "" {
			r2, ok := strings.CutSuffix(rest, " ["+j.variant+"]")
			if !ok {
				continue
			}
			rest = r2
		} else if strings.Contains(rest, " [") {
			continue
		}
		// go test -bench matches per slash-segment and the job filters are
		// family-anchored, so match the family segment only.
		family := rest
		if i := strings.IndexByte(family, '/'); i >= 0 {
			family = family[:i]
		}
		if j.filter.MatchString(family) {
			return true
		}
	}
	return false
}

func compareAndReport(baseline, current MachineBaseline, budget float64, format string, jobs []captureJob) int {
	if format == "markdown" {
		return compareAndReportMarkdown(baseline, current, budget, jobs)
	}
	fmt.Println()
	if baseline.Machine.CPUModel != current.Machine.CPUModel ||
		baseline.Machine.GoVersion != current.Machine.GoVersion {
		fmt.Printf("warning: machine fingerprint differs from baseline\n")
		fmt.Printf("  baseline: %s / %s / %s\n",
			baseline.Machine.CPUModel, baseline.Machine.GoVersion, baseline.Machine.OS+"-"+baseline.Machine.Arch)
		fmt.Printf("  current:  %s / %s / %s\n",
			current.Machine.CPUModel, current.Machine.GoVersion, current.Machine.OS+"-"+current.Machine.Arch)
		fmt.Printf("  comparing on anchor-relative ratios — absolute ns/op deltas are not meaningful.\n\n")
	}
	if baseline.Anchor.NSPerOp > 0 {
		anchorDrift := (current.Anchor.NSPerOp - baseline.Anchor.NSPerOp) / baseline.Anchor.NSPerOp
		fmt.Printf("anchor: baseline %.3f ns/op, current %.3f ns/op (%+.1f%%)\n",
			baseline.Anchor.NSPerOp, current.Anchor.NSPerOp, anchorDrift*100)
		// The anchor is the divisor for EVERY normalized ratio: on identical
		// hardware+toolchain it should be stable to a few percent. A large
		// drift means the anchor ran in a different CPU regime on one side
		// (P-core vs E-core scheduling, thermal throttle, a concurrent
		// load) — and every REGRESSION/ok verdict below is scaled by the
		// same bogus factor. Observed in practice as a bimodal ~1.06 vs
		// ~1.85 ns anchor on an M3 manufacturing phantom +38% regressions.
		if anchorDrift < -0.15 || anchorDrift > 0.15 {
			fmt.Printf("WARNING: anchor moved %+.1f%% on the same machine class — normalized\n", anchorDrift*100)
			fmt.Printf("  ratios below are scaled by this factor and NOT trustworthy. Likely a\n")
			fmt.Printf("  polluted capture (CPU scheduling/thermal/concurrent load) on one side;\n")
			fmt.Printf("  re-run on a quiet machine, and if the drift persists recapture the\n")
			fmt.Printf("  baseline (bench-ratchet update -force) from a clean checkout.\n")
		}
	}
	fmt.Println()

	type drift struct {
		name                string
		baseRatio, curRatio float64
		baseNs, curNs       float64
		delta               float64
		present             bool
	}
	var drifts []drift
	outOfScope := 0
	for name, base := range baseline.Benchmarks {
		cur, ok := current.Benchmarks[name]
		// A baseline entry the active profile never selects (e.g. the full
		// pkg/vm fleet while running the fast gate) is out of scope, not
		// missing — count it once, don't report it row-by-row.
		if !ok && len(jobs) > 0 && !jobsSelect(jobs, name) {
			outOfScope++
			continue
		}
		d := drift{
			name:      name,
			baseRatio: base.RatioToAnchor,
			baseNs:    base.NSPerOp,
			present:   ok,
		}
		if ok {
			d.curRatio = cur.RatioToAnchor
			d.curNs = cur.NSPerOp
			d.delta = (cur.RatioToAnchor - base.RatioToAnchor) / base.RatioToAnchor
		}
		drifts = append(drifts, d)
	}
	sort.Slice(drifts, func(i, j int) bool {
		// Regressions first, biggest at top.
		return drifts[i].delta > drifts[j].delta
	})

	regressions := 0
	missing := 0
	// Header. `wall` is the wall-clock per outer iteration (= ns_per_op
	// formatted human-readable). For end-to-end benchmarks like
	// BenchmarkClojureTestSuite this is "how long the workload took";
	// for micro-benchmarks it's the per-op cost.
	fmt.Printf("%-60s  %12s  %12s  %8s  %10s\n",
		"benchmark", "baseline×", "current×", "Δ%", "wall")
	fmt.Println(strings.Repeat("-", 110))
	for _, d := range drifts {
		if !d.present {
			fmt.Printf("%-60s  %12.3f  %12s  %8s  %10s   MISSING\n",
				short(d.name, 60), d.baseRatio, "—", "—", formatWall(d.baseNs))
			missing++
			continue
		}
		mark := "  ok"
		if d.delta > budget {
			mark = "  REGRESSION"
			regressions++
		} else if d.delta < -budget {
			mark = "  IMPROVED"
		}
		fmt.Printf("%-60s  %12.3f  %12.3f  %+7.1f%%  %10s%s\n",
			short(d.name, 60), d.baseRatio, d.curRatio, d.delta*100, formatWall(d.curNs), mark)
	}
	// New benchmarks (in current, not in baseline)
	newCount := 0
	for name, cur := range current.Benchmarks {
		if _, ok := baseline.Benchmarks[name]; !ok {
			fmt.Printf("%-60s  %12s  %12.3f  %8s  %10s   NEW\n",
				short(name, 60), "—", cur.RatioToAnchor, "—", formatWall(cur.NSPerOp))
			newCount++
		}
	}

	fmt.Println()
	fmt.Printf("summary: %d regression(s) > %.1f%% budget, %d missing, %d new\n",
		regressions, budget*100, missing, newCount)
	if outOfScope > 0 {
		fmt.Printf("(%d baseline benchmark(s) outside this profile's scope — not run, not compared)\n", outOfScope)
	}
	if regressions > 0 {
		return 1
	}
	return 0
}

func short(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n-1] + "…"
}

// trimGoMaxProcsSuffix removes the "-N" GOMAXPROCS suffix that go test
// appends to benchmark names ("BenchmarkX/sub-8"). Sub-benchmark
// paths use "/" so a trailing "-\d+" is unambiguously the cpus tag.
func trimGoMaxProcsSuffix(name string) string {
	for i := len(name) - 1; i >= 0; i-- {
		if name[i] == '-' {
			suffix := name[i+1:]
			allDigit := suffix != ""
			for _, c := range suffix {
				if c < '0' || c > '9' {
					allDigit = false
					break
				}
			}
			if allDigit {
				return name[:i]
			}
			return name
		}
		if name[i] == '/' {
			return name
		}
	}
	return name
}

// formatWall renders a per-iteration time in human-readable units. The
// number is just ns_per_op — derived, not stored. Chosen unit minimizes
// digits while keeping at least 3 significant figures.
//
//	0.5 ns → "0.50 ns"   |  43.7 ns → "43.7 ns"   |  1234 ns → "1.23 µs"
//	1.5 ms → "1.50 ms"   |  688 ms → " 688 ms"    |  2.4 s → "2.40 s"
func formatWall(ns float64) string {
	switch {
	case ns < 1000:
		return fmt.Sprintf("%6.3g ns", ns)
	case ns < 1_000_000:
		return fmt.Sprintf("%6.3g µs", ns/1_000)
	case ns < 1_000_000_000:
		return fmt.Sprintf("%6.3g ms", ns/1_000_000)
	default:
		return fmt.Sprintf("%6.3g s", ns/1_000_000_000)
	}
}

// compareAndReportMarkdown is the markdown sibling of compareAndReport.
// Renders a single GitHub-Flavored-Markdown table with one row per
// benchmark. The "Status" column carries the per-row verdict (OK,
// IMPROVED, REGRESSION, NEW, MISSING). A summary line + machine
// fingerprint sit above the table.
//
// The output is also Slack-friendly when wrapped in a code block, since
// Slack renders the pipes monospace.
func compareAndReportMarkdown(baseline, current MachineBaseline, budget float64, jobs []captureJob) int {
	type row struct {
		name          string
		baseR, curR   float64
		baseNs, curNs float64
		delta         float64
		bestSinceSHA  string
		status        string // "ok" / "REGRESSION" / "IMPROVED" / "NEW" / "MISSING"
	}
	var rows []row
	seen := map[string]bool{}
	regressions := 0
	missing := 0
	newCount := 0
	outOfScope := 0

	for name, base := range baseline.Benchmarks {
		seen[name] = true
		r := row{name: name, baseR: base.RatioToAnchor, baseNs: base.NSPerOp, bestSinceSHA: base.BestSinceSHA}
		cur, ok := current.Benchmarks[name]
		if !ok {
			// Outside the active profile's scope → never run; count once
			// instead of emitting a MISSING row per benchmark. (nil jobs =
			// scope unknown, e.g. aggregate-from-file → classic MISSING.)
			if len(jobs) > 0 && !jobsSelect(jobs, name) {
				outOfScope++
				continue
			}
			r.status = "MISSING"
			missing++
			rows = append(rows, r)
			continue
		}
		r.curR = cur.RatioToAnchor
		r.curNs = cur.NSPerOp
		r.delta = (cur.RatioToAnchor - base.RatioToAnchor) / base.RatioToAnchor
		switch {
		case r.delta > budget:
			r.status = "REGRESSION"
			regressions++
		case r.delta < -budget:
			r.status = "IMPROVED"
		default:
			r.status = "ok"
		}
		rows = append(rows, r)
	}
	for name, cur := range current.Benchmarks {
		if seen[name] {
			continue
		}
		rows = append(rows, row{
			name:         name,
			curR:         cur.RatioToAnchor,
			curNs:        cur.NSPerOp,
			bestSinceSHA: cur.BestSinceSHA,
			status:       "NEW",
		})
		newCount++
	}
	sort.Slice(rows, func(i, j int) bool { return rows[i].delta > rows[j].delta })

	// Header preamble.
	fmt.Println()
	fmt.Printf("**bench-ratchet** — %d regression(s) > %.1f%% budget, %d missing, %d new\n\n",
		regressions, budget*100, missing, newCount)
	if outOfScope > 0 {
		fmt.Printf("_%d baseline benchmark(s) outside this profile's scope — not run, not compared._\n\n", outOfScope)
	}
	fmt.Printf("- baseline: `%s` / `%s` / `%s`\n",
		baseline.Machine.CPUModel, baseline.Machine.GoVersion, baseline.Machine.OS+"-"+baseline.Machine.Arch)
	fmt.Printf("- current:  `%s` / `%s` / `%s`\n",
		current.Machine.CPUModel, current.Machine.GoVersion, current.Machine.OS+"-"+current.Machine.Arch)
	if baseline.Anchor.NSPerOp > 0 {
		anchorDrift := (current.Anchor.NSPerOp - baseline.Anchor.NSPerOp) / baseline.Anchor.NSPerOp
		fmt.Printf("- anchor: baseline `%.3f ns/op`, current `%.3f ns/op` (`%+.1f%%`)\n\n",
			baseline.Anchor.NSPerOp, current.Anchor.NSPerOp, anchorDrift*100)
		// The markdown reports (perf-pr.yml / perf-wasm.yml) are exactly the
		// surface the phantom-regression incident is meant to expose, so the
		// same >15% anchor-drift warning the text path emits must render here —
		// otherwise a polluted capture publishes a trustworthy-looking verdict.
		if anchorDrift < -0.15 || anchorDrift > 0.15 {
			fmt.Printf("> **⚠️ anchor moved %+.1f%% on the same machine class — normalized.**\n", anchorDrift*100)
			fmt.Printf("> The ratios below are scaled by this factor and are **not trustworthy** —\n")
			fmt.Printf("> likely a polluted capture (CPU scheduling / thermal / concurrent load) on\n")
			fmt.Printf("> one side. Re-run on a quiet machine; if the drift persists, recapture the\n")
			fmt.Printf("> baseline (`bench-ratchet update -force`) from a clean checkout.\n\n")
		}
	} else {
		fmt.Println()
	}

	// Table.
	fmt.Println("| Benchmark | Baseline× | Current× | Δ% | Wall | Best since | Status |")
	fmt.Println("|---|---:|---:|---:|---:|---|---|")
	for _, r := range rows {
		switch r.status {
		case "MISSING":
			fmt.Printf("| `%s` | %.3f | — | — | %s | `%s` | %s |\n",
				mdEscape(r.name), r.baseR, formatWallMD(r.baseNs), shortSHA(r.bestSinceSHA), r.status)
		case "NEW":
			fmt.Printf("| `%s` | — | %.3f | — | %s | `%s` | %s |\n",
				mdEscape(r.name), r.curR, formatWallMD(r.curNs), shortSHA(r.bestSinceSHA), r.status)
		default:
			fmt.Printf("| `%s` | %.3f | %.3f | %+.1f%% | %s | `%s` | %s |\n",
				mdEscape(r.name), r.baseR, r.curR, r.delta*100, formatWallMD(r.curNs), shortSHA(r.bestSinceSHA), r.status)
		}
	}

	if regressions > 0 {
		return 1
	}
	return 0
}

// printBaselineMarkdown emits the entire baseline as a GFM table — one
// row per benchmark with the current bar, the commit that set it, and
// the human-readable wall time. Sorted by ratio_to_anchor descending so
// the heaviest benchmarks land at top.
func printBaselineMarkdown(b MachineBaseline) {
	fmt.Printf("**bench-ratchet baseline** — captured %s @ `%s`\n\n",
		b.CapturedAt, b.CapturedAtSHA)
	fmt.Printf("- machine: `%s` / `%s` / `%s`\n", b.Machine.CPUModel, b.Machine.GoVersion, b.Machine.OS+"-"+b.Machine.Arch)
	fmt.Printf("- anchor: `%s` at `%.3f ns/op`\n\n", b.Anchor.Name, b.Anchor.NSPerOp)

	type row struct {
		name  string
		entry BenchmarkEntry
	}
	rows := make([]row, 0, len(b.Benchmarks))
	for name, e := range b.Benchmarks {
		rows = append(rows, row{name, e})
	}
	sort.Slice(rows, func(i, j int) bool { return rows[i].entry.RatioToAnchor > rows[j].entry.RatioToAnchor })

	fmt.Println("| Benchmark | Anchor× | Wall | Allocs/op | Bytes/op | Best since |")
	fmt.Println("|---|---:|---:|---:|---:|---|")
	for _, r := range rows {
		fmt.Printf("| `%s` | %.3f | %s | %d | %d | `%s` |\n",
			mdEscape(r.name), r.entry.RatioToAnchor, formatWallMD(r.entry.NSPerOp),
			r.entry.AllocsPerOp, r.entry.BytesPerOp, shortSHA(r.entry.BestSinceSHA))
	}
}

// mdEscape escapes characters that would otherwise be interpreted by
// the Markdown table cell parser. The only meaningful one for benchmark
// names is `|`, which would split the row; Go doesn't allow `|` in
// identifiers but we encode benchmarks as `pkg.name` so we still defend
// against future surprises.
func mdEscape(s string) string {
	return strings.ReplaceAll(s, "|", `\|`)
}

// shortSHA renders a SHA for the markdown "Best since" column.
// Returns "—" for empty inputs (e.g., baselines that pre-date the
// provenance field).
func shortSHA(s string) string {
	if s == "" {
		return "—"
	}
	if len(s) > 12 {
		return s[:12]
	}
	return s
}

// formatWallMD is formatWall without the leading-space padding that
// makes terminal columns line up — markdown right-aligns numerically
// via the `|---:|` header, so the spaces just add visual noise.
func formatWallMD(ns float64) string {
	switch {
	case ns < 1000:
		return fmt.Sprintf("%.3g ns", ns)
	case ns < 1_000_000:
		return fmt.Sprintf("%.3g µs", ns/1_000)
	case ns < 1_000_000_000:
		return fmt.Sprintf("%.3g ms", ns/1_000_000)
	default:
		return fmt.Sprintf("%.3g s", ns/1_000_000_000)
	}
}

// filterUnstableBenchmarks drops the known-unstable b.N=1 suite variants from a
// profile, so `update` writes the same benchmark set that `seed-baseline` does.
//
// The exclusion prefixes come from unstableBenchmarks in seed.go rather than a
// second copy here: the two paths disagreeing about which benchmarks are
// ratchetable is exactly the failure a duplicated list invites.
func filterUnstableBenchmarks(mb MachineBaseline) MachineBaseline {
	if mb.Benchmarks == nil {
		return mb
	}
	filtered := make(map[string]BenchmarkEntry, len(mb.Benchmarks))
	for name, entry := range mb.Benchmarks {
		unstable := false
		for _, prefix := range unstableBenchmarks {
			if strings.HasPrefix(name, prefix) {
				unstable = true
				break
			}
		}
		if !unstable {
			filtered[name] = entry
		}
	}
	mb.Benchmarks = filtered
	return mb
}

func die(format string, args ...any) {
	fmt.Fprintf(os.Stderr, "bench-ratchet: "+format+"\n", args...)
	os.Exit(2)
}
