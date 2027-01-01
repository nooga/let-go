/*
 * Copyright (c) 2026 let-go contributors; see CONTRIBUTORS.
 * SPDX-License-Identifier: MIT
 */

package rt

import (
	"testing"

	"github.com/nooga/let-go/pkg/vm"
)

// *ns* can be bound on one execution context only, as inside a future. Natives
// that use the current namespace take it from their caller's context.
func TestNamespaceNativesUseTheCallersNamespace(t *testing.T) {
	const libName = "namespace-context-lib"
	lib := LookupOrRegisterNSNoLoad(libName)
	defer RemoveNS(libName)
	lib.Def("item", vm.Int(7))
	seven, _ := vm.NativeFnType.Wrap(func([]vm.Value) (vm.Value, error) { return vm.Int(7), nil })
	lib.Def("macro", seven).SetMacro()

	libSym, l, item := vm.Symbol(libName), vm.Symbol("l"), vm.Symbol("item")
	aliased := func(ns *vm.Namespace, _ vm.Value) bool { return ns.ResolveAlias(l) == lib }
	referred := func(ns *vm.Namespace, _ vm.Value) bool { return ns.Lookup(item) != vm.NIL }
	excluded := func(ns *vm.Namespace, _ vm.Value) bool { return ns.IsExcluded("map") }
	resolved := func(ns *vm.Namespace, result vm.Value) bool { return result == ns.Lookup("own") }
	returned := func(_ *vm.Namespace, result vm.Value) bool { return result == vm.Int(7) }

	for _, tt := range []struct {
		native string
		args   []vm.Value
		ok     func(*vm.Namespace, vm.Value) bool
	}{
		{"alias", []vm.Value{l, libSym}, aliased},
		{"require", []vm.Value{vm.NewArrayVector([]vm.Value{libSym, vm.Keyword("as"), l})}, aliased},
		{"refer", []vm.Value{libSym, vm.String(""), vm.TRUE}, referred},
		{"refer-list", []vm.Value{libSym, vm.NewArrayVector([]vm.Value{item})}, referred},
		{"use", []vm.Value{libSym}, referred},
		{"exclude-in-current-ns", []vm.Value{vm.Symbol("map")}, excluded},
		{"resolve", []vm.Value{vm.Symbol("own")}, resolved},
		{".", []vm.Value{vm.Int(1), vm.Symbol("method")}, returned},
		{".", []vm.Value{vm.NewBoxed(struct{}{}), vm.Symbol("method")}, returned},
		{"macroexpand", []vm.Value{vm.NewList([]vm.Value{vm.Symbol("own")})}, returned},
		{"macroexpand", []vm.Value{vm.NewList([]vm.Value{vm.Symbol("m/macro")})}, returned},
	} {
		bound, ec := vm.NewNamespace("namespace-context-bound"), vm.NewExecContext()
		bound.Alias("m", lib)
		bound.Def("own", seven).SetMacro()
		bound.Def("method", seven)
		ec.PushBinding(CurrentNS, bound)
		result, err := ec.Invoke(LookupCoreVar(tt.native).Deref().(vm.Fn), tt.args)
		if err != nil || !tt.ok(bound, result) {
			t.Errorf("%s %v did not use the bound namespace: %v, %v", tt.native, tt.args, result, err)
		}
	}
}
