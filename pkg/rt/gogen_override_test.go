/*
 * Copyright (c) 2026 let-go contributors
 * SPDX-License-Identifier: MIT
 */

package rt

import (
	"testing"

	"github.com/nooga/let-go/pkg/vm"
)

// fnVal builds a throwaway NativeFn value for assertions.
func fnVal(t *testing.T) vm.Value {
	t.Helper()
	v, err := vm.NativeFnType.Wrap(func(_ []vm.Value) (vm.Value, error) { return vm.NIL, nil })
	if err != nil {
		t.Fatalf("wrap: %v", err)
	}
	return v
}

// When the target namespace does NOT yet exist, RegisterGoOverrides must
// QUEUE the defs; ApplyGoOverrides drains them onto the ns once it is
// created. This is the bundle-replay-then-blank-import ordering.
func TestRegisterGoOverridesQueuesUntilApply(t *testing.T) {
	const ns = "test-gogen-queue"
	delete(pendingGoOverrides, ns) // isolate from other tests
	fn := fnVal(t)

	RegisterGoOverrides(ns, map[string]vm.Value{"frob": fn})

	if LookupNS(ns) != nil {
		t.Fatalf("precondition: ns %q should not exist yet", ns)
	}
	if pendingGoOverrides[ns]["frob"] != fn {
		t.Fatalf("override should be queued before the ns exists")
	}

	target := vm.NewNamespace(ns)
	ApplyGoOverrides(target)

	if got := target.LookupLocal(vm.Symbol("frob")); got == nil || got.Deref() != fn {
		t.Fatalf("ApplyGoOverrides did not Def the queued override onto the ns")
	}
	if _, still := pendingGoOverrides[ns]; still {
		t.Fatalf("pending overrides for %q should be drained after apply", ns)
	}
}

// The init-order hazard guard: if the namespace ALREADY exists when
// RegisterGoOverrides is called (the lowered package's init() runs AFTER
// postCoreInit already drained an empty queue), the defs must be applied
// IMMEDIATELY rather than queued forever.
func TestRegisterGoOverridesAppliesImmediatelyWhenNSExists(t *testing.T) {
	const ns = "test-gogen-immediate"
	delete(pendingGoOverrides, ns)
	existing := NS(ns) // create/register the namespace up front
	fn := fnVal(t)

	RegisterGoOverrides(ns, map[string]vm.Value{"baz": fn})

	if got := existing.LookupLocal(vm.Symbol("baz")); got == nil || got.Deref() != fn {
		t.Fatalf("override should be applied immediately when the ns already exists")
	}
	if _, queued := pendingGoOverrides[ns]; queued {
		t.Fatalf("nothing should be queued when applied immediately")
	}
}

// A lazily loaded bundled namespace is registered (DefNSBare) long before
// its chunk runs. Overrides registered in that window must wait for the
// load: applied to the bare namespace, they would be redefined by the
// chunk's own defs over its clojure.core refers, with a warning per name.
func TestRegisterGoOverridesQueuesWhileNSNeedsLoad(t *testing.T) {
	const ns = "test-gogen-needs-load"
	delete(pendingGoOverrides, ns)
	bare := DefNSBare(ns)
	MarkNSNeedsLoad(ns)
	t.Cleanup(func() { ClearNSNeedsLoad(ns) })
	fn := fnVal(t)

	RegisterGoOverrides(ns, map[string]vm.Value{"qux": fn})

	if got := bare.LookupLocal(vm.Symbol("qux")); got != nil {
		t.Fatalf("override was applied to a namespace whose chunk has not run")
	}
	if pendingGoOverrides[ns]["qux"] != fn {
		t.Fatalf("override should stay queued until the namespace loads")
	}

	ClearNSNeedsLoad(ns)
	ApplyGoOverrides(bare)
	if got := bare.LookupLocal(vm.Symbol("qux")); got == nil || got.Deref() != fn {
		t.Fatalf("ApplyGoOverrides after the load did not Def the queued override")
	}
}

