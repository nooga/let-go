/*
 * Copyright (c) 2026 let-go contributors
 * SPDX-License-Identifier: MIT
 */

package rt

import (
	"reflect"
	"strings"
	"testing"

	"github.com/nooga/let-go/pkg/bytecode"
	"github.com/nooga/let-go/pkg/vm"
)

// TestLoadProgramNamespacesDrainsOverrides checks the #425 program-load
// helper: a pending RegisterGoOverrides entry is drained after the ns chunk
// runs, so the Var holds the native fn.
func TestLoadProgramNamespacesDrainsOverrides(t *testing.T) {
	const nsName = "entryframetest"

	nsMu.Lock()
	delete(nsRegistry, nsName)
	delete(pendingGoOverrides, nsName)
	nsMu.Unlock()

	native, err := vm.NativeFnType.Wrap(func(args []vm.Value) (vm.Value, error) {
		return vm.Int(42), nil
	})
	if err != nil {
		t.Fatalf("wrap native: %v", err)
	}
	// Queue while the ns does not exist — stays pending.
	RegisterGoOverrides(nsName, map[string]vm.Value{"answer": native})

	// Materialize the ns AFTER queueing so the pending entry survives.
	_ = DefNSBare(nsName)

	consts := vm.NewConsts()
	idx := consts.Intern(vm.NIL)
	chunk := vm.NewCodeChunk(consts)
	chunk.Append(vm.OP_LOAD_CONST)
	chunk.Append32(idx)
	chunk.Append(vm.OP_RETURN)
	chunk.SetMaxStack(1)
	unit := &bytecode.ExecUnit{
		NSOrder:  []string{nsName},
		NSChunks: map[string]*vm.CodeChunk{nsName: chunk},
	}
	unit.MainChunk = chunk

	if err := LoadProgramNamespaces(unit); err != nil {
		t.Fatalf("LoadProgramNamespaces: %v", err)
	}

	ns := LookupNS(nsName)
	if ns == nil {
		t.Fatal("namespace missing after load")
	}
	v := ns.LookupLocal(vm.Symbol("answer"))
	if v == nil {
		t.Fatal("answer var missing — override did not apply")
	}
	got, err := v.Deref().(vm.Fn).Invoke(nil)
	if err != nil {
		t.Fatalf("invoke: %v", err)
	}
	if got != vm.Int(42) {
		t.Fatalf("got %v, want 42", got)
	}
}

func TestRunProgramMainChunkNoopWhenAlreadyLoaded(t *testing.T) {
	const nsName = "entryframemain"
	nsMu.Lock()
	delete(nsRegistry, nsName)
	nsMu.Unlock()
	_ = DefNSBare(nsName)

	consts := vm.NewConsts()
	idx := consts.Intern(vm.NIL)
	chunk := vm.NewCodeChunk(consts)
	chunk.Append(vm.OP_LOAD_CONST)
	chunk.Append32(idx)
	chunk.Append(vm.OP_RETURN)
	chunk.SetMaxStack(1)
	unit := &bytecode.ExecUnit{
		NSOrder:   []string{nsName},
		NSChunks:  map[string]*vm.CodeChunk{nsName: chunk},
		MainChunk: chunk,
	}
	if err := LoadProgramNamespaces(unit); err != nil {
		t.Fatalf("load: %v", err)
	}
	// Must not re-run (would be a no-op on empty chunk either way, but the
	// contract is what the native-entry fallback relies on).
	if err := RunProgramMainChunk(unit); err != nil {
		t.Fatalf("RunProgramMainChunk: %v", err)
	}
}

