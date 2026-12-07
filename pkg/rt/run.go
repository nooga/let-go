/*
 * Copyright (c) 2026 Marcin Gasperowicz <xnooga@gmail.com>
 * SPDX-License-Identifier: MIT
 */

// Compiler-free run lifecycle shared by every entry point that executes
// precompiled bytecode: the full lg binary (.lgb scripts and appended-payload
// bundles) and the runtime-only cmd/lg-runtime. Lives in rt so a CLI fix lands
// once instead of per entry point, and so nothing here can pull the compiler
// into a runtime-only dependency graph.

package rt

import (
	"bytes"
	"fmt"
	"os"
	"sync/atomic"

	"github.com/nooga/let-go/pkg/bytecode"
	"github.com/nooga/let-go/pkg/vm"
)

// LGBVarResolver resolves a decoded var reference against the live registry:
// the var's home namespace is materialized bare (no loader trigger), and
// recorded as referred only if this created it, and the name is interned as a
// stub if not yet defined. The single resolver behind
// every .lgb decode site.
//
// It records var-ref hit/miss decode stats (LG_DECODE_TAG_STATS). The Note
// calls self-gate on bytecode.decodeStatsEnabled, so they're a no-op unless a
// caller has enabled stats around the decode; folding them in here — rather
// than a decode-site-specific resolver — makes the counter available at every
// canonical decode site, not just core boot where it started (#356).
func LGBVarResolver(nsName, name string) *vm.Var {
	n := defNSReferred(nsName)
	if v := n.LookupLocal(vm.Symbol(name)); v != nil {
		bytecode.NoteDecodeVarRefHit()
		return v
	}
	bytecode.NoteDecodeVarRefMiss(true)
	return n.DefStub(name)
}

// DecodeExecUnit decodes a .lgb payload (plain or bundle format), resolving
// var references with LGBVarResolver.
func DecodeExecUnit(data []byte) (*bytecode.ExecUnit, error) {
	return decodeProgram(func() (*bytecode.ExecUnit, error) {
		return bytecode.DecodeToExecUnit(bytes.NewReader(data), LGBVarResolver)
	})
}

// DecodeExecUnitWithDebug decodes a payload and attaches a verified external
// debug companion when the payload was produced by bytecode.SplitDebug.
func DecodeExecUnitWithDebug(data, debugData []byte) (*bytecode.ExecUnit, error) {
	if len(debugData) == 0 {
		return DecodeExecUnit(data)
	}
	return decodeProgram(func() (*bytecode.ExecUnit, error) {
		return bytecode.DecodeToExecUnitBytesWithDebug(data, debugData, LGBVarResolver)
	})
}

// decodeProgram runs a program decode, then marks for loading every embedded
// core namespace the decode materialized that the unit does not define itself.
//
// LGBVarResolver creates a referenced var's namespace bare, with stub vars. A
// namespace in the core bundle is already marked for on-demand loading at boot,
// but one loaded from embedded source (zip, data, the ir.* pipeline since #356)
// is not, so the program's (require 'zip) found the bare namespace, treated it
// as loaded, and every var stayed nil (#954). Only embedded namespaces are
// marked: the program's own namespaces are either defined by the unit or have
// no source to reload, and marking them would make a later require re-run them.
func decodeProgram(decode func() (*bytecode.ExecUnit, error)) (*bytecode.ExecUnit, error) {
	before := AllNSes()
	unit, err := decode()
	if err != nil {
		return nil, err
	}
	for name := range AllNSes() {
		if _, existed := before[name]; existed || unit.NSChunks[name] != nil {
			continue
		}
		if _, embedded := EmbeddedSource(name); embedded {
			MarkNSNeedsLoad(name)
		}
	}
	return unit, nil
}

// DecodeExecUnitWithDebugFile loads and decodes a companion only when the LGB
// header says debug information was split. Ordinary artifacts therefore pay
// no filesystem lookup and ignore stale sidecars.
func DecodeExecUnitWithDebugFile(data []byte, artifactPath string) (*bytecode.ExecUnit, error) {
	if !bytecode.HasSplitDebug(data) {
		return DecodeExecUnit(data)
	}
	debugData, err := LoadDebugCompanion(artifactPath)
	if err != nil {
		return nil, err
	}
	return DecodeExecUnitWithDebug(data, debugData)
}

