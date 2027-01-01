/*
 * Copyright (c) 2026 let-go contributors
 * SPDX-License-Identifier: MIT
 */

package rt

import (
	"fmt"
	"sync"
	"sync/atomic"

	"github.com/nooga/let-go/pkg/vm"
)

// Go-native overrides for generated IR-stack namespaces.
//
// A Go-lowered package's init() registers its defns here. While a namespace's
// chunk first runs (bytecode replay or source compile, inside
// BeginGoOverrideLoad), each def of an overridden name binds the native fn in
// place of the bytecode fn it built (defRootOverride), so a value the chunk
// captures later, such as (def effect {:draw work}), holds the native fn. When
// the load finishes the host drains the pending overrides for that namespace,
// which installs any the chunk never defined.
//
// Without any registrations (no gogen_ir build tag, no generated packages
// imported), the maps stay empty and the hook is a single map lookup.

var pendingGoOverrides = map[string]map[string]vm.Value{}

// readyNS returns the namespace only once its definitions have run. A lazily
// loaded bundled namespace exists from startup (DefNSBare) but stays
// NSNeedsLoad until it is required; until then it counts as not loaded, so
// its overrides queue and the load's ApplyGoOverrides installs them.
func readyNS(name string) *vm.Namespace {
	if NSNeedsLoad(name) {
		return nil
	}
	return LookupNS(name)
}

// RegisterGoOverrides queues a set of name → NativeFn bindings. If the
// target namespace is already loaded (see readyNS), the defs are applied
// immediately (the host has already finished bundle replay); otherwise
// they sit in pendingGoOverrides until ApplyGoOverrides drains them.
//
// Init-order hazard this guards against: pkg/compiler's init() replays
// the core bundle and calls ApplyGoOverrides(coreNS) BEFORE the blank-
// imported lowered packages in main get to run their own init(). Without
// the immediate-apply path here, every override registered after that
// point would sit in the queue forever — the queue would be drained
// once when empty, then filled and never re-drained. Symptom is the
// dispatch counters reporting zero and `(reduce + (range 1000))` going
// through bytecode dispatch even with -tags gogen_ir + all the blank
// imports wired up.
func RegisterGoOverrides(nsName string, defs map[string]vm.Value) {
	if len(defs) == 0 {
		return
	}
	// Registration runs from the lowered packages' init(), before any code
	// executes a def, so this write races nothing.
	vm.DefRootHook = defRootOverride
	if ns := readyNS(nsName); ns != nil {
		for name, fn := range defs {
			installGoOverride(ns, name, fn)
		}
		return
	}
	existing := pendingGoOverrides[nsName]
	if existing == nil {
		existing = make(map[string]vm.Value, len(defs))
		pendingGoOverrides[nsName] = existing
	}
	for k, v := range defs {
		existing[k] = v
	}
	publishPendingGoOverrides()
}

// installedGoOverrides holds every override installed so far, by namespace,
// so that ApplyGoOverrides can put them back after the namespace loads again.
// The core bundle decodes every namespace it holds up front, as stub Vars, so
// an override registered at init lands on a stub; the namespace's chunk
// replays later, on demand, and its `def`s set each Var's root to the
// bytecode fn. ApplyGoOverrides runs after that replay and restores these.
var installedGoOverrides = map[string]map[string]vm.Value{}

// installGoOverride makes fn the value of ns/name and records it in
// installedGoOverrides. An existing Var keeps its identity and takes fn as
// its root: code compiled before the override (a bundle decodes its var
// references up front) holds that Var, and ns.Def would replace it with a new
// one the compiled code never reads. A name with no Var yet is defined as
// usual.
func installGoOverride(ns *vm.Namespace, name string, fn vm.Value) {
	installed := installedGoOverrides[ns.Name()]
	if installed == nil {
		installed = map[string]vm.Value{}
		installedGoOverrides[ns.Name()] = installed
	}
	installed[name] = fn
	v := ns.LookupLocal(vm.Symbol(name))
	if v == nil {
		ns.Def(name, fn)
		return
	}
	if nf, ok := fn.(*vm.NativeFn); ok {
		nf.SetName(name)
	}
	recordGoOverrideFallback(ns.Name(), name, v.Deref())
	v.SetRoot(fn)
}

// goOverrideFallbacks holds, by namespace and name, the fn each override
// replaced: the bytecode fn the namespace's own def produced. A lowered fn
// with typed params is registered behind a guard that checks each argument's
// runtime type; when one doesn't match, the guard calls this fn instead, so
// the override behaves as the bytecode does for every argument.
//
// Rejected calls read it from any goroutine while a namespace loading on
// another goroutine may write it, hence the lock.
var (
	goOverrideFallbacksMu sync.RWMutex
	goOverrideFallbacks   = map[string]map[string]vm.Fn{}
)

