package rt

import (
	"reflect"
	"testing"
)

func TestNativeRegistryRegisterAndLookup(t *testing.T) {
	RegisterNativeModule(&NativeModule{
		GoPkg:     "example.com/foo",
		Namespace: "test.ns.unique1",
		Fns: map[string]NativeDirectFn{
			"bar": {GoIdent: "Bar", Arity: 2, ParamSpecs: []string{"string", "int"}, ResultSpec: "bool", NeedsError: false},
		},
	})
	d := LookupNativeDirect("test.ns.unique1", "bar")
	if d == nil || d.GoIdent != "Bar" || d.Arity != 2 || d.ResultSpec != "bool" {
		t.Fatalf("bad descriptor: %#v", d)
	}
	if LookupNativeDirect("test.ns.unique1", "missing") != nil {
		t.Fatal("expected nil for missing fn")
	}
	if AllNativeModules()["test.ns.unique1"] == nil {
		t.Fatal("module not in AllNativeModules snapshot")
	}
}

func TestBuiltinsOverrideGeneratedPrimitives(t *testing.T) {
	for _, mod := range LookupNativeModule("clojure.core") {
		if mod.GoPkg != "github.com/nooga/let-go/pkg/rt/builtins" {
			continue
		}
		if _, ok := mod.Fns["vector"]; !ok {
			t.Fatal("builtins module missing vector")
		}
		for name, want := range mod.Fns {
			if got := LookupNativeDirect("clojure.core", name); !reflect.DeepEqual(got, &want) {
				t.Errorf("%s: got %+v, want builtin %+v", name, got, want)
			}
		}
		return
	}
	t.Fatal("builtins module missing from clojure.core")
}

func TestNativeModulesToLispShape(t *testing.T) {
	RegisterNativeModule(&NativeModule{
		GoPkg: "example.com/baz", Namespace: "test.ns.unique2",
		Fns: map[string]NativeDirectFn{"q": {GoIdent: "Q", Arity: 1, ParamSpecs: []string{"vm.Value"}, ResultSpec: "vm.Value", NeedsError: true}},
	})
	m := nativeModulesToLisp()
	if m == nil {
		t.Fatal("nil map")
	}
}