// LoadDebugCompanion reads debug information for artifactPath. LG_DEBUG_FILE,
// when set, selects an explicit file (or disables loading when empty); otherwise
// the conventional <artifact>.debug sibling is optional.
func LoadDebugCompanion(artifactPath string) ([]byte, error) {
	path, explicit := os.LookupEnv("LG_DEBUG_FILE")
	if explicit && path == "" {
		return nil, nil
	}
	if !explicit {
		path = artifactPath + bytecode.DebugCompanionSuffix
	}
	data, err := os.ReadFile(path)
	if err == nil {
		return data, nil
	}
	if !explicit && os.IsNotExist(err) {
		return nil, nil
	}
	return nil, fmt.Errorf("reading debug companion %s: %w", path, err)
}

// RunExecUnit replays a decoded unit: namespace chunks in dependency order
// first, then the main chunk (when it is not already one of those namespaces).
func RunExecUnit(unit *bytecode.ExecUnit) error {
	if err := LoadProgramNamespaces(unit); err != nil {
		return err
	}
	return RunProgramMainChunk(unit)
}

// LoadProgramNamespaces replays every namespace chunk in unit.NSOrder, draining
// ApplyGoOverrides after each so gogen_ir NativeFn overrides land on the Vars
// the bytecode just installed. This is the program-half of an AOT native-entry
// frame (#425): the frame's core boot (pkg/compiler's init, or BootCore for a
// runtime-only host) already owns core boot+reapply; the generated main.go
// owns this load, then the main-chunk replay, then the entry — directly when
// it lowered, else through InvokeProgramEntry.
//
// Unlike the historical RunExecUnit loop, this does NOT skip MainChunk —
// for a single-ns program the ns chunk IS MainChunk, and the native entry
// still needs those Vars (non-lowered callees, override targets) installed
// before the direct Go call. RunProgramMainChunk then no-ops when MainChunk
// was already covered here.
func LoadProgramNamespaces(unit *bytecode.ExecUnit) error {
	if unit == nil {
		return fmt.Errorf("LoadProgramNamespaces: nil ExecUnit")
	}
	return loadNamespaces(unit, nil)
}

// LoadProgramDependencies is LoadProgramNamespaces without the main chunk, for
// a frame that runs the main chunk itself with RunMainChunk and keeps going
// when it fails, as a web build does to install its -w-host-eval hooks.
func LoadProgramDependencies(unit *bytecode.ExecUnit) error {
	if unit == nil {
		return fmt.Errorf("LoadProgramDependencies: nil ExecUnit")
	}
	return loadNamespaces(unit, unit.MainChunk)
}

func loadNamespaces(unit *bytecode.ExecUnit, skip *vm.CodeChunk) error {
	for _, name := range unit.NSOrder {
		chunk := unit.NSChunks[name]
		if chunk == nil || chunk == skip {
			continue
		}
		if err := runUnitChunk(unit, chunk); err != nil {
			return fmt.Errorf("loading namespace %s: %w", name, err)
		}
		if ns := LookupNS(name); ns != nil {
			ApplyGoOverrides(ns)
		}
	}
	return nil
}

// RunProgramMainChunk runs unit.MainChunk on the VM when it was not already
// replayed by LoadProgramNamespaces (i.e. when MainChunk is not one of the
// NSOrder namespaces). The AOT native-entry VM-fallback path (#425 Finding 2)
// uses this after LoadProgramNamespaces when the recognized main/-main form
// did not lower.
func RunProgramMainChunk(unit *bytecode.ExecUnit) error {
	if unit == nil {
		return fmt.Errorf("RunProgramMainChunk: nil ExecUnit")
	}
	if unit.MainChunk == nil {
		return nil
	}
	for _, name := range unit.NSOrder {
		if unit.NSChunks[name] == unit.MainChunk {
			// Already loaded (and override-drained) by LoadProgramNamespaces.
			return nil
		}
	}
	return RunMainChunk(unit)
}