// Compiled code holds the Var it resolved at load time (a bundle's var
// references are decoded before any override applies), so an override must
// land on that Var, not on a replacement: through the queue and immediately.
func TestGoOverridesKeepTheExistingVar(t *testing.T) {
	for _, tc := range []struct {
		name    string
		install func(ns string, defs map[string]vm.Value)
	}{
		{"queued", func(ns string, defs map[string]vm.Value) {
			delete(pendingGoOverrides, ns)
			pendingGoOverrides[ns] = defs
			ApplyGoOverrides(LookupNS(ns))
		}},
		{"immediate", RegisterGoOverrides},
	} {
		t.Run(tc.name, func(t *testing.T) {
			nsName := "test-gogen-keep-var-" + tc.name
			ns := NS(nsName)
			held := ns.Def("g", vm.Int(1))
			fn := fnVal(t)

			tc.install(nsName, map[string]vm.Value{"g": fn})

			if held.Deref() != fn {
				t.Fatalf("a reference to the existing #'%s/g still sees %v after the override", nsName, held.Deref())
			}
			if got := ns.LookupLocal(vm.Symbol("g")); got != held {
				t.Fatalf("the override replaced #'%s/g with a new Var", nsName)
			}
		})
	}
}

// The core bundle decodes every namespace it holds as stub Vars before any
// lowered package registers, so an override lands on a stub and the
// namespace's chunk replays later, setting each Var's root to the bytecode fn.
// The resolver runs ApplyGoOverrides after that replay, which must put the
// override back on the same Var.
func TestGoOverridesSurviveTheNamespaceChunkReplay(t *testing.T) {
	const nsName = "test-gogen-replay"
	ns := NS(nsName)
	stub := ns.Def("g", vm.NIL)
	fn := fnVal(t)

	RegisterGoOverrides(nsName, map[string]vm.Value{"g": fn})
	stub.SetRoot(vm.Int(1)) // the chunk replay's def of g

	ApplyGoOverrides(ns)

	if stub.Deref() != fn {
		t.Fatalf("#'%s/g is %v after the chunk replay, want the override", nsName, stub.Deref())
	}
	if got := ns.LookupLocal(vm.Symbol("g")); got != stub {
		t.Fatalf("restoring the override replaced #'%s/g with a new Var", nsName)
	}
}

// Only a compiled let-go fn is kept as an override's fallback. A NativeFn in
// the var may be another override instance (registered twice), whose guard
// would call the fallback again and recurse; recording it is the bug.
func TestRecordGoOverrideFallbackKeepsOnlyCompiledFns(t *testing.T) {
	const ns = "test.gogen-fallback"
	compiled := vm.MakeFunc(1, false, nil)
	recordGoOverrideFallback(ns, "f", compiled)
	if got := GoOverrideFallback(ns, "f"); got != compiled {
		t.Fatalf("fallback = %v, want the compiled fn", got)
	}
	native := vm.NewCtxNativeFn("f", func(*vm.ExecContext, []vm.Value) (vm.Value, error) { return vm.NIL, nil })
	recordGoOverrideFallback(ns, "f", native)
	if got := GoOverrideFallback(ns, "f"); got != compiled {
		t.Fatalf("a NativeFn replaced the recorded fallback: got %v", got)
	}
	recordGoOverrideFallback(ns, "g", native)
	if got := GoOverrideFallback(ns, "g"); got != nil {
		t.Fatalf("a NativeFn was recorded as a fallback: %v", got)
	}
}

