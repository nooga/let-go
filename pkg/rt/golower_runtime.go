/*
 * Copyright (c) 2026 let-go contributors
 * SPDX-License-Identifier: MIT
 */

package rt

import (
	"fmt"

	"github.com/nooga/let-go/pkg/vm"
)

type invoker interface {
	Invoke([]vm.Value) (vm.Value, error)
}

// InternVar interns (LookupOrAdd) a Var by namespace and symbol name, creating
// the namespace and/or the var if absent, and returns it. Used by gogen-lowered
// `def` forms, which must CREATE the var at runtime — unlike LookupVar, which
// only resolves an already-existing one (returning nil otherwise).
func InternVar(nsName, symName string) *vm.Var {
	ns := NS(nsName)
	v := ns.LookupOrAdd(vm.Symbol(symName))
	out, _ := v.(*vm.Var)
	return out
}

// ApplyVarMeta applies def metadata to v exactly as the bytecode defCompiler
// does: it sets the var's meta map, then mirrors the :dynamic / :private flags
// onto the Var. Shared by build-time def lowering (the apply-def-meta! builtin)
// and gogen-lowered `def` forms so both paths reproduce defCompiler's var setup
// (docstrings, type hints, ^:dynamic / ^:private). A nil/NIL meta is a no-op.
func ApplyVarMeta(v *vm.Var, meta vm.Value) {
	if v == nil || meta == nil || meta == vm.NIL {
		return
	}
	if pairs, ok := meta.(vm.DefMetaPairs); ok {
		v.SetMetaPairs(meta)
		seenDynamic, seenPrivate := false, false
		for i := len(pairs) - 2; i >= 0; i -= 2 {
			key, ok := pairs[i].(vm.Keyword)
			if !ok {
				continue
			}
			value := pairs[i+1]
			switch key {
			case vm.Keyword("dynamic"):
				if !seenDynamic {
					seenDynamic = true
					if vm.IsTruthy(value) {
						v.SetDynamic()
					}
				}
			case vm.Keyword("private"):
				if !seenPrivate {
					seenPrivate = true
					if vm.IsTruthy(value) {
						v.SetPrivate()
					}
				}
			}
			if seenDynamic && seenPrivate {
				break
			}
		}
	} else {
		v.SetMeta(meta)
		if m, ok := meta.(interface {
			ValueAt(vm.Value) vm.Value
		}); ok {
			if vm.IsTruthy(m.ValueAt(vm.Keyword("dynamic"))) {
				v.SetDynamic()
			}
			if vm.IsTruthy(m.ValueAt(vm.Keyword("private"))) {
				v.SetPrivate()
			}
		}
	}
	attachVarNSMeta(v)
}

// attachVarNSMeta assocs :ns — the namespace OBJECT, as Clojure's def
// attaches it (spec 4.4) — onto v's metadata, derived from the Var's own
// NSRef() rather than from the meta argument. A *vm.Namespace has no bundle
// constant encoding (pkg/bytecode/encoder.go has no case for it), so baking
// :ns into the compiled apply-def-meta! constant would break `make generate`
// for every def in the AOT-compiled core bundle. Deriving it here instead
// means both the immediate apply (compiler.go, same-process source eval) and
// the bytecode-replayed apply-def-meta! call (fresh process decoding a
// .lgb bundle) converge on the same identity value, since ApplyVarMeta is
// the shared hook for both. Vars built without a namespace (some Go-side
// unit-test fixtures) are left alone.
func attachVarNSMeta(v *vm.Var) {
	ns := v.NSRef()
	if ns == nil {
		return
	}
	// Bundle vars keep their metadata as lazy DefMetaPairs until something
	// reads it; Var.materializeMetaLocked adds :ns at that point. Reading
	// Meta() here would build the map for every def at init.
	if v.MetaDeferred() {
		return
	}
	v.SetMeta(assocIdentityMeta(v.Meta(), vm.Keyword("ns"), ns))
}