// RunMainChunk runs unit.MainChunk on the VM and drains the Go overrides of the
// namespace it defines, whether or not that namespace is also in NSOrder.
func RunMainChunk(unit *bytecode.ExecUnit) error {
	if unit == nil {
		return fmt.Errorf("RunMainChunk: nil ExecUnit")
	}
	if unit.MainChunk == nil {
		return nil
	}
	if err := runUnitChunk(unit, unit.MainChunk); err != nil {
		return err
	}
	// The chunk's ns form entered the namespace it defines, so *ns* names it;
	// a single-file program has no namespace table to drain by. Only that
	// namespace is drained: one that exists only as decode stubs still has its
	// chunk to run, and that replay would overwrite drained overrides.
	if ns, ok := CurrentNS.Deref().(*vm.Namespace); ok {
		ApplyGoOverrides(ns)
	}
	return nil
}

// Set while an entry-frame binary loads: each wrapper stored in the entry
// var mapped to the fn it wraps, and whether any wrapper was called.
var (
	programEntryWrappers map[vm.Value]vm.Fn
	programEntryRan      atomic.Bool
)

// WatchProgramEntry makes every fn bound to namespace/name record that it
// was called, until ProgramEntryRan. The native frame calls it before
// loading the program: a top-level call to the entry that the compiler
// couldn't omit then runs during load, and the frame skips its own call
// (#1072). Watching the var rather than the fn covers every way the entry
// can be defined (defn, an alias, comp, *ir-compile*) and every call that
// goes through the var.
func WatchProgramEntry(namespace, name string) {
	programEntryWrappers = map[vm.Value]vm.Fn{}
	vm.SetRootHook(func(v *vm.Var, val vm.Value) vm.Value {
		if v.VarName() != name || v.NS() != namespace {
			return val
		}
		f, ok := val.(vm.Fn)
		if !ok {
			return val
		}
		// with-redefs and alter-var-root write back the value they saved,
		// which is already a wrapper.
		if _, wrapped := programEntryWrappers[val]; wrapped {
			return val
		}
		w := vm.NewCtxNativeFn(name, func(ec *vm.ExecContext, args []vm.Value) (vm.Value, error) {
			programEntryRan.Store(true)
			return ec.Invoke(f, args)
		})
		programEntryWrappers[w] = f
		return w
	})
}

// ProgramEntryRan ends the watch WatchProgramEntry started, puts the entry's
// own fn back in its var, and reports whether the entry ran while the
// program loaded.
func ProgramEntryRan(namespace, name string) bool {
	vm.SetRootHook(nil)
	if ns := LookupNS(namespace); ns != nil {
		if v := ns.LookupLocal(vm.Symbol(name)); v != nil {
			if f, ok := programEntryWrappers[v.Root()]; ok {
				v.SetRoot(f)
			}
		}
	}
	programEntryWrappers = nil
	return programEntryRan.Load()
}

// InvokeProgramEntry looks up name ("-main" or "main") in the given
// namespace and Invokes it with args. Used by the #425 native-entry
// VM-fallback frame after LoadProgramNamespaces has installed defs — a bare
// MainChunk re-run would no-op for single-ns programs whose MainChunk is the
// ns chunk itself.
//
// namespace must be the source namespace that owns the selected entry. The
// compiler already chose that namespace; searching CurrentNS or the global
// registry would let a competing entry in another namespace steal the call.
func InvokeProgramEntry(ec *vm.ExecContext, namespace, name string, args []vm.Value) error {
	if ec == nil {
		return fmt.Errorf("InvokeProgramEntry: nil ExecContext")
	}
	if namespace == "" {
		return fmt.Errorf("InvokeProgramEntry: empty namespace")
	}
	ns := LookupNS(namespace)
	if ns == nil {
		return fmt.Errorf("InvokeProgramEntry: namespace %s not found", namespace)
	}
	v := ns.LookupLocal(vm.Symbol(name))
	if v == nil {
		return fmt.Errorf("InvokeProgramEntry: %s/%s not found", namespace, name)
	}
	fn, ok := v.Deref().(vm.Fn)
	if !ok {
		return fmt.Errorf("InvokeProgramEntry: %s/%s is not callable", namespace, name)
	}
	_, err := ec.Invoke(fn, args)
	return err
}