// While its namespace's first load runs, a def of an overridden name binds
// the override and keeps the compiled fn as the override's fallback (#1183),
// so a value the chunk captures afterwards holds the native fn. Outside a
// load (a namespace entered with in-ns at the REPL, or a load that failed and
// never drained), for another name, for a value that is not a compiled fn,
// and once ApplyGoOverrides has drained the namespace, the def binds what it
// is given.
func TestDefRootOverrideBindsOnlyDuringItsNamespacesFirstLoad(t *testing.T) {
	const ns = "test.gogen-defroot"
	reset := func() {
		delete(pendingGoOverrides, ns)
		delete(installedGoOverrides, ns)
		publishPendingGoOverrides()
		goOverrideFallbacksMu.Lock()
		delete(goOverrideFallbacks, ns)
		goOverrideFallbacksMu.Unlock()
		takeGoOverrideClaims(ns)
	}
	reset()
	t.Cleanup(reset)
	if LookupNS(ns) != nil {
		t.Fatalf("precondition: ns %q should not exist yet", ns)
	}
	override := vm.NewCtxNativeFn("work", func(*vm.ExecContext, []vm.Value) (vm.Value, error) { return vm.NIL, nil })
	RegisterGoOverrides(ns, map[string]vm.Value{"work": override})
	if vm.DefRootHook == nil {
		t.Fatalf("RegisterGoOverrides did not set vm.DefRootHook")
	}
	target := vm.NewNamespace(ns)
	work := target.Def("work", vm.NIL)
	other := target.Def("other", vm.NIL)
	compiled := vm.MakeFunc(1, false, nil)

	if got := defRootOverride(work, compiled); got != compiled {
		t.Fatalf("outside a load (in-ns at the REPL): got %v, want the compiled fn", got)
	}

	end := BeginGoOverrideLoad(ns)
	if got := defRootOverride(work, compiled); got != override {
		t.Fatalf("during the load: got %v, want the override", got)
	}
	if got := GoOverrideFallback(ns, "work"); got != compiled {
		t.Fatalf("fallback = %v, want the compiled fn the def was given", got)
	}
	if got := defRootOverride(work, vm.MakeInt(7)); got != vm.MakeInt(7) {
		t.Fatalf("a non-fn value was replaced: got %v", got)
	}
	if got := defRootOverride(other, compiled); got != compiled {
		t.Fatalf("a name with no override was replaced: got %v", got)
	}
	end()

	// The load failed: its override is still pending, but the window closed.
	fixed := vm.MakeFunc(1, false, nil)
	if got := defRootOverride(work, fixed); got != fixed {
		t.Fatalf("a REPL def after a failed load: got %v, want the fn it was given", got)
	}

	end = BeginGoOverrideLoad(ns)
	if got := defRootOverride(work, compiled); got != override {
		t.Fatalf("during the retried load: got %v, want the override", got)
	}
	end()
	work.SetRoot(override)
	ApplyGoOverrides(target)
	end = BeginGoOverrideLoad(ns)
	defer end()
	redef := vm.MakeFunc(1, false, nil)
	if got := defRootOverride(work, redef); got != redef {
		t.Fatalf("after the namespace drained: got %v, want the fn it was given", got)
	}
}

// def and set! both write through OP_SET_VAR, so the hook binds the override
// only for the first compiled fn a load stores into the var, the
// namespace's own def. A set! later in the same load keeps the fn it was
// given, so code the chunk runs afterwards calls it as on the VM, and
// ApplyGoOverrides then leaves the var as the chunk left it.
func TestDefRootOverrideLetsALaterSetBangStand(t *testing.T) {
	const ns = "test.gogen-defroot-set"
	reset := func() {
		delete(pendingGoOverrides, ns)
		delete(installedGoOverrides, ns)
		publishPendingGoOverrides()
		goOverrideFallbacksMu.Lock()
		delete(goOverrideFallbacks, ns)
		goOverrideFallbacksMu.Unlock()
		takeGoOverrideClaims(ns)
	}
	reset()
	t.Cleanup(reset)
	override := vm.NewCtxNativeFn("greet", func(*vm.ExecContext, []vm.Value) (vm.Value, error) { return vm.NIL, nil })
	RegisterGoOverrides(ns, map[string]vm.Value{"greet": override})
	target := vm.NewNamespace(ns)
	greet := target.Def("greet", vm.NIL)
	compiled := vm.MakeFunc(1, false, nil)
	replacement := vm.MakeFunc(1, false, nil)

	end := BeginGoOverrideLoad(ns)
	if got := defRootOverride(greet, compiled); got != override {
		t.Fatalf("the def: got %v, want the override", got)
	}
	greet.SetRoot(override)
	if got := defRootOverride(greet, replacement); got != replacement {
		t.Fatalf("a set! after the def: got %v, want the fn it was given", got)
	}
	greet.SetRoot(replacement)
	end()

	ApplyGoOverrides(target)
	if got := greet.Deref(); got != replacement {
		t.Fatalf("after the load: var holds %v, want the set! value", got)
	}
	if _, ok := installedGoOverrides[ns]["greet"]; ok {
		t.Fatalf("the override was recorded as installed, so a reload would put it back")
	}
}