// assocIdentityMeta mirrors compiler.assocMeta (unexported, different
// package): assoc key/val onto meta, treating nil/NIL as an empty map.
func assocIdentityMeta(meta vm.Value, key vm.Value, val vm.Value) vm.Value {
	if meta == nil || meta == vm.NIL {
		return vm.NewPersistentMap([]vm.Value{key, val})
	}
	if m, ok := meta.(*vm.PersistentMap); ok {
		return m.Assoc(key, val).(vm.Value)
	}
	if m, ok := meta.(vm.Map); ok {
		return m.Assoc(key, val).(vm.Value)
	}
	return vm.NewPersistentMap([]vm.Value{key, val})
}

// LookupVar resolves a runtime Var by namespace and symbol name.
func LookupVar(nsName, symName string) *vm.Var {
	ns := NS(nsName)
	if ns == nil {
		return nil
	}
	v := ns.Lookup(vm.Symbol(symName))
	if v == vm.NIL {
		return nil
	}
	out, _ := v.(*vm.Var)
	return out
}

// CachedVarFn is CachedVarFnEC in the root execution context, for callers
// that hold no ExecContext.
func CachedVarFn(ptr **vm.Var, nsName, symName string) vm.Fn {
	return CachedVarFnEC(nil, ptr, nsName, symName)
}

// CachedVarFnEC lazily resolves a cross-namespace Var ONCE — memoizing it
// through the caller-supplied package-level pointer — then returns the var's
// CURRENT fn as ec sees it. The lowered Go calls it as
//
//	ec.Invoke(rt.CachedVarFnEC(ec, &__v_ns_name, "ns", "name"), args)
//
// The *Var (not the fn) is what's cached, and it is dereferenced through ec on
// every call, so the var stays the override seam: alter-var-root and ^:redef
// replace its root, and a ^:dynamic binding in ec — including one made on
// another goroutine's context, as inside a future — selects the callee.
// Resolution is lazy (first call), not at package init(): blank-imported
// lowered packages run init() before the bundle replay loads namespaces, where
// LookupVar would return nil. vm.AsFn, not a vm.Fn assertion, decides what is
// callable: a value whose type implements the IFn protocol is, and is not a
// vm.Fn.
func CachedVarFnEC(ec *vm.ExecContext, ptr **vm.Var, nsName, symName string) vm.Fn {
	if *ptr == nil {
		*ptr = LookupVar(nsName, symName)
		if *ptr == nil {
			return failingFn(vm.NewExecutionError(fmt.Sprintf("Unable to resolve var: %s/%s", nsName, symName)))
		}
	}
	val := ec.Deref(*ptr)
	if f, ok := vm.AsFn(val); ok {
		return f
	}
	if !(*ptr).IsBound() {
		return failingFn(vm.NewExecutionError(fmt.Sprintf("Attempting to call unbound fn: #'%s/%s", nsName, symName)))
	}
	return failingFn(vm.NewTypeError(val, "is not a function", nil))
}

// failingFn is a callable that reports err when invoked, so a call through a
// var holding no function fails as an ordinary call error instead of a panic.
func failingFn(err error) vm.Fn {
	f, _ := vm.NativeFnType.Wrap(func([]vm.Value) (vm.Value, error) { return vm.NIL, err })
	return f.(vm.Fn)
}

// MultiFnNativeFrozen reports whether the multimethod var still holds its
// native baseline — the frozen *MultiFn captured at namespace-load completion.
// Generated native dispatch (the type-switch with baked _mm_* arms) calls this
// first and only takes the native arms when it returns true; otherwise it falls
// back to runtime dispatch through the var, which sees any late defmethod.
//
// Resolution is lazy + memoized like CachedVarFn (the var pointer is filled on
// first call). A nil var, a non-MultiFn value, or an unfrozen MultiFn all
// return false — the safe default that routes through runtime dispatch.
func MultiFnNativeFrozen(ptr **vm.Var, nsName, symName string) bool {
	if *ptr == nil {
		*ptr = LookupVar(nsName, symName)
	}
	if *ptr == nil {
		return false
	}
	mm, ok := (*ptr).Deref().(*vm.MultiFn)
	return ok && mm.IsNativeFrozen()
}

