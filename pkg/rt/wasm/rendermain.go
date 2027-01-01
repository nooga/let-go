/*
 * Copyright (c) 2021-2026 Marcin Gasperowicz <xnooga@gmail.com>
 * SPDX-License-Identifier: MIT
 */

package wasm

import (
	"strconv"
	"strings"
)

// wasmMainTmpl is the generated main.go for a `lg -w` bundle: it decodes the
// embedded program.lgb and runs the program, either by replaying its chunks
// (wasmReplaySnippet) or through an entry frame (wasmEntryFrameSnippet). The
// __LG_* markers are filled by RenderMain and RenderMainForEntryFrame.
const wasmMainTmpl = `package main

import (
	_ "embed"
	"fmt"
	"os"
__LG_HOST_EVAL_IMPORTS__
__LG_AUDIO_IMPORT__

	"github.com/nooga/let-go/pkg/compiler"
	"github.com/nooga/let-go/pkg/resolver"
	"github.com/nooga/let-go/pkg/rt"
	"github.com/nooga/let-go/pkg/vm"
)

//go:embed program.lgb
var lgbData []byte

func main() {
	consts := vm.NewConsts()
	ns := rt.NS("user")
	ctx := compiler.NewCompiler(consts, ns)
	nsResolver := resolver.NewNSResolver(ctx, []string{"."})
	rt.SetNSLoader(nsResolver)

	// Route *out*/*err* (and *test-out*, if loaded) to the JS host via
	// _lgOutput (HostWriter), instead of os.Stdout/Stderr + the bundle's
	// fs.writeSync fd interception. InstallHostOutputRoots, not a per-Run
	// binding, because this generated main drives bytecode directly rather
	// than through pkg/api; it updates *out*/*err*/*test-out* together so
	// they never disagree regardless of load order. Guarded internally: if
	// the core I/O vars aren't installed yet, output falls back to os.Stdout.
	hostWriter := rt.NewHostWriter()
	rt.InstallHostOutputRoots(
		rt.NewWriterHandle("host-stdout", hostWriter),
		rt.NewWriterHandle("host-stderr", hostWriter),
	)
	// flushOutput sends output drawn after the program's last flush, and
	// reports an onOutput handler that throws on it. It runs when the program
	// ends or panics (os/exit skips deferred calls and flushes for itself).
	// The error paths below also call it before printing: printing lets Go go
	// idle, which would set a JS timeout for the held frame that outlives the
	// program and throws.
	flushOutput := func() {
		if err := rt.FlushHostOutput(); err != nil {
			fmt.Fprint(os.Stderr, vm.FormatError(err))
		}
	}
	defer flushOutput()

	// Route (js/emit ...) to the JS host via _lgEmit (HostEmitter), the dual
	// of the HostWriter *out* routing above. Same SetRoot rationale.
	hostEmitter := rt.NewHostEmitter()
	if v := rt.LookupCoreVar("*emit*"); v != nil {
		v.SetRoot(vm.NewBoxed(hostEmitter))
	}

	// Route (surface/present ...) to the JS host via _lgSurface (HostSurface),
	// the binary dual of the HostEmitter routing above. Same SetRoot rationale.
	hostSurface := rt.NewHostSurface()
	if v := rt.LookupCoreVar("*surface*"); v != nil {
		v.SetRoot(vm.NewBoxed(hostSurface))
	}

	// Route storage through browser localStorage, scoped by the bundle's
	// host-selected store id so guest keys remain app-local.
	hostStorage := rt.NewHostStorage(__LG_STORAGE_ID__)
	if v := rt.LookupCoreVar("*storage*"); v != nil {
		v.SetRoot(vm.NewBoxed(hostStorage))
	}

	// rt.DecodeExecUnit, not an inline resolver: it also marks the embedded
	// core namespaces the program references so (require 'zip) loads them
	// (#954).
	unit, err := rt.DecodeExecUnit(lgbData)
	if err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		return
	}

__LG_RUN_PROGRAM__
__LG_HOST_EVAL_BODY__
}
`