// recordGoOverrideFallback keeps prev as the fallback for nsName/name when it
// is a compiled let-go fn. Anything else the var may hold is not the bytecode:
// another override's NativeFn (registered twice, or by a second package),
// whose guard would call back here and loop, or a native fn bound by hand.
func recordGoOverrideFallback(nsName, name string, prev vm.Value) {
	var fn vm.Fn
	switch f := prev.(type) {
	case *vm.Func:
		fn = f
	case *vm.Closure:
		fn = f
	default:
		return
	}
	goOverrideFallbacksMu.Lock()
	defer goOverrideFallbacksMu.Unlock()
	fallbacks := goOverrideFallbacks[nsName]
	if fallbacks == nil {
		fallbacks = map[string]vm.Fn{}
		goOverrideFallbacks[nsName] = fallbacks
	}
	fallbacks[name] = fn
}

// CallGoOverrideFallback calls the fn the override of nsName/name replaced
// with args, for a guarded override whose arguments didn't match its typed
// signature.
func CallGoOverrideFallback(ec *vm.ExecContext, nsName, name string, args []vm.Value) (vm.Value, error) {
	fb := GoOverrideFallback(nsName, name)
	// Not reached by a lowered defn: its namespace's own def records the
	// bytecode fn (defRootOverride), and an override installed after the
	// chunk ran finds the bytecode fn on the var (installGoOverride). The
	// error covers an override registered for a var nothing defined.
	if fb == nil {
		return vm.NIL, fmt.Errorf("%s/%s: arguments don't match its lowered signature, and there is no bytecode fn to call instead", nsName, name)
	}
	return ec.Invoke(fb, args)
}

// GoOverrideFallback returns the fn the override of nsName/name replaced, or
// nil when there was none (the override defined the var itself).
func GoOverrideFallback(nsName, name string) vm.Fn {
	goOverrideFallbacksMu.RLock()
	defer goOverrideFallbacksMu.RUnlock()
	return goOverrideFallbacks[nsName][name]
}

// loadingGoOverrideNS counts, by namespace, the loads in progress that
// opened a window with BeginGoOverrideLoad. Copied on write, like
// armedGoOverrides; nil when no load is open.
var (
	loadingGoOverrideNSMu sync.Mutex
	loadingGoOverrideNS   atomic.Pointer[map[string]int]
)

// BeginGoOverrideLoad marks nsName's chunk as running, so its own defs of
// overridden names bind the native fns (defRootOverride), and returns the
// func that ends the mark. Call it around running the chunk and call the
// returned func whether or not the chunk fails: a failed load must not leave
// a later REPL def of the same name bound to the override. A load path that
// does not call it keeps the old order, where ApplyGoOverrides swaps the
// overrides in after the chunk.
func BeginGoOverrideLoad(nsName string) (end func()) {
	if armedGoOverrides.Load() == nil {
		return func() {}
	}
	adjustGoOverrideLoad(nsName, 1)
	return func() { adjustGoOverrideLoad(nsName, -1) }
}

func adjustGoOverrideLoad(nsName string, delta int) {
	loadingGoOverrideNSMu.Lock()
	defer loadingGoOverrideNSMu.Unlock()
	next := map[string]int{}
	if cur := loadingGoOverrideNS.Load(); cur != nil {
		for k, v := range *cur {
			next[k] = v
		}
	}
	// An outermost load starts with no claims: a load that failed before its
	// ApplyGoOverrides must not leave its claims to a retry (defRootOverride).
	if delta > 0 && next[nsName] == 0 {
		goOverrideClaimsMu.Lock()
		delete(goOverrideClaims, nsName)
		goOverrideClaimsMu.Unlock()
	}
	if next[nsName] += delta; next[nsName] <= 0 {
		delete(next, nsName)
	}
	if len(next) == 0 {
		loadingGoOverrideNS.Store(nil)
		return
	}
	loadingGoOverrideNS.Store(&next)
}

// armedGoOverrides is a copy of pendingGoOverrides for defRootOverride, which
// runs on whichever goroutine executes a def or set! and so reads it without
// a lock. Republished whenever pendingGoOverrides changes; nil when it is
// empty. The inner maps are never written after they are published.
var armedGoOverrides atomic.Pointer[map[string]map[string]vm.Value]

func publishPendingGoOverrides() {
	if len(pendingGoOverrides) == 0 {
		armedGoOverrides.Store(nil)
		return
	}
	snap := make(map[string]map[string]vm.Value, len(pendingGoOverrides))
	for ns, defs := range pendingGoOverrides {
		cp := make(map[string]vm.Value, len(defs))
		for name, fn := range defs {
			cp[name] = fn
		}
		snap[ns] = cp
	}
	armedGoOverrides.Store(&snap)
}

// goOverrideClaims records, by namespace and name, the overrides
// defRootOverride bound during the namespace's current load, so that each is
// bound once and ApplyGoOverrides can tell whether the namespace reassigned
// the var afterwards. Cleared when an outermost load of the namespace begins
// and when ApplyGoOverrides drains it.
var (
	goOverrideClaimsMu sync.Mutex
	goOverrideClaims   = map[string]map[string]bool{}
)

