---
status: active
last-verified: 2026-11-14
human-verified:
---

# Usage: running, compiling, distributing

## Running programs

```bash
lg                                # REPL
lg -e '(+ 1 1)'                   # eval expression
lg myfile.lg                      # run file
lg myfile.lg a b                  # run file with arguments
lg -source-paths src -m app a b   # require app, then call (app/-main "a" "b")
lg -r myfile.lg                   # run file, then REPL
```

`*command-line-args*` holds the positionals after the script as a seq of strings
(or `nil`), the same whether you run a script or a bundled binary.

`-m ns` (also `--main ns`) requires the namespace from the source paths and
calls its `-main` with the remaining arguments. `-m ns/fn` selects another
function. Every argument after the target is passed verbatim, including flags
and `--`; place lg options before `-m`. In this mode `*command-line-args*`
contains all of those arguments, including while loading the namespace. The
return value is discarded, and loading or invocation errors exit nonzero.
An `-e` expression runs first, with the same arguments bound, and prints its
result as usual; if it fails, the entry point is not called. `-r` attaches the
REPL afterward. `-m` cannot be combined with `-c`, `-b`, or `-w`.

## Bytecode and standalone binaries

```bash
lg -c app.lgb app.lg              # compile to bytecode
lg app.lgb                        # run bytecode
lg -c app.lgb -z app.lg           # compile with a compressed bytecode body

lg -b myapp app.lg                # bundle into a self-contained binary
lg -b myapp -z app.lg             # bundle with compressed bytecode
./myapp                           # runs anywhere, no lg needed
```

`-z` is opt-in and applies to `-c` and `-b`. The header remains plaintext for
early compatibility checks; the bytecode body is compressed with DEFLATE and
inflated transparently by `lg` and `lg-runtime`.

The standalone binary is a copy of `lg` with your bytecode appended — copy it to
another machine and it runs.

### Split debug information

`-strip` keeps the runtime artifact small without permanently losing its source
maps or local-variable tables:

```bash
lg -strip -c app.lgb app.lg       # app.lgb + app.lgb.debug
lg -strip -b myapp app.lg         # myapp + myapp.debug
lg -strip -debug-output symbols/app.debug -c app.lgb app.lg
```

The `.debug` companion is bound to the exact stripped payload by SHA-256. Keep
it in build artifacts or a symbol store while distributing only the stripped
`.lgb` or executable. A companion beside the runtime artifact is loaded
automatically; set `LG_DEBUG_FILE` to load it from another path, or set the
variable to an empty value to run without debug information. Mismatched
companions are rejected rather than producing misleading stack traces.

## Compiler-free deployment: lg-runtime

`lg-runtime` executes precompiled `.lgb` bytecode with no reader, compiler, or
resolver linked in. The guarantee is structural — the binary never links
`pkg/compiler` or `pkg/resolver` — so the deployed artifact has no `eval`,
`load-string`, `read-string`, or dynamic source `require`: it runs only
bytecode compiled ahead of time by a toolchain you trust.

```bash
go build -o lg-runtime ./cmd/lg-runtime      # build the runtime-only binary

lg -c app.lgb app.lg                         # compile on your machine
lg-runtime app.lgb a b                       # run it, compiler-free

lg -b myapp -bundle-base lg-runtime app.lg   # standalone AND compiler-free
./myapp
```

With `-bundle-base`, the standalone binary appends your bytecode to
`lg-runtime` instead of the full `lg`, so the shipped executable cannot
evaluate anything beyond what you compiled.

## WASM web apps

```bash
lg -w site app.lg                 # compile to a WASM web app
open site/index.html
```

The output is a self-contained `index.html` (~6MB, inlined WASM, gzipped) plus a
service worker that supplies the COOP/COEP headers GitHub Pages needs for
SharedArrayBuffer. Programs that use the `term` namespace get full terminal
emulation via xterm.js: ANSI colors, cursor positioning, raw keyboard input.

Add `-w-audio` for sound: `audio/tone` and `audio/sample` play through an
AudioWorklet, and `audio/enabled?` is true once the page has one. Browsers
start audio only from a user gesture, so sound begins at the first click, tap
or key; sounds triggered before that are dropped, not saved up. A native `lg`
plays the same calls when built with `-tags audio_oto`; without either, every
`audio/` call is a silent no-op.

### Lowered programs in the browser

`lg compile -w <dir>` (long form `--wasm <dir>`) writes the same web app with
the program lowered to Go and linked in, so the code that lowers runs as Go
instead of on the VM inside wasm:

```bash
lg compile -w site app.lg
LETGO_USE_TINYGO=1 lg compile -w site app.lg    # the same, built with TinyGo
```