// mkLogChunk builds a chunk that invokes logFn with a single label arg, so a
// replay leaves an observable, ordered trace of which chunks ran.
func mkLogChunk(logFn vm.Value, label vm.Value) *vm.CodeChunk {
	consts := vm.NewConsts()
	fnIdx := consts.Intern(logFn)
	argIdx := consts.Intern(label)
	chunk := vm.NewCodeChunk(consts)
	chunk.Append(vm.OP_LOAD_CONST)
	chunk.Append32(fnIdx)
	chunk.Append(vm.OP_LOAD_CONST)
	chunk.Append32(argIdx)
	chunk.Append(vm.OP_INVOKE)
	chunk.Append32(1)
	chunk.Append(vm.OP_RETURN)
	chunk.SetMaxStack(2)
	return chunk
}

func valStrings(vs []vm.Value) []string {
	out := make([]string, len(vs))
	for i, v := range vs {
		out[i] = string(v.(vm.String))
	}
	return out
}

// TestInvokeProgramEntryUsesSelectedNamespace pins the #425 VM-fallback
// contract: the compiler-selected namespace owns the entry lookup. A competing
// -main in another namespace must not steal the call via CurrentNS or a
// registry sweep.
func TestInvokeProgramEntryUsesSelectedNamespace(t *testing.T) {
	const (
		nsWant  = "entryns.want"
		nsOther = "entryns.other"
	)
	for _, name := range []string{nsWant, nsOther} {
		nsMu.Lock()
		delete(nsRegistry, name)
		nsMu.Unlock()
		_ = DefNSBare(name)
	}

	var got string
	wantFn, err := vm.NativeFnType.Wrap(func(args []vm.Value) (vm.Value, error) {
		got = "want"
		return vm.NIL, nil
	})
	if err != nil {
		t.Fatalf("wrap want: %v", err)
	}
	otherFn, err := vm.NativeFnType.Wrap(func(args []vm.Value) (vm.Value, error) {
		got = "other"
		return vm.NIL, nil
	})
	if err != nil {
		t.Fatalf("wrap other: %v", err)
	}
	LookupNS(nsWant).Def("-main", wantFn)
	LookupNS(nsOther).Def("-main", otherFn)

	savedNS := CurrentNS.Deref()
	defer CurrentNS.SetRoot(savedNS)
	// Point CurrentNS at the competing namespace — the old global search would
	// prefer this. The selected-namespace path must ignore it.
	CurrentNS.SetRoot(LookupNS(nsOther))

	ec := vm.NewExecContext()
	got = ""
	if err := InvokeProgramEntry(ec, nsWant, "-main", nil); err != nil {
		t.Fatalf("InvokeProgramEntry: %v", err)
	}
	if got != "want" {
		t.Fatalf("invoked %q, want selected namespace's -main", got)
	}

	if err := InvokeProgramEntry(ec, "", "-main", nil); err == nil {
		t.Fatal("empty namespace: expected error")
	}
	if err := InvokeProgramEntry(ec, "entryns.missing", "-main", nil); err == nil {
		t.Fatal("missing namespace: expected error")
	}
}

// TestRunExecUnitReplayOrderAndMainOnce pins the observable contract of
// RunExecUnit after the #425 refactor onto LoadProgramNamespaces +
// RunProgramMainChunk: every NSOrder chunk runs in order, and the main chunk
// runs exactly once — whether it is a distinct chunk (runs last) or aliases a
// namespace chunk (runs in place, not a second time).
func TestRunExecUnitReplayOrderAndMainOnce(t *testing.T) {
	var log []vm.Value
	logFn, err := vm.NativeFnType.Wrap(func(args []vm.Value) (vm.Value, error) {
		log = append(log, args[0])
		return vm.NIL, nil
	})
	if err != nil {
		t.Fatalf("wrap native: %v", err)
	}

	nsA := mkLogChunk(logFn, vm.String("A"))
	nsB := mkLogChunk(logFn, vm.String("B"))

	t.Run("separate main chunk runs last", func(t *testing.T) {
		log = nil
		unit := &bytecode.ExecUnit{
			NSOrder:   []string{"nsA", "nsB"},
			NSChunks:  map[string]*vm.CodeChunk{"nsA": nsA, "nsB": nsB},
			MainChunk: mkLogChunk(logFn, vm.String("main")),
		}
		if err := RunExecUnit(unit); err != nil {
			t.Fatalf("RunExecUnit: %v", err)
		}
		if got, want := valStrings(log), []string{"A", "B", "main"}; !reflect.DeepEqual(got, want) {
			t.Fatalf("got %v, want %v", got, want)
		}
	})

	t.Run("main aliasing a namespace chunk runs exactly once", func(t *testing.T) {
		log = nil
		unit := &bytecode.ExecUnit{
			NSOrder:   []string{"nsA", "nsB"},
			NSChunks:  map[string]*vm.CodeChunk{"nsA": nsA, "nsB": nsB},
			MainChunk: nsB, // MainChunk IS the last ns chunk
		}
		if err := RunExecUnit(unit); err != nil {
			t.Fatalf("RunExecUnit: %v", err)
		}
		// nsB must not run a second time as "the main chunk".
		if got, want := valStrings(log), []string{"A", "B"}; !reflect.DeepEqual(got, want) {
			t.Fatalf("got %v, want %v (main chunk double-ran)", got, want)
		}
	})
}