// InvokeValue applies a runtime callable using let-go's dynamic invocation path.
func InvokeValue(target vm.Value, args []vm.Value) (vm.Value, error) {
	return InvokeValueEC(nil, target, args)
}

// InvokeValueEC is InvokeValue threaded with the caller's ExecContext, so a
// callable invoked from lowered code resolves dynamic vars (and propagates the
// scope to spawned goroutines) against the running context rather than the
// process root. A nil ec resolves to the root context. Values that are not
// vm.Fn (only the bare invoker interface) take the context-free path.
//
// vm.AsFn, not a vm.Fn assertion: a value whose type implements the IFn
// protocol (a reify or deftype with -invoke) is callable on the VM, and a
// lowered core fn handed one as a predicate has to call it the same way.
func InvokeValueEC(ec *vm.ExecContext, target vm.Value, args []vm.Value) (vm.Value, error) {
	if fn, ok := vm.AsFn(target); ok {
		return ec.Invoke(fn, args)
	}
	if inv, ok := target.(invoker); ok {
		return inv.Invoke(args)
	}
	// nil included: the VM reports calling nil the same way.
	return vm.NIL, vm.NewTypeError(target, "is not a function", nil)
}

// InvokeValueEC1 through InvokeValueEC4 are InvokeValueEC with the arguments
// as parameters: a lowered call of one to four arguments reaches the callee
// through ec.InvokeN, so the bytecode VM's rule that a callee borrows its
// arguments and never retains them holds here too, with no slice built at
// the site. A value that is not a vm.Fn still takes the slice path.
//
// Each matches the usual callees by concrete type before asserting vm.Fn: an
// interface assertion is a method-set search under TinyGo, paid per call.
func InvokeValueEC1(ec *vm.ExecContext, target vm.Value, a vm.Value) (vm.Value, error) {
	switch fn := target.(type) {
	case *vm.Func:
		return ec.Invoke1(fn, a)
	case *vm.Closure:
		return ec.Invoke1(fn, a)
	case *vm.NativeFn:
		return ec.Invoke1(fn, a)
	}
	if fn, ok := target.(vm.Fn); ok {
		return ec.Invoke1(fn, a)
	}
	return InvokeValueEC(ec, target, []vm.Value{a})
}

func InvokeValueEC2(ec *vm.ExecContext, target vm.Value, a, b vm.Value) (vm.Value, error) {
	switch fn := target.(type) {
	case *vm.Func:
		return ec.Invoke2(fn, a, b)
	case *vm.Closure:
		return ec.Invoke2(fn, a, b)
	case *vm.NativeFn:
		return ec.Invoke2(fn, a, b)
	}
	if fn, ok := target.(vm.Fn); ok {
		return ec.Invoke2(fn, a, b)
	}
	return InvokeValueEC(ec, target, []vm.Value{a, b})
}

func InvokeValueEC3(ec *vm.ExecContext, target vm.Value, a, b, c vm.Value) (vm.Value, error) {
	switch fn := target.(type) {
	case *vm.Func:
		return ec.Invoke3(fn, a, b, c)
	case *vm.Closure:
		return ec.Invoke3(fn, a, b, c)
	case *vm.NativeFn:
		return ec.Invoke3(fn, a, b, c)
	}
	if fn, ok := target.(vm.Fn); ok {
		return ec.Invoke3(fn, a, b, c)
	}
	return InvokeValueEC(ec, target, []vm.Value{a, b, c})
}