It lowers what a native `lg compile` would: the files you name, or with
`-whole-program` the program namespaces they require, and with
`-lowered-core` let-go's core too (see [Native binaries](#native-binaries)).
`-work` and `-module` choose the build directory as they do there, and
`-import` needs `-module`. The `lg -w` flags `-w-shell`, `-w-wasm`,
`-w-host-eval` and `-w-audio` pass through to the page. The program needs a
`-main` or `main` in a file that starts with an `ns` form, and calls it at top
level as a native build does ([Compile-time vars](#compile-time-vars) lists
the spellings): the page loads the program, installs the lowered functions,
and then calls `-main` itself.

Lowered functions call each other directly, so redefining one (with
`with-redefs`, or through `-w-host-eval`) changes what VM code sees and not
what other lowered code calls. That is why plain `lg -w` keeps the program on
the VM.

`-lowered-core` with the standard Go toolchain speeds up data-heavy code in
the browser as it does natively. With TinyGo, measure first: in probes on
TinyGo 0.44 (main at `e37ed200`, 2026-11-14) it sped up core code over maps
(`assoc-in`, `select-keys`) and slowed down per-element callbacks into your
own function (`every?`, or a transducer such as `(filter f)`), which allocate
on every element there.

## Native binaries

`lg compile` builds a program into a standalone native executable through the
Go backend. It needs a Go toolchain on `PATH`.

```bash
lg compile app.lg                 # writes ./app
lg compile -o bin/app app.lg      # choose the output path
lg compile -work gen app.lg       # keep the generated Go module in gen/
```

One input must define `-main` or `main`, which the binary calls natively.
Code that lowers runs as Go; what does not lower stays on the VM, and the build
still succeeds. The generated module requires the let-go this `lg` came from: a
release pins its own version, and a dev build uses `LETGO_SRC` or the checkout
it finds, as `-w` does.

By default `lg compile` lowers only the files you pass; a namespace they
require runs from bytecode. `-whole-program` lowers the rest of the program
too. Starting from the files you pass, it follows each `require` and lowers
every namespace whose source file is under the same source root as a file you
passed: the most specific search-path entry that contains it, or its own
directory if it is under none. The directories in `deps.edn`'s `:paths` are
source roots too, so a main at the project root keeps the namespaces under
`src/`. Built-in namespaces never count, and neither
does a file on another search-path entry, such as `vendor/` or an lgx
dependency, even when a broader entry such as `.` also contains it: those run
from bytecode. The entry is always taken from the files you passed. When the
build adds a namespace or leaves one on the VM, it says which:

```bash
lg compile -whole-program app.lg
```

```
lg compile: also lowering 1 required program namespace: app.util; left on the VM, outside the program's source roots: some.lib
```

Two things follow from lowering more of the program. A namespace whose
lowered Go does not compile fails the build, where it would have run from
bytecode. And lowered functions call each other directly, so `with-redefs` on
a function in a lowered namespace is not seen by its lowered callers.
`-named-only` asks for the default explicitly.

### Lowering the core too

By default only your program is lowered: its calls into `clojure.core` and the
other built-in namespaces still run bytecode. `-lowered-core` also lowers
`clojure.core` and `clojure.walk` to Go and links them:

```bash
lg compile -lowered-core app.lg
```

What to expect, by the shape of the program. The figures are from ten small
probes on one machine (macOS arm64, main at `c0a93f0d`, 2026-11-13; see
#1067), so read them as a guide and not a benchmark:

- Code that spends its time in core's data functions (`into` with a
  transducer, `filter`, `group-by`, `assoc-in`, `select-keys`, `walk`) ran 1.0
  to 3.0 times as fast as with plain `lg compile`, 1.8 times at the median.
- Code that builds strings with `str` and lazy `map` gains little. Those are
  native already.
- Numeric code in your own functions does not change. `lg compile` alone is
  what speeds that up.

Costs and differences from the VM:

- The first build lowers the core, which takes several seconds. A released
  `lg` caches the result per version; a development build lowers on every
  compile.
- The binary grows by about 2 MB.
- The core is written to `lgcore/` in the generated module, so a program
  cannot also have a namespace whose first segment is `lgcore`.
- Lowered core functions call each other directly, as Clojure's own core does.
  `with-redefs` or `alter-var-root` on a core var changes what your code sees
  when it calls that var, and does not change what another core function
  calls: under `(with-redefs [every? f] ...)`, `not-every?` still calls the
  original `every?`.
- The build fails if the core cannot be lowered. It never falls back to
  bytecode without saying so.

## Compile-time vars

`*compiling-aot*` is `true` during `-c`/`-b`/`-w` compilation and `false` during
ordinary runtime execution, useful for keeping side effects out of compile time:

```clojure
(defn -main []
  (start-server))

(when-not *compiling-aot*
  (-main))
```

`lg compile` does the following step for you. When driving the pipeline by
hand, compile the embedded bytecode with
`lg -c program.lgb -entry-frame-entry app/-main app.lg` (use `app/main` when
that is the selected entry). This omits the selected top-level entry call
from the bytecode because the native frame calls it. The call can be written
`(-main ...)` or `(apply -main ...)`, on its own, in `do`, or in
`(when-not *compiling-aot* ...)`; a call written any other way, such as under
`when` or `let`, stays in the bytecode, and the binary runs the entry a second
time. Other top-level forms, including guarded initialization in
required namespaces, run with `*compiling-aot*` false at runtime. Ordinary
`lg -c` keeps the entry call.

`-entry-frame-entry` also works with `-w`. A web build normally replays its
program, so the top-level `(-main)` starts before any Go overrides linked in
with `-w-module` and `-import` are installed, and the program runs as
bytecode. With `-entry-frame-entry app/-main`, the bundle loads the program,
installs those overrides, and then calls the entry, so packages lowered by
`lg compile` run as Go in the browser. The entry is a single-arity `defn` of
`[]`, `[argv]` or `[& args]`; a page has no command line, so `[argv]` gets an
empty vector. The build refuses any other shape.

`*in-wasm*` is `true` when running inside a WASM build.

## Project management with lgx

For multi-file projects with dependencies, [lgx](https://github.com/abogoyavlensky/lgx)
is a git-based package and project manager for let-go — dependency resolution,
runner, build tool, test runner, scaffolder, and task runner in one binary:

```bash
lgx new myapp                     # scaffold a project
lgx install                       # install deps from lgx.edn
lgx run                           # fetch deps, run :main
lgx build                         # bundle a standalone binary
lgx test                          # run tests under test/
```