// A single-file program has no namespace table: its namespace arrives only as
// unit.MainChunk, whose ns form enters it. Overrides its lowered package queued
// (lambda-lifted fns among them) must be installed once that chunk has run, and
// for that namespace only: one that exists only as decode stubs still has its
// own chunk to run, and a replay after a drain would overwrite the overrides
// with bytecode.
func TestRunProgramMainChunkDrainsOnlyTheNamespaceItDefines(t *testing.T) {
	const (
		mainNS = "entryframesinglefile"
		stubNS = "entryframesinglefile.later"
	)
	nsMu.Lock()
	for _, name := range []string{mainNS, stubNS} {
		delete(nsRegistry, name)
		delete(pendingGoOverrides, name)
	}
	nsMu.Unlock()
	prev := CurrentNS.Deref()
	defer CurrentNS.SetRoot(prev)

	native, err := vm.NativeFnType.Wrap(func(args []vm.Value) (vm.Value, error) {
		return vm.Int(7), nil
	})
	if err != nil {
		t.Fatalf("wrap native: %v", err)
	}
	RegisterGoOverrides(mainNS, map[string]vm.Value{"lifted": native})
	RegisterGoOverrides(stubNS, map[string]vm.Value{"lifted": native})
	_ = DefNSBare(mainNS) // decode stubs for the chunk's own vars
	_ = DefNSBare(stubNS) // decode stubs for a namespace the program only refers to

	inNS := CoreNS.Lookup("in-ns").(*vm.Var).Deref()
	unit := &bytecode.ExecUnit{MainChunk: mkLogChunk(inNS, vm.Symbol(mainNS))}

	if err := LoadProgramNamespaces(unit); err != nil {
		t.Fatalf("LoadProgramNamespaces: %v", err)
	}
	if err := RunProgramMainChunk(unit); err != nil {
		t.Fatalf("RunProgramMainChunk: %v", err)
	}
	v := LookupNS(mainNS).LookupLocal(vm.Symbol("lifted"))
	if v == nil {
		t.Fatal("lifted var missing: the single-file program's overrides were never installed")
	}
	if got, err := v.Deref().(vm.Fn).Invoke(nil); err != nil || got != vm.Int(7) {
		t.Fatalf("lifted: got %v, %v; want 7", got, err)
	}
	if LookupNS(stubNS).LookupLocal(vm.Symbol("lifted")) != nil {
		t.Fatalf("%s: override installed although the namespace exists only as decode stubs", stubNS)
	}
	if pendingGoOverrides[stubNS] == nil {
		t.Fatalf("%s: override no longer pending; its chunk has not run", stubNS)
	}
}

