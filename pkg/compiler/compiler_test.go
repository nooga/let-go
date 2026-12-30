/*
 * Copyright (c) 2021 Marcin Gasperowicz <xnooga@gmail.com>
 * SPDX-License-Identifier: MIT
 */

package compiler

import (
	"strings"
	"testing"

	"github.com/nooga/let-go/pkg/rt"
	"github.com/nooga/let-go/pkg/vm"
	"github.com/stretchr/testify/assert"
)

func TestContext_Compile(t *testing.T) {
	tests := map[string]any{
		"(+ (* 2 20) 2)":          42,
		"(- 10 2)":                8,
		`(if true "big" "meh")`:   "big",
		`(if false "big" "meh")`:  "meh",
		`(if nil 1 2)`:            2,
		`(if true 101)`:           101,
		`(if false 101)`:          nil,
		`(do 1 2 3)`:              3,
		`(do (+ 1 2))`:            3,
		`(do)`:                    nil,
		`(do (def x 40) (+ x 2))`: 42,
		`(do (def x true)
			 (def y (if x :big :meh))
		   y)`: "big",
		`(if \P \N \P)`:                         'N',
		`(println "hello" "world")`:             nil,
		`(do (def sq (fn [x] (* x x))) (sq 9))`: 81,
		`[1 2 (+ 1 2)]`:                         []vm.Value{vm.Int(1), vm.Int(2), vm.Int(3)},
		`'foo`:                                  "foo",
		`(quote foo)`:                           "foo",
		`{}`:                                    vm.EmptyPersistentMap,
		`{:a 1}`:                                vm.NewArrayMap([]vm.Value{vm.Keyword("a"), vm.Int(1)}),
	}
	for k, v := range tests {
		out, err := Eval(k)
		assert.NoError(t, err)
		// A pooled constant collection has had its hash computed by the
		// constant pool, so a map is compared as a value, not field by field.
		if want, ok := v.(vm.Value); ok {
			assert.True(t, vm.ValueEquals(want, out), "%s: got %v, want %v", k, out, want)
			continue
		}
		assert.Equal(t, v, out.Unbox())
	}
}

// A map literal with a non-constant entry compiles to an array-map call, so
// small literals keep their insertion order as Clojure's do (#764). hash-map
// here costs the ratchet's IRCompile allocs bar and loses the ordering. (A
// literal whose entries are all constants is pooled as one value instead.)
func TestIntrinsicMapLiteralLoadsArrayMapConstructor(t *testing.T) {
	consts := vm.NewConsts()
	ctx := NewCompiler(consts, rt.NS(rt.NameCoreNS))
	_, err := ctx.Compile(`(fn [x] {:a x})`)
	assert.NoError(t, err)

	hashMap := rt.CoreNS.Lookup("hash-map")
	arrayMap := rt.CoreNS.Lookup("array-map")
	var foundHashMap, foundArrayMap bool
	for _, value := range consts.Values() {
		if candidate, ok := value.(*vm.Var); ok {
			foundHashMap = foundHashMap || candidate == hashMap
			foundArrayMap = foundArrayMap || candidate == arrayMap
		}
	}
	assert.True(t, foundArrayMap, "a map literal must invoke array-map")
	assert.False(t, foundHashMap, "a map literal must not invoke hash-map")
}

func TestContext_CompileFn(t *testing.T) {
	out, err := Eval("(fn [x] (+ x 1))")
	assert.NoError(t, err)

	var inc func(int) int
	out.Unbox().(func(any))(&inc)

	assert.NotNil(t, inc)

	x := 999
	assert.Equal(t, x, inc(x)-1)
}

func TestContext_CompileFnPoly(t *testing.T) {
	out, err := Eval("(fn [x] x)")
	assert.NoError(t, err)

	identity := out.Unbox().(func(any))

	var intIdentity func(int) int
	identity(&intIdentity)

	var strIdentity func(string) string
	identity(&strIdentity)

	x := 999
	y := "foobar"
	assert.Equal(t, x, intIdentity(x))
	assert.Equal(t, y, strIdentity(y))
}