// claimGoOverride marks nsName/name as bound in this load and reports whether
// it was unclaimed until now.
func claimGoOverride(nsName, name string) bool {
	goOverrideClaimsMu.Lock()
	defer goOverrideClaimsMu.Unlock()
	claims := goOverrideClaims[nsName]
	if claims == nil {
		claims = map[string]bool{}
		goOverrideClaims[nsName] = claims
	}
	if claims[name] {
		return false
	}
	claims[name] = true
	return true
}

// takeGoOverrideClaims removes and returns nsName's claims.
func takeGoOverrideClaims(nsName string) map[string]bool {
	goOverrideClaimsMu.Lock()
	defer goOverrideClaimsMu.Unlock()
	claims := goOverrideClaims[nsName]
	delete(goOverrideClaims, nsName)
	return claims
}

// defRootOverride is vm.DefRootHook. While v's namespace is loading
// (BeginGoOverrideLoad) and its override is still pending, that is, before
// the namespace's first load has drained it, the first compiled fn stored
// into the var is the namespace's own def: it is kept as the override's
// fallback, and the native fn is stored instead. def and set! both write
// through OP_SET_VAR, so a later write of the same name in that load, such as
// (set! greet (fn ...)) after (defn greet ...), binds what it is given, as on
// the VM. So does any other write, such as a REPL redefinition or
// alter-var-root, and anything that is not a compiled fn.
func defRootOverride(v *vm.Var, val vm.Value) vm.Value {
	armed := armedGoOverrides.Load()
	if armed == nil {
		return val
	}
	loading := loadingGoOverrideNS.Load()
	if loading == nil || (*loading)[v.NS()] == 0 {
		return val
	}
	fn := (*armed)[v.NS()][v.VarName()]
	if fn == nil {
		return val
	}
	switch val.(type) {
	case *vm.Func, *vm.Closure:
	default:
		return val
	}
	if !claimGoOverride(v.NS(), v.VarName()) {
		return val
	}
	recordGoOverrideFallback(v.NS(), v.VarName(), val)
	if nf, ok := fn.(*vm.NativeFn); ok {
		nf.SetName(v.VarName())
	}
	return fn
}

// ApplyGoOverrides installs any pending overrides for ns, then puts back every
// override already installed on it, replacing whatever the bytecode or source
// load that just finished produced. No-op for a namespace with no overrides.
func ApplyGoOverrides(ns *vm.Namespace) {
	if ns == nil {
		return
	}
	claims := takeGoOverrideClaims(ns.Name())
	if defs := pendingGoOverrides[ns.Name()]; defs != nil {
		for name, fn := range defs {
			// The load bound fn at its def and something in the namespace
			// then assigned the var again: keep that value, as the VM does,
			// and leave the name out of installedGoOverrides so a reload
			// does not put the override back over it either.
			if claims[name] {
				if v := ns.LookupLocal(vm.Symbol(name)); v != nil && v.Deref() != fn {
					continue
				}
			}
			installGoOverride(ns, name, fn)
		}
		delete(pendingGoOverrides, ns.Name())
		publishPendingGoOverrides()
	}
	for name, fn := range installedGoOverrides[ns.Name()] {
		if v := ns.LookupLocal(vm.Symbol(name)); v == nil || v.Deref() != fn {
			installGoOverride(ns, name, fn)
		}
	}
	if names := pendingNativeMultiFns[ns.Name()]; names != nil {
		freezeNativeMultiFns(ns, names)
		delete(pendingNativeMultiFns, ns.Name())
	}
}

// Native-baked multimethods (gogen_ir): a lowered package emitting native
// type-switch dispatch arms registers its multifn names here so the runtime
// can freeze them as the native baseline once the namespace finishes loading
// — i.e. after bytecode replay has created the multifn var and applied every
// build-time defmethod. A later defmethod then replaces the var with an
// unfrozen MultiFn, and the generated guard falls back to runtime dispatch.
var pendingNativeMultiFns = map[string][]string{}

// RegisterNativeMultiFns queues multimethod names whose native dispatch arms
// must be frozen for ns. If ns has already finished loading, the multifns are
// frozen immediately (the immediate-apply path RegisterGoOverrides also uses);
// otherwise they wait for ApplyGoOverrides.
func RegisterNativeMultiFns(nsName string, names []string) {
	if len(names) == 0 {
		return
	}
	if ns := readyNS(nsName); ns != nil {
		freezeNativeMultiFns(ns, names)
		return
	}
	pendingNativeMultiFns[nsName] = append(pendingNativeMultiFns[nsName], names...)
}

// freezeNativeMultiFns marks each named var's MultiFn value as the native
// baseline. Names that are absent or not bound to a MultiFn are skipped — the
// generated guard treats a non-MultiFn / unfrozen value as "use runtime
// dispatch", so a miss is safe, never incorrect.
func freezeNativeMultiFns(ns *vm.Namespace, names []string) {
	for _, name := range names {
		v := ns.LookupLocal(vm.Symbol(name))
		if v == nil {
			continue
		}
		if mm, ok := v.Deref().(*vm.MultiFn); ok {
			mm.FreezeNative()
		}
	}
}
