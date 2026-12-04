---
status: active
last-verified: 2026-06-23
human-verified:
---

# gogen_ir native-lowering perf gate (compute-bound microbench)

`compute-bound.lg` is a clean, startup-isolated, output-free microbenchmark for
answering one question: **does `-tags gogen_ir` native lowering actually beat the
bytecode VM on compute?**

It deliberately lives outside `test/` so the language test runner's
`filepath.Walk` does not execute it on every `go test`.

## Harness

```sh
# Build both engines from the same sources:
go build -o /tmp/lg-bc  .              # bytecode VM
go build -tags gogen_ir -o /tmp/lg-aot .   # native-lowered core

# Warm runs (first run includes one-time costs; take the steady-state):
for i in 1 2 3; do /usr/bin/time -p /tmp/lg-bc  docs/perf/microbench/compute-bound.lg; done
for i in 1 2 3; do /usr/bin/time -p /tmp/lg-aot docs/perf/microbench/compute-bound.lg; done

# Startup baseline (subtract from the above to isolate compute):
printf '(println 1)\n' > /tmp/noop.lg && /usr/bin/time -p /tmp/lg-bc /tmp/noop.lg
```

## Baseline (2026-06-23, Apple M3)

| Workload | bytecode | native (gogen_ir) |
|---|---|---|
| startup (noop) | 0.05s | — |
| `compute-bound.lg` | 1.52 / 1.51 / 1.53s | 1.54 / 1.51 / 1.52s |
| jank suite (`BenchmarkClojureTestSuite`) | 379 ms | 394 ms (3× compile) |

**Finding (the "red flag"):** native lowering delivers **no compute speedup**
(marginally slower), at ~3× compile cost.

## Root cause

The lowered Go is dynamic-dispatch-bound, not a fallback issue (`core_go_lowered/`
is populated; ~496 fns are natively overridden). It emits ~1083
`ec.Invoke(rt.CachedVarFn(&var, ns, name), []vm.Value{args})` dynamic-dispatch
sites vs only ~107 direct calls, with all values boxed as `vm.Value` and ~1120
`goto`s. Every inter-fn call (e.g. `clojure.core/map`, `reduce`, `+`) pays a var
lookup + `IFn.Invoke` dispatch + per-call slice allocation + boxing — the same
per-op work the bytecode VM does. Native only removes the bytecode fetch-decode
loop, which is not the bottleneck.

## Fix levers (Milestone A)

1. **Direct-call lowering** (dominant): rewrite `ec.Invoke(CachedVarFn(…), …)`
   → direct `pkg.Fn(ec, args)` for known lowered/native callees, especially
   cross-ns calls into `clojure.core` (the #168 registry exists but reaches only
   ~107/1190 sites).
2. **Unbox** typed int/float locals.
3. **Structural control flow** (`structurize`) to remove goto-CFG and unlock Go
   inlining.

A win shows up as `lg-aot` time on `compute-bound.lg` dropping below `lg-bc`.

# `*ir-compile*` on user code (`ir-compile.lg`)

`ir-compile.lg` asks whether the bytecode IR path pays for itself: each kernel
is a defn compiled by the default compiler and with `*ir-compile*`, and the
script prints compile time and per-call time both ways, plus the number of calls
after which the IR's run-time saving repays its extra compile time. It refuses
to time a kernel whose two compilations disagree.

```sh
go run ./cmd/bench-baton bench --owner me -- build/lg docs/perf/microbench/ir-compile.lg
```

## Baseline (2026-11-28, Apple M-series, AC power, bench lane)

Medians of interleaved runs, µs per call. "Before" is the IR path that
dropped type errors (DCE removed unused arithmetic, LICM hoisted guarded or
zero-trip arithmetic); "after" keeps an op that may raise in place; "sunk"
adds emitting each single-use value at its use, as an operand tree (its own
interleaved run, in which the default compiler measured ~551, ~629, ~524,
~1671 and ~1297).

| Kernel | default | IR before | IR after | IR sunk |
|---|---|---|---|---|
| `sum-squares` (tight loop) | ~550 | ~588 | ~578 | ~541 |
| `invariant-scale` (hoistable `(+ a b)`) | ~630 | ~604 | ~694 | ~628 |
| `dead-arith` (unused `(* a 7)`) | ~517 | ~424 | ~581 | ~529 |
| `seq-closures` | ~1650 | ~1666 | ~1652 | ~1664 |
| `try-branches` | ~1295 | ~1679 | ~1686 | ~1673 |

Compile: ~25 µs per defn by default, 3–5.8 ms with `*ir-compile*`.

**Finding:** the IR path does not pay for itself on these kernels. Before
sinking, its loops ran about 6% slower than the default compiler's: each
single-use value took its own stack slot and was copied back up for its user.
With sinking its loops run about level with the default compiler. Over ten
runs `sum-squares` was a median 1% faster, inside the run-to-run spread, and
`dead-arith` 2% slower, so no kernel reliably repays the compile cost. `try`
regions, built as closures, stay about 30% slower. The "before" wins came from
the unsound DCE and LICM rewrites.