func TestContext_CompileMultiple(t *testing.T) {
	src := `(def parens 20)
			(def fun 1) 
			(def double (fn [a] (* a 2)))
			(def hey! (fn [a _ b] (+ a b)))
			(println (hey! (double parens) 'equals (double fun)))`

	cp := vm.NewConsts()
	ns := rt.NS(rt.NameCoreNS)
	assert.NotNil(t, ns)
	ctx := NewCompiler(cp, ns)

	chunk, _, err := ctx.CompileMultiple(strings.NewReader(src))
	assert.NoError(t, err)

	_, err = vm.NewFrame(chunk, nil).Run()
	assert.NoError(t, err)
}

func TestContext_CompileVar(t *testing.T) {
	// Define foo first so it exists in the namespace
	_, err := Eval("(def foo nil)")
	assert.NoError(t, err)

	// Now (var foo) should resolve to the defined var
	out, err := Eval("(var foo)")
	assert.NoError(t, err)
	assert.NotNil(t, out)
	assert.IsType(t, &vm.Var{}, out)

	out2, err := Eval("#'foo")
	assert.NoError(t, err)
	assert.Equal(t, out, out2)
}

func TestContext_CompileMultiArityFn(t *testing.T) {
	src := `(def f (fn* ([a] (+ a 1)) 
						([a b] (+ a b)) 
						([a b & r] (+ a b (second r)))))
			(and (= 2 (f 1))
			     (= 3 (f 1 2))
				 (= 6 (f 1 2 4 3)))`

	cp := vm.NewConsts()
	ns := rt.NS(rt.NameCoreNS)
	assert.NotNil(t, ns)
	ctx := NewCompiler(cp, ns)

	chunk, _, err := ctx.CompileMultiple(strings.NewReader(src))
	assert.NoError(t, err)

	val, err := vm.NewFrame(chunk, nil).Run()
	assert.NoError(t, err)
	assert.Equal(t, vm.TRUE, val)
}

// A Go host can bind *ns* on the root context. A macro expander runs there and
// can enter a namespace for the forms after it.
func TestExpanderEntersNamespaceUnderBoundRoot(t *testing.T) {
	c := NewCompiler(vm.NewConsts(), rt.CoreNS)
	rt.CurrentNS.PushBinding(rt.NS("bound-root-host"))
	defer rt.CurrentNS.PopBinding()
	_, got, err := c.CompileMultiple(strings.NewReader("(defmacro enter [] (in-ns 'bound-root-entered) nil) (enter) ::k"))
	assert.NoError(t, err)
	assert.Equal(t, vm.Keyword("bound-root-entered/k"), got)
}

// Compiling does not move *ns*. An in-ns moves it when it runs. After an error
// in a later form of the do, *ns* is where the in-ns would have put it.
func TestCompileLeavesTheCurrentNamespace(t *testing.T) {
	c := NewCompiler(vm.NewConsts(), rt.CoreNS)
	_, err := c.Compile("(do (in-ns 'compile-error) (missing))")
	assert.Error(t, err)
	assert.Equal(t, "compile-error", c.CurrentNS().Name())

	c.SetCurrentNS(rt.CoreNS)
	_, err = c.Compile("(do (in-ns 'compiled-only) 1)")
	assert.NoError(t, err)
	assert.Equal(t, rt.CoreNS, c.CurrentNS())

	bound := rt.NS("bound-root-host")
	rt.CurrentNS.PushBinding(bound)
	defer rt.CurrentNS.PopBinding()
	assert.Equal(t, bound, c.ChildForEval().CurrentNS())
	assert.Equal(t, vm.Value(rt.CoreNS), rt.CurrentNS.Root())
}