// wasmReplaySnippet fills __LG_RUN_PROGRAM__ in the default bundle: it replays
// each namespace chunk, then the main chunk, whose top-level forms start the
// program. Nothing drains Go overrides here, so a bundle built this way runs
// its program on the VM even when lowered packages are linked in.
const wasmReplaySnippet = `	// The unit's TypeScope is active while its chunks run, so its defrecord
	// and deftype forms adopt the types its constants decoded to.
	run := func(chunk *vm.CodeChunk) error {
		return vm.WithTypeScope(unit.Types, func() error {
			f := vm.NewFrame(chunk, nil)
			_, err := f.RunProtected()
			vm.ReleaseFrame(f)
			return err
		})
	}
	for _, name := range unit.NSOrder {
		chunk := unit.NSChunks[name]
		if chunk == nil || chunk == unit.MainChunk {
			continue
		}
		if err := run(chunk); err != nil {
			flushOutput()
			fmt.Fprintf(os.Stderr, "error loading %s: %v\n", name, err)
			return
		}
	}

	if err := run(unit.MainChunk); err != nil {
		flushOutput()
		fmt.Fprint(os.Stderr, vm.FormatError(err))
	}`

// wasmEntryFrameSnippet fills __LG_RUN_PROGRAM__ when the bundle is built for
// an entry frame (lg -w -entry-frame-entry): the program.lgb was compiled with
// its top-level call to the entry omitted, so replaying it only installs
// definitions. It follows the native entry frame lg compile generates: each
// namespace's Go overrides are drained after it replays, so lowered functions
// linked in with -w-module/-import replace their bytecode before anything runs,
// and only then is the entry invoked. The entry is invoked through its Var, so
// a lowered entry runs as Go and an unlowered one on the VM. As in the replay,
// a failing dependency stops the program, and a failing main chunk skips the
// entry but still reaches -w-host-eval's hooks. __LG_ENTRY_ARGS__ is decided
// when the bundle is built, because a lowered entry cannot report its arity.
const wasmEntryFrameSnippet = `	if err := rt.LoadProgramDependencies(unit); err != nil {
		flushOutput()
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		return
	}
	if err := rt.RunMainChunk(unit); err != nil {
		flushOutput()
		fmt.Fprint(os.Stderr, vm.FormatError(err))
	} else if err := rt.InvokeProgramEntry(vm.NewExecContext(), __LG_ENTRY_NS__, __LG_ENTRY_NAME__, __LG_ENTRY_ARGS__); err != nil {
		flushOutput()
		fmt.Fprint(os.Stderr, vm.FormatError(err))
	}`

// wasmHostEvalSnippet is spliced into wasmMainTmpl at __LG_HOST_EVAL_BODY__ when
// -w-host-eval is set. After the program's main chunk runs, it installs an
// internal _lgEval hook — compile + run a string in the loaded image, returning
// a stringified value (FormatError on failure) — plus a streamed _lgRequest
// hook backed by pkg/wasmhost. The JS host wraps _lgRequest as the public
// LetGoHost.request(req) API and keeps LetGoHost.eval(code) as a compatibility
// helper. After wiring the hooks, the runtime signals readiness and parks so it
// stays callable.
//
// _lgEval is the internal hook (like _lgKey / _lgEmit); lg-host-core.js wraps it
// as the public LetGoHost.eval(code), calling it directly on the main thread or
// relaying through the worker in cross-origin-isolated mode, so one API works in
// both boot modes. The host installs _lgRuntimeReady; calling it resolves the
// LetGoHost.eval ready gate (main thread) or posts the ready message (worker),
// closing the race where a client could call eval before the runtime is up.
// Structured request responses return as JSON frame strings emitted through the
// JS _lgRequestFrame callback.
const wasmHostEvalSnippet = `	host := wasmhost.New(consts)
	wasmhost.NewResolver(ctx)
	evalCode := func(code string) (string, error) {
		chunk, cerr := ctx.Compile(code)
		if cerr != nil {
			return "", cerr
		}
		frame := vm.NewFrame(chunk, nil)
		result, rerr := frame.RunProtected()
		vm.ReleaseFrame(frame)
		if ferr := rt.FlushHostOutput(); rerr == nil {
			rerr = ferr
		}
		if rerr != nil {
			return "", rerr
		}
		return result.String(), nil
	}
	hostEval := js.FuncOf(func(this js.Value, args []js.Value) any {
		if len(args) < 1 {
			return "error: eval expects one string argument"
		}
		result, err := evalCode(args[0].String())
		if err != nil {
			return vm.FormatError(err)
		}
		return result
	})
	hostRequestFn := js.FuncOf(func(this js.Value, args []js.Value) any {
		if len(args) < 1 {
			return ` + "`" + `{"ok":false,"error":{"code":"bad-request","message":"request expects one JSON string argument"}}` + "`" + `
		}
		emitFrame := js.Global().Get("_lgRequestFrame")
		host.HandleJSON(args[0].String(), func(frame string) {
			if emitFrame.Type() == js.TypeFunction {
				emitFrame.Invoke(frame)
			}
		})
		return ` + "`" + `{"ok":true}` + "`" + `
	})
	js.Global().Set("_lgEval", hostEval)
	js.Global().Set("_lgRequest", hostRequestFn)
	flushOutput() // before the host hears the program is ready
	if ready := js.Global().Get("_lgRuntimeReady"); ready.Type() == js.TypeFunction {
		ready.Invoke()
	}
	select {}`