func InvokeValueEC4(ec *vm.ExecContext, target vm.Value, a, b, c, d vm.Value) (vm.Value, error) {
	switch fn := target.(type) {
	case *vm.Func:
		return ec.Invoke4(fn, a, b, c, d)
	case *vm.Closure:
		return ec.Invoke4(fn, a, b, c, d)
	case *vm.NativeFn:
		return ec.Invoke4(fn, a, b, c, d)
	}
	if fn, ok := target.(vm.Fn); ok {
		return ec.Invoke4(fn, a, b, c, d)
	}
	return InvokeValueEC(ec, target, []vm.Value{a, b, c, d})
}

// BoxNativeFn wraps a Go func as a let-go callable. Lowered Go uses it for a
// capture-free fn literal that cannot be a closure struct (a Go signature that
// is not uniformly vm.Value); a capturing literal is always a closure struct.
func BoxNativeFn(fn any) vm.Value {
	v, err := vm.NativeFnType.Box(fn)
	if err != nil {
		panic(err)
	}
	return v
}

// MakeNativeMultiArity combines native-lowered function branches into a
// runtime multi-arity callable.
func MakeNativeMultiArity(fns []vm.Value) vm.Value {
	v, err := vm.MakeMultiArity(fns)
	if err != nil {
		panic(err)
	}
	return v
}

// Polymorphic binary-op helpers used by lower-go when an operand is
// vm.Value-typed (type inference didn't narrow to a primitive). Each
// mirrors the bytecode VM's OP_<X> handler: vm.Int/vm.Int fast path,
// then vm.Num<X> fallback. NumX errors panic to match bytecode behavior
// when no error handler is installed.

// EqValue implements Clojure value-equality (the = operator / OP_EQ) for the
// lowered Go path. Unlike Go's ==, it is safe on non-comparable dynamic types
// (vectors, maps, seqs) and compares by value, not interface identity. The
// lowerer routes = through here whenever an operand is vm.Value (it could hold a
// collection); concrete comparable scalars keep native Go ==.
func EqValue(a, b vm.Value) bool {
	return vm.ValueEquals(a, b)
}

func LtValue(a, b vm.Value) bool {
	if ai, ok := a.(vm.Int); ok {
		if bi, ok := b.(vm.Int); ok {
			return int64(ai) < int64(bi)
		}
	}
	r, err := vm.NumLt(a, b)
	if err != nil {
		panic(err)
	}
	return r
}

func LeValue(a, b vm.Value) bool {
	if ai, ok := a.(vm.Int); ok {
		if bi, ok := b.(vm.Int); ok {
			return int64(ai) <= int64(bi)
		}
	}
	r, err := vm.NumLe(a, b)
	if err != nil {
		panic(err)
	}
	return r
}

func GtValue(a, b vm.Value) bool {
	if ai, ok := a.(vm.Int); ok {
		if bi, ok := b.(vm.Int); ok {
			return int64(ai) > int64(bi)
		}
	}
	r, err := vm.NumGt(a, b)
	if err != nil {
		panic(err)
	}
	return r
}

func GeValue(a, b vm.Value) bool {
	if ai, ok := a.(vm.Int); ok {
		if bi, ok := b.(vm.Int); ok {
			return int64(ai) >= int64(bi)
		}
	}
	r, err := vm.NumGe(a, b)
	if err != nil {
		panic(err)
	}
	return r
}

// Arithmetic helpers always delegate to vm.Num<X> to keep overflow,
// BigInt promotion, and ratio semantics in one place (per design call:
// fast-path-then-fallback is for ordering only; arithmetic prefers
// zero-divergence over a single Int/Int branch).

func AddValue(a, b vm.Value) vm.Value {
	r, err := vm.NumAdd(a, b)
	if err != nil {
		panic(err)
	}
	return r
}

