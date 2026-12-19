/*
 * Copyright (c) 2026 let-go contributors; see CONTRIBUTORS.
 * SPDX-License-Identifier: MIT
 */

package rt

import (
	"fmt"
	"os"

	"github.com/nooga/let-go/pkg/bytecode"
	"github.com/nooga/let-go/pkg/vm"
)

// LoadBundle loads the compiled bundle at path into the running program, as
// running it would: it runs the bundle's namespaces in order and then its
// main chunk, and returns the main chunk's value. A namespace the bundle
// marks self-contained is left undecoded until something requires it, unless
// it was loaded before the call, in which case it stays as it is. Namespaces
// the bundle runs eagerly are redefined, as load-string would, and replace
// any copy an earlier bundle left deferred. *ns* is unchanged afterwards.
//
// The bundle's eager code runs at the root context; LoadBundleIn runs it in
// a caller's. A deferred namespace runs at the root context when it is
// required, as a namespace loader's does.
//
// Two goroutines that require the same deferred namespace at once can see
// it half-built, as with the namespace loaders.
func LoadBundle(path string) (vm.Value, error) {
	return LoadBundleIn(nil, path)
}

// LoadBundleIn is LoadBundle with the bundle's eager code run in ec, so the
// caller's dynamic bindings (with-out-str, binding) apply to it.
func LoadBundleIn(ec *vm.ExecContext, path string) (vm.Value, error) {
	v, err := loadBundle(ec, path)
	if err != nil {
		return vm.NIL, fmt.Errorf("load-bundle %s: %w", path, err)
	}
	return v, nil
}

func loadBundle(ec *vm.ExecContext, path string) (vm.Value, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	loaded := loadedNamespaces()
	unit, err := decodeBundleFile(data, path)
	if err != nil {
		return nil, err
	}

	// Deferred namespaces go in the table before anything runs, so an eager
	// chunk that requires one finds it.
	var deferred []string
	for _, name := range unit.NSOrder {
		if unit.DeferredNS(name) && !loaded[resolveNSAlias(name)] {
			deferred = append(deferred, name)
		}
	}
	RegisterBundleNamespaces(unit, deferred)

	defer restoreNS(ec, ec.Deref(CurrentNS), CurrentNS.Root())
	var mainValue vm.Value = vm.NIL
	mainRan := false
	for _, name := range unit.NSOrder {
		chunk := unit.NSChunks[name]
		if chunk == nil {
			continue
		}
		forgetBundleNamespace(resolveNSAlias(name))
		endOverrides := BeginGoOverrideLoad(name)
		v, err := runUnitChunkValue(ec, unit, chunk)
		endOverrides()
		if err != nil {
			return nil, fmt.Errorf("loading namespace %s: %w", name, err)
		}
		if ns := LookupNS(name); ns != nil {
			ApplyGoOverrides(ns)
		}
		if chunk == unit.MainChunk {
			mainValue, mainRan = v, true
		}
	}
	if mainRan || unit.MainChunk == nil {
		return mainValue, nil
	}
	v, err := runUnitChunkValue(ec, unit, unit.MainChunk)
	if err != nil {
		return nil, err
	}
	// A single compilation has no namespace table; its ns form left *ns* on
	// the namespace it defines, which replaces any copy an earlier bundle
	// left deferred.
	if ns, ok := ec.Deref(CurrentNS).(*vm.Namespace); ok {
		forgetBundleNamespace(ns.Name())
		ApplyGoOverrides(ns)
	}
	return v, nil
}

// decodeBundleFile decodes data asking to defer every namespace. A bundle
// whose debug information was split decodes eagerly with its companion: the
// companion attaches to chunks by index, which needs them all decoded.
func decodeBundleFile(data []byte, path string) (*bytecode.ExecUnit, error) {
	if bytecode.HasSplitDebug(data) {
		return DecodeExecUnitWithDebugFile(data, path)
	}
	return decodeProgram(func() (*bytecode.ExecUnit, error) {
		return bytecode.DecodeBundle(data, LGBVarResolver, func(string) bool { return true })
	})
}

// loadedNamespaces returns the registered namespaces that something ran:
// neither waiting to be loaded nor only referred to by decoded code.
func loadedNamespaces() map[string]bool {
	nsMu.RLock()
	defer nsMu.RUnlock()
	out := make(map[string]bool, len(nsRegistry))
	for name := range nsRegistry {
		if !nsNeedsLoad[name] && !nsReferredOnly[name] {
			out[name] = true
		}
	}
	return out
}

// restoreNS puts *ns* back after the bundle's ns forms moved it: in-ns sets
// the binding when *ns* is bound on ec, and the root otherwise.
func restoreNS(ec *vm.ExecContext, bound, root vm.Value) {
	if !ec.SetBinding(CurrentNS, bound) {
		CurrentNS.SetRoot(root)
	}
}

func runUnitChunkValue(ec *vm.ExecContext, unit *bytecode.ExecUnit, c *vm.CodeChunk) (v vm.Value, err error) {
	err = vm.WithTypeScope(unit.Types, func() error {
		f := vm.NewFrameIn(c, nil, ec)
		v, err = f.RunProtected()
		vm.ReleaseFrame(f)
		return err
	})
	return v, err
}

func installLoadBundle(ns *vm.Namespace) {
	v := ns.Def("load-bundle", vm.NewArityNativeFn("load-bundle", 1, false, func(ec *vm.ExecContext, vs []vm.Value) (vm.Value, error) {
		if len(vs) != 1 {
			return vm.NIL, fmt.Errorf("load-bundle expects 1 arg, got %d", len(vs))
		}
		path, ok := vs[0].(vm.String)
		if !ok {
			return vm.NIL, fmt.Errorf("load-bundle expects a path string, got %s", vs[0].Type().Name())
		}
		return LoadBundleIn(ec, string(path))
	}))
	v.SetMeta(vm.NewPersistentMap([]vm.Value{
		vm.Keyword("arglists"), vm.NewList([]vm.Value{vm.NewArrayVector([]vm.Value{vm.Symbol("path")})}),
		vm.Keyword("doc"), vm.String("Loads the compiled bundle (.lgb) at path, as running it would, and returns its main chunk's value. A namespace the bundle marks self-contained stays undecoded until required, or stays as it is if already loaded; namespaces the bundle runs eagerly are redefined, as load-string would."),
	}))
}