// RenderMain fills wasmMainTmpl's placeholders: the storage-id, the
// -w-host-eval splice (the window.Eval bridge + park, plus its syscall/js
// import), and the -w-audio import. With both flags false the marker lines
// are removed whole. The template never goes through Sprintf, so its own
// Fprintf calls take single-% verbs.
func RenderMain(storeID string, hostEval, audio bool) string {
	return renderMain(storeID, hostEval, audio, wasmReplaySnippet)
}

// RenderMainForEntryFrame is RenderMain for a bundle whose program.lgb was
// compiled with its top-level call to namespace/name omitted
// (compiler.Context.CompileMultipleForEntryFrame). The generated main loads the
// program, installing any Go overrides linked into the build, and then invokes
// namespace/name itself. A page has no command line, so an entry that takes
// [argv] (argv true; see rt.ProgramEntryTakesArgv) gets an empty vector, as a
// native build run with no arguments does, and a [] or [& args] entry nothing.
func RenderMainForEntryFrame(storeID string, hostEval, audio bool, namespace, name string, argv bool) string {
	args := "nil"
	if argv {
		args = "[]vm.Value{vm.EmptyVector}"
	}
	run := strings.ReplaceAll(wasmEntryFrameSnippet, "__LG_ENTRY_NS__", strconv.Quote(namespace))
	run = strings.ReplaceAll(run, "__LG_ENTRY_NAME__", strconv.Quote(name))
	run = strings.ReplaceAll(run, "__LG_ENTRY_ARGS__", args)
	return renderMain(storeID, hostEval, audio, run)
}

func renderMain(storeID string, hostEval, audio bool, run string) string {
	s := strings.ReplaceAll(wasmMainTmpl, "__LG_STORAGE_ID__", strconv.Quote(storeID))
	s = strings.ReplaceAll(s, "__LG_RUN_PROGRAM__", run)
	// pkg/audio's init binds its browser backend at the *audio* root, the way
	// lg_boot_audio.go does for oto natively. Without it every audio/ call is
	// a silent no-op, and the bundle links none of the mixer.
	if audio {
		s = strings.ReplaceAll(s, "__LG_AUDIO_IMPORT__", "\t_ \"github.com/nooga/let-go/pkg/audio\"")
	} else {
		s = strings.ReplaceAll(s, "__LG_AUDIO_IMPORT__\n", "")
	}
	if hostEval {
		s = strings.ReplaceAll(s, "__LG_HOST_EVAL_IMPORTS__", "\t\"syscall/js\"\n\t\"github.com/nooga/let-go/pkg/wasmhost\"")
		s = strings.ReplaceAll(s, "__LG_HOST_EVAL_BODY__", wasmHostEvalSnippet)
	} else {
		s = strings.ReplaceAll(s, "__LG_HOST_EVAL_IMPORTS__\n", "")
		s = strings.ReplaceAll(s, "__LG_HOST_EVAL_BODY__\n", "")
	}
	return s
}