// ProgramEntryTakesArgv reports whether namespace/name takes one [argv]
// argument, as opposed to [] or [& args], the other two shapes an entry frame
// accepts. It reads the binding vector from the Var's :arglists, as lg compile
// classifies an entry from its defn form, because the Fn cannot say: a lowered
// override reports itself variadic whatever its source arity. A web build calls
// this once while it compiles and passes the result to its generated main.
func ProgramEntryTakesArgv(namespace, name string) (bool, error) {
	ns := LookupNS(namespace)
	if ns == nil {
		return false, fmt.Errorf("namespace %s not found", namespace)
	}
	v := ns.LookupLocal(vm.Symbol(name))
	if v == nil {
		return false, fmt.Errorf("%s/%s not found", namespace, name)
	}
	var arglists vm.Value = vm.NIL
	if m, ok := v.Meta().(interface{ ValueAt(vm.Value) vm.Value }); ok {
		arglists = m.ValueAt(vm.Keyword("arglists"))
	}
	if arglists == vm.NIL {
		// A -main made with def and fn carries no :arglists, so its shape
		// cannot be read.
		return false, fmt.Errorf("%s/%s has no :arglists; define it with defn", namespace, name)
	}
	arities, err := vm.SeqToSlice(arglists)
	if err != nil || len(arities) != 1 {
		return false, fmt.Errorf("%s/%s needs a single arity, [], [argv], or [& args]; its arglists are %v", namespace, name, arglists)
	}
	params, err := vm.SeqToSlice(arities[0])
	if err != nil {
		return false, fmt.Errorf("%s/%s has an unreadable binding vector %v", namespace, name, arities[0])
	}
	switch {
	case len(params) == 0:
		return false, nil
	case len(params) == 2 && params[0] == vm.Symbol("&"):
		return false, nil
	case len(params) == 1 && params[0] != vm.Symbol("&"):
		return true, nil
	}
	return false, fmt.Errorf("%s/%s takes %v; an entry frame calls [], [argv], or [& args]", namespace, name, arities[0])
}

// runUnitChunk runs one of unit's chunks with the unit's TypeScope active, so
// its defrecord and deftype forms adopt the types its constants decoded to.
func runUnitChunk(unit *bytecode.ExecUnit, c *vm.CodeChunk) error {
	return vm.WithTypeScope(unit.Types, func() error { return runChunk(c) })
}

func runChunk(c *vm.CodeChunk) error {
	f := vm.NewFrame(c, nil)
	_, err := f.RunProtected()
	vm.ReleaseFrame(f)
	return err
}

// SetCommandLineArgs publishes the user's CLI args — the positionals after the
// script — to core/*command-line-args*: nil when there are none, else a seq of
// strings. The entry point is the only layer that knows authoritatively where
// the script ends and the user's args begin, so it computes them once and
// every consumer reads the var instead of slicing os/args by hand.
func SetCommandLineArgs(args []string) {
	var val vm.Value = vm.NIL
	if len(args) > 0 {
		vs := make([]vm.Value, len(args))
		for i, a := range args {
			vs[i] = vm.String(a)
		}
		val = vm.NewList(vs)
	}
	CoreNS.Lookup("*command-line-args*").(*vm.Var).SetRoot(val)
}

// InstallPersistentStorage binds core/*storage* to the default file-backed
// store for storeID. Failure disables storage with a warning rather than
// aborting startup.
func InstallPersistentStorage(storeID string) {
	store, err := NewDefaultFileStorage(storeID)
	if err != nil {
		fmt.Fprintf(os.Stderr, "warning: storage disabled: %v\n", err)
		return
	}
	if v := LookupCoreVar("*storage*"); v != nil {
		v.SetRoot(vm.NewBoxed(store))
	}
}