// ProgramEntryTakesArgv classifies an entry by the binding vector in its
// :arglists, not by its Fn, which for a lowered override says nothing about
// the source arity.
func TestProgramEntryTakesArgv(t *testing.T) {
	const nsName = "entryframeargv"
	nsMu.Lock()
	delete(nsRegistry, nsName)
	nsMu.Unlock()
	ns := DefNSBare(nsName)

	sym := func(names ...string) vm.Value {
		vs := make([]vm.Value, len(names))
		for i, n := range names {
			vs[i] = vm.Symbol(n)
		}
		return vm.NewArrayVector(vs)
	}
	variadicNative, err := vm.NativeFnType.Wrap(func(args []vm.Value) (vm.Value, error) { return vm.NIL, nil })
	if err != nil {
		t.Fatalf("wrap native: %v", err)
	}
	for _, tc := range []struct {
		name     string
		arglists []vm.Value
		argv     bool
		wantErr  bool
	}{
		{"none", []vm.Value{sym()}, false, false},
		{"argv", []vm.Value{sym("argv")}, true, false},
		{"variadic", []vm.Value{sym("&", "args")}, false, false},
		{"two", []vm.Value{sym("a", "b")}, false, true},
		{"fixed-and-rest", []vm.Value{sym("a", "&", "r")}, false, true},
		{"multi", []vm.Value{sym(), sym("a")}, false, true},
		{"no-arglists", nil, false, true},
	} {
		v := ns.Def(tc.name, variadicNative)
		if tc.arglists != nil {
			v.SetMeta(vm.NewMap([]vm.Value{vm.Keyword("arglists"), vm.NewList(tc.arglists)}))
		}
		argv, err := ProgramEntryTakesArgv(nsName, tc.name)
		if (err != nil) != tc.wantErr || argv != tc.argv {
			t.Errorf("%s: got argv=%v err=%v, want argv=%v err=%v", tc.name, argv, err, tc.argv, tc.wantErr)
		}
	}
	if _, err := ProgramEntryTakesArgv(nsName, "missing"); err == nil {
		t.Error("missing entry: want an error")
	}
	// An entry made with def and fn has no :arglists; the error says what to do.
	if _, err := ProgramEntryTakesArgv(nsName, "no-arglists"); err == nil || !strings.Contains(err.Error(), "define it with defn") {
		t.Errorf("no-arglists: got %v, want an error that says to define it with defn", err)
	}
}

// LoadProgramDependencies leaves the main chunk to RunMainChunk, even when the
// main namespace is in NSOrder, so a failure there is the caller's to report.
func TestLoadProgramDependenciesSkipsMainChunk(t *testing.T) {
	consts := vm.NewConsts()
	ran := 0
	counter, err := vm.NativeFnType.Wrap(func(args []vm.Value) (vm.Value, error) {
		ran++
		return vm.NIL, nil
	})
	if err != nil {
		t.Fatalf("wrap native: %v", err)
	}
	main := vm.NewCodeChunk(consts)
	main.Append(vm.OP_LOAD_CONST)
	main.Append32(consts.Intern(counter))
	main.Append(vm.OP_INVOKE)
	main.Append32(0)
	main.Append(vm.OP_RETURN)
	main.SetMaxStack(1)
	dep := vm.NewCodeChunk(consts)
	dep.Append(vm.OP_LOAD_CONST)
	dep.Append32(consts.Intern(vm.NIL))
	dep.Append(vm.OP_RETURN)
	dep.SetMaxStack(1)
	unit := &bytecode.ExecUnit{
		NSOrder:   []string{"entryframedep", "entryframemain2"},
		NSChunks:  map[string]*vm.CodeChunk{"entryframedep": dep, "entryframemain2": main},
		MainChunk: main,
	}
	if err := LoadProgramDependencies(unit); err != nil {
		t.Fatalf("LoadProgramDependencies: %v", err)
	}
	if ran != 0 {
		t.Fatalf("main chunk ran %d times during dependency load, want 0", ran)
	}
	if err := RunMainChunk(unit); err != nil {
		t.Fatalf("RunMainChunk: %v", err)
	}
	if ran != 1 {
		t.Fatalf("main chunk ran %d times after RunMainChunk, want 1", ran)
	}
}