// UncheckedAddValue / UncheckedSubValue / UncheckedMulValue back the IR's
// :unchecked-add/-sub/-mul when an operand is not a proven int. They call the
// same vm.NumUnchecked* implementation as the opcode and the core fn, so they
// coerce and wrap identically, and panic (like AddValue) on what ToInt rejects.
func UncheckedAddValue(a, b vm.Value) vm.Value {
	r, err := vm.NumUncheckedAdd(a, b)
	if err != nil {
		panic(err)
	}
	return r
}

func UncheckedSubValue(a, b vm.Value) vm.Value {
	r, err := vm.NumUncheckedSubtract(a, b)
	if err != nil {
		panic(err)
	}
	return r
}

func UncheckedMulValue(a, b vm.Value) vm.Value {
	r, err := vm.NumUncheckedMultiply(a, b)
	if err != nil {
		panic(err)
	}
	return r
}

func SubValue(a, b vm.Value) vm.Value {
	r, err := vm.NumSub(a, b)
	if err != nil {
		panic(err)
	}
	return r
}

func MulValue(a, b vm.Value) vm.Value {
	r, err := vm.NumMul(a, b)
	if err != nil {
		panic(err)
	}
	return r
}

func QuotValue(a, b vm.Value) vm.Value {
	r, err := vm.NumQuot(a, b)
	if err != nil {
		panic(err)
	}
	return r
}

// DivValue is the runtime target for the :div IR op when the operands aren't
// both native float64 (int/int yields a Ratio, mixed yields Float). Mirrors
// clojure.core// via vm.NumDiv so the lowered Go path matches the interpreter.
func DivValue(a, b vm.Value) vm.Value {
	r, err := vm.NumDiv(a, b)
	if err != nil {
		panic(err)
	}
	return r
}

func bitwiseInt(v vm.Value, opname string) int {
	i, ok := v.(vm.Int)
	if !ok {
		panic(fmt.Errorf("%s expected Int", opname))
	}
	return int(i)
}

func BitAndValue(a, b vm.Value) vm.Value {
	return vm.MakeInt(bitwiseInt(a, "bit-and") & bitwiseInt(b, "bit-and"))
}

func BitOrValue(a, b vm.Value) vm.Value {
	return vm.MakeInt(bitwiseInt(a, "bit-or") | bitwiseInt(b, "bit-or"))
}

func BitXorValue(a, b vm.Value) vm.Value {
	return vm.MakeInt(bitwiseInt(a, "bit-xor") ^ bitwiseInt(b, "bit-xor"))
}

func BitAndNotValue(a, b vm.Value) vm.Value {
	return vm.MakeInt(bitwiseInt(a, "bit-and-not") &^ bitwiseInt(b, "bit-and-not"))
}

func BitNotValue(a vm.Value) vm.Value {
	return vm.MakeInt(^bitwiseInt(a, "bit-not"))
}

func BitShiftLeftValue(a, b vm.Value) vm.Value {
	return vm.MakeInt(bitwiseInt(a, "bit-shift-left") << uint(bitwiseInt(b, "bit-shift-left")))
}

func BitShiftRightValue(a, b vm.Value) vm.Value {
	return vm.MakeInt(bitwiseInt(a, "bit-shift-right") >> uint(bitwiseInt(b, "bit-shift-right")))
}

func UnsignedBitShiftRightValue(a, b vm.Value) vm.Value {
	return vm.MakeInt(int(uint(bitwiseInt(a, "unsigned-bit-shift-right")) >> uint(bitwiseInt(b, "unsigned-bit-shift-right"))))
}

// BoxRestArgs boxes a variadic rest-args slice into a vm.Value list.
// Used by the Go lowering when lowering :load-arg for the rest arg of
// a variadic function (where the Go param is ...vm.Value). An empty rest
// binds nil, as the bytecode VM and Clojure bind it: (fn [& xs] xs) => nil.
func BoxRestArgs(args []vm.Value) vm.Value {
	if len(args) == 0 {
		return vm.NIL
	}
	v, _ := vm.ListType.Box(args)
	return v
}
