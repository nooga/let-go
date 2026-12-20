/*
 * Copyright (c) 2026 Norman Nunley, Jr <nnunley@gmail.com>
 * Part of the let-go project; see CONTRIBUTORS for full list of authors.
 * SPDX-License-Identifier: MIT
 */

package ir_test

import (
	"bytes"
	"fmt"
	"io"
	"os"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/nooga/let-go/pkg/compiler"
	"github.com/nooga/let-go/pkg/rt"
	"github.com/nooga/let-go/pkg/vm"
)

func optimizeLispIR(t *testing.T, f vm.Value) vm.Value {
	t.Helper()
	passVarCounter++
	varName := fmt.Sprintf("*lower-go-opt-%d*", passVarCounter)
	rt.NS(rt.NameCoreNS).Def(varName, f)
	runLispExpr(t, fmt.Sprintf(`(ir.passes.pipeline/optimize-fn %s)`, varName))
	return f
}

func lowerGo(t *testing.T, f vm.Value, mode string) *vm.PersistentMap {
	t.Helper()
	passVarCounter++
	varName := fmt.Sprintf("*lower-go-fn-%d*", passVarCounter)
	rt.NS(rt.NameCoreNS).Def(varName, f)
	v := runLispExpr(t, fmt.Sprintf(`(ir.lower-go/lower %s %s)`, varName, mode))
	m, ok := v.(*vm.PersistentMap)
	if !ok {
		t.Fatalf("expected lower-go result map, got %T", v)
	}
	return m
}

func renderGoDecl(t *testing.T, result *vm.PersistentMap) string {
	t.Helper()
	decl := result.ValueAt(vm.Keyword("decl"))
	if decl == vm.NIL {
		t.Fatalf("lower-go result missing :decl")
	}
	rendered := runLispExpr(t, fmt.Sprintf(`(gogen/render *lower-go-decl-%d*)`, passVarCounter))
	if s, ok := rendered.(vm.String); ok {
		return string(s)
	}
	t.Fatalf("expected gogen/render to return string, got %T", rendered)
	return ""
}

func runLispExprErr(expr string) error {
	consts := vm.NewConsts()
	c := compiler.NewCompiler(consts, rt.NS(rt.NameCoreNS))
	c.SetSource("lisp-lower-go-error")
	_, _, err := c.CompileMultiple(strings.NewReader(expr))
	return err
}

func bindAndRenderGoDecl(t *testing.T, result *vm.PersistentMap) string {
	t.Helper()
	passVarCounter++
	varName := fmt.Sprintf("*lower-go-decl-%d*", passVarCounter)
	rt.NS(rt.NameCoreNS).Def(varName, result.ValueAt(vm.Keyword("decl")))
	rendered := runLispExpr(t, fmt.Sprintf(`(gogen/render %s)`, varName))
	s, ok := rendered.(vm.String)
	if !ok {
		t.Fatalf("expected gogen/render string, got %T", rendered)
	}
	return string(s)
}

// bindAndRenderGoClosures renders a lowered result's :decl together with the
// closure structs of its fn literals (:decls), which is where a literal's
// body lives: the fn itself only calls the struct's constructor.
func bindAndRenderGoClosures(t *testing.T, result *vm.PersistentMap) string {
	t.Helper()
	passVarCounter++
	varName := fmt.Sprintf("*lower-go-result-%d*", passVarCounter)
	rt.NS(rt.NameCoreNS).Def(varName, result)
	rendered := runLispExpr(t, fmt.Sprintf(
		`(clojure.string/join "\n" (map gogen/render (cons (:decl %s) (:decls %s))))`, varName, varName))
	s, ok := rendered.(vm.String)
	if !ok {
		t.Fatalf("expected gogen/render string, got %T", rendered)
	}
	return string(s)
}

func bindAndRenderGoFile(t *testing.T, file vm.Value) string {
	t.Helper()
	passVarCounter++
	varName := fmt.Sprintf("*lower-go-file-%d*", passVarCounter)
	rt.NS(rt.NameCoreNS).Def(varName, file)
	rendered := runLispExpr(t, fmt.Sprintf(`(gogen/render %s)`, varName))
	s, ok := rendered.(vm.String)
	if !ok {
		t.Fatalf("expected gogen/render string, got %T", rendered)
	}
	return string(s)
}

// Regression: the empty-list literal () is a self-evaluating constant (the
// empty list), NOT a call with no operator. Two bugs conspired to lower it to
// an invoke of a nil callee (rt.InvokeValueEC(ec, vm.NIL, …)), which faulted at
// runtime ("invoke of nil") once clojure.core was Go-lowered — e.g.
// (defn reverse [coll] (reduce conj () coll)) inside the native IR pipeline:
//  1. pipeline/expand-all reconstructed () as (apply list (expand-all nil)) =
//     (nil) — a one-element (nil) list.
//  2. ir.build/build-list had no empty-list case, so () fell through to a call.
//
// Fixed at both layers; this guards against regressing either.
func TestLowerGoEmptyListLowersToEmptyListConstNotNilInvoke(t *testing.T) {
	ensureLoader()

	// Layer 1: expand-all must preserve () (not turn it into (nil)).
	expanded := runLispExpr(t, `(pr-str (ir.passes.pipeline/expand-all (quote ())))`)
	if s, ok := expanded.(vm.String); !ok || string(s) != "()" {
		t.Fatalf("expand-all should preserve the empty list (), got %v", expanded)
	}

	// Layer 2: build + lower a fn whose body uses () — it must lower to the
	// empty-list constant, never an invoke of nil.
	fn := buildLispIR(t, `(defn rev [coll] (reduce conj () coll))`)
	optimizeLispIR(t, fn)
	result := lowerGo(t, fn, ":strict")
	rendered := bindAndRenderGoDecl(t, result)
	if strings.Contains(rendered, "rt.InvokeValueEC(ec, vm.NIL") {
		t.Fatalf("empty list () lowered to an invoke of nil:\n--- go ---\n%s", rendered)
	}
	if !strings.Contains(rendered, "vm.EmptyList") {
		t.Fatalf("expected () to lower to vm.EmptyList:\n--- go ---\n%s", rendered)
	}
}

func TestLowerGoStrictArithmeticLowersToFuncDeclAST(t *testing.T) {
	ensureLoader()

	fn := buildLispIR(t, `(defn add [x y] (+ x y))`)
	seedArgTypes(t, fn, "[:int :int]")
	optimizeLispIR(t, fn)
	result := lowerGo(t, fn, ":strict")

	if got := result.ValueAt(vm.Keyword("status")); got != vm.Keyword("lowered") {
		t.Fatalf("expected :lowered status, got %v", got)
	}

	rendered := bindAndRenderGoDecl(t, result)
	if !strings.Contains(rendered, "func Add(") {
		t.Fatalf("expected rendered Go func decl\n--- go ---\n%s", rendered)
	}
	if !strings.Contains(rendered, "int") || !strings.Contains(rendered, "return") || !strings.Contains(rendered, "+") {
		t.Fatalf("expected typed arithmetic lowering\n--- go ---\n%s", rendered)
	}
}

// Regression for PR #235 review (precision): mixed int/float arithmetic obeys
// numeric contagion — (+ 1 2.0) is a Float at runtime, so its result type is
// :float, lowering to a native float64. Previously typeinfer joined :int and
// :float to the ambiguous :number, which has no native Go type and made strict
// lower-go throw "unsupported result type".
func TestLowerGoStrictMixedIntFloatInfersNativeFloat(t *testing.T) {
	ensureLoader()

	fn := buildLispIR(t, `(defn mixed [] (+ 1 2.0))`)
	optimizeLispIR(t, fn)
	result := lowerGo(t, fn, ":strict")

	if got := result.ValueAt(vm.Keyword("status")); got != vm.Keyword("lowered") {
		t.Fatalf("expected :lowered status for a mixed int/float result, got %v (reason=%v)",
			got, result.ValueAt(vm.Keyword("reason")))
	}
	rendered := bindAndRenderGoDecl(t, result)
	if !strings.Contains(rendered, "float64") {
		t.Fatalf("expected (+ 1 2.0) to lower with a native float64 result (numeric contagion), got:\n%s", rendered)
	}
}

// Regression for #534: a mixed concrete int/float arithmetic op (int param
// times a float literal) lowers to a NATIVE float op — but Go rejects `int *
// float64`, and an untyped float constant against an int operand is a hard
// compile error ("0.0625 truncated to int"). The int operand must be widened
// with float64(...) so the emitted Go actually compiles.
func TestLowerGoStrictMixedIntFloatArithWidensIntOperand(t *testing.T) {
	ensureLoader()

	fn := buildLispIR(t, `(defn cx [col] (* 0.0625 col))`)
	seedArgTypes(t, fn, "[:int]")
	optimizeLispIR(t, fn)
	result := lowerGo(t, fn, ":strict")

	if got := result.ValueAt(vm.Keyword("status")); got != vm.Keyword("lowered") {
		t.Fatalf("expected :lowered status for mixed int/float arithmetic, got %v (reason=%v)",
			got, result.ValueAt(vm.Keyword("reason")))
	}
	rendered := bindAndRenderGoDecl(t, result)
	if !strings.Contains(rendered, "float64(") {
		t.Fatalf("expected the int operand widened to float64 (else the untyped float const truncates to int), got:\n%s", rendered)
	}
	if strings.Contains(rendered, "MulValue") {
		t.Fatalf("expected native float multiply, not a boxed rt.MulValue helper, got:\n%s", rendered)
	}
}

// Regression for #534: the same int→float widening is required in a mixed
// int/float COMPARISON — `col < 0.5` with an int param is `int < float64`,
// which Go likewise rejects. The int side must be widened.
func TestLowerGoStrictMixedIntFloatComparisonWidensIntOperand(t *testing.T) {
	ensureLoader()

	fn := buildLispIR(t, `(defn lt [col] (< col 0.5))`)
	seedArgTypes(t, fn, "[:int]")
	optimizeLispIR(t, fn)
	result := lowerGo(t, fn, ":strict")

	if got := result.ValueAt(vm.Keyword("status")); got != vm.Keyword("lowered") {
		t.Fatalf("expected :lowered status for mixed int/float comparison, got %v (reason=%v)",
			got, result.ValueAt(vm.Keyword("reason")))
	}
	rendered := bindAndRenderGoDecl(t, result)
	if !strings.Contains(rendered, "float64(") {
		t.Fatalf("expected the int operand widened to float64 in the comparison, got:\n%s", rendered)
	}
}

// Regression for #534: the int→float widening is sound for arithmetic and
// ordering, but NOT for `=`. Clojure `=` is category-sensitive across the
// numeric tower — (= 1 1.0) is false — whereas widening the int to float64 and
// comparing with native Go == makes `(= col 1.0)` return true at col=1,
// diverging from the bytecode VM. A mixed concrete int/float `=` must route to
// rt.EqValue (which delegates to vm.ValueEquals), not native ==.
func TestLowerGoStrictMixedIntFloatEqUsesEqValueNotNativeEq(t *testing.T) {
	ensureLoader()

	fn := buildLispIR(t, `(defn eqf [col] (= col 1.0))`)
	seedArgTypes(t, fn, "[:int]")
	optimizeLispIR(t, fn)
	result := lowerGo(t, fn, ":strict")

	if got := result.ValueAt(vm.Keyword("status")); got != vm.Keyword("lowered") {
		t.Fatalf("expected :lowered status for mixed int/float =, got %v (reason=%v)",
			got, result.ValueAt(vm.Keyword("reason")))
	}
	rendered := bindAndRenderGoDecl(t, result)
	if !strings.Contains(rendered, "EqValue") {
		t.Fatalf("expected a mixed int/float = to route to rt.EqValue (Clojure value-equality), got:\n%s", rendered)
	}
	// A native `==` here would be the divergence: float64(col) == 1.0 is true at
	// col=1, but Clojure (= 1 1.0) is false.
	if strings.Contains(rendered, "==") {
		t.Fatalf("expected NO native == for a cross-type = (it would violate Clojure's category-sensitive =), got:\n%s", rendered)
	}
}

// #357: a ^double param hint routes to :arg-types so the param lowers to a
// native float64 — without any explicit seedArgTypes. Before this, the AOT
// arg-pattern matcher threw "unsupported arg pattern" on a :tag-annotated param,
// and op-based backward inference typed a float-used param :int (float64 + int,
// which doesn't compile — and truncates coordinates if it did).
func TestLowerGoDoubleHintLowersToFloat64Param(t *testing.T) {
	ensureLoader()

	fn := buildLispIR(t, `(defn addf [^double a] (+ a 1.5))`)
	optimizeLispIR(t, fn)
	result := lowerGo(t, fn, ":strict")

	if got := result.ValueAt(vm.Keyword("status")); got != vm.Keyword("lowered") {
		t.Fatalf("expected :lowered status for a ^double-hinted param, got %v (reason=%v)",
			got, result.ValueAt(vm.Keyword("reason")))
	}
	rendered := bindAndRenderGoDecl(t, result)
	if !strings.Contains(rendered, "arg0 float64") {
		t.Fatalf("expected ^double param to lower to a native float64 param, got:\n%s", rendered)
	}
	if strings.Contains(rendered, "vm.Value") {
		t.Fatalf("expected no boxing for a ^double-hinted param, got:\n%s", rendered)
	}
}

// #530 review: the authoritative-hint guard (assert-hint-agrees-with-inference!)
// must stay inert when op-based inference AGREES with a numeric hint or is silent.
// A ^double param used in arithmetic infers :int through the backward pass, which
// is numeric and so no contradiction — the param keeps its float64 hint and lowers
// natively, no throw. (The guard fires only on a concrete NON-numeric inferred
// type, which the current numeric-only inference can't produce; this is the
// negative case proving it doesn't over-fire on the motivating escape-style code.)
func TestLowerGoNumericHintGuardInertWhenInferenceAgrees(t *testing.T) {
	ensureLoader()

	// `cx` is ^double but used in `< cx 4.0` and `+ cx 1.0`, which the backward
	// pass constrains to :int — numeric, so the guard leaves the hint alone.
	fn := buildLispIR(t, `(defn step [^double cx] (if (< cx 4.0) (+ cx 1.0) cx))`)
	optimizeLispIR(t, fn)
	result := lowerGo(t, fn, ":strict")

	if got := result.ValueAt(vm.Keyword("status")); got != vm.Keyword("lowered") {
		t.Fatalf("expected :lowered status (guard must not fire on a numeric-agreeing hint), got %v (reason=%v)",
			got, result.ValueAt(vm.Keyword("reason")))
	}
	rendered := bindAndRenderGoDecl(t, result)
	if !strings.Contains(rendered, "arg0 float64") {
		t.Fatalf("expected the ^double hint to survive inference and lower to float64, got:\n%s", rendered)
	}
}

// #357: multi-arity hint routing. The AOT :go path rebuilds each arity as a
// single-arity defn through build-fn (pipeline lower-ns-to-go), so ^double hints
// flow to every arity — each lowers to its own native float64-param func
// (Scale_1 / Scale_2). Drives the ns-lowering seam, not build-fn directly:
// build-fn's own multi-arity path produces the :multi-fn-template CLOSURE, a
// different (boxed) representation the AOT path doesn't use.
func TestLowerNsMultiArityDoubleHintLowersToFloat64Params(t *testing.T) {
	ensureLoader()

	v := runLispExpr(t, `(ir.passes.pipeline/lower-ns-to-go "scalepkg" (quote core)
	  (quote [(defn scale
	            ([^double a] (* a 2.0))
	            ([^double a ^double b] (+ (* a 2.0) b)))]))`)
	s, ok := v.(vm.String)
	if !ok {
		t.Fatalf("expected rendered Go string, got %T: %v", v, v)
	}
	rendered := string(s)

	for _, want := range []string{
		"Scale_1(ec *vm.ExecContext, arg0 float64)",
		"Scale_2(ec *vm.ExecContext, arg0 float64, arg1 float64)",
	} {
		if !strings.Contains(rendered, want) {
			t.Fatalf("multi-arity ^double hint missing %q:\n--- rendered Go ---\n%s", want, rendered)
		}
	}
}

// captureLetGoOut runs fn with let-go's *out* rebound to a pipe and returns what
// it wrote. let-go's println (the lowering's WARNING emitter) resolves *out*
// dynamically via WriteToOut, and its root IOHandle captured os.Stdout at init —
// so swapping os.Stdout doesn't intercept it; rebinding the *out* var does.
func captureLetGoOut(t *testing.T, fn func()) string {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatalf("os.Pipe: %v", err)
	}
	ns := rt.NS(rt.NameCoreNS)
	ns.Def("*out*", vm.NewBoxed(rt.NewIOHandle(w)))
	defer ns.Def("*out*", vm.NewBoxed(rt.NewIOHandle(os.Stdout)))
	fn()
	w.Close()
	out, _ := io.ReadAll(r)
	return string(out)
}

// #530 review: a recognized but non-numeric hint (^String, a class) has no native
// param type. It must not crash and must not mis-route to a numeric param — it
// stays vm.Value (boxed); and build-fn must WARN rather than drop the hint
// silently (the actual subject of the review).
func TestLowerGoNonNumericHintStaysBoxed(t *testing.T) {
	ensureLoader()

	var fn vm.Value
	out := captureLetGoOut(t, func() {
		fn = buildLispIR(t, `(defn takes-str [^String s] s)`)
	})
	if !strings.Contains(out, "ignoring unsupported param type hint ^String") {
		t.Fatalf("expected a warning for the non-numeric ^String hint; stdout:\n%s", out)
	}

	optimizeLispIR(t, fn)
	result := lowerGo(t, fn, ":strict")

	if got := result.ValueAt(vm.Keyword("status")); got != vm.Keyword("lowered") {
		t.Fatalf("expected :lowered status for a ^String-hinted param, got %v (reason=%v)",
			got, result.ValueAt(vm.Keyword("reason")))
	}
	rendered := bindAndRenderGoDecl(t, result)
	if !strings.Contains(rendered, "arg0 vm.Value") {
		t.Fatalf("expected non-numeric ^String hint to leave the param boxed (vm.Value), got:\n%s", rendered)
	}
	if strings.Contains(rendered, "arg0 float64") || strings.Contains(rendered, "arg0 int") {
		t.Fatalf("non-numeric hint must not mis-route to a native numeric param, got:\n%s", rendered)
	}
}

// #357: a ^long hint lowers to a native int param (the :int branch of the
// hint→arg-type map, the peer of the ^double/:float case above).
func TestLowerGoLongHintLowersToIntParam(t *testing.T) {
	ensureLoader()

	fn := buildLispIR(t, `(defn addl [^long a] (+ a 1))`)
	optimizeLispIR(t, fn)
	result := lowerGo(t, fn, ":strict")

	if got := result.ValueAt(vm.Keyword("status")); got != vm.Keyword("lowered") {
		t.Fatalf("expected :lowered status for a ^long-hinted param, got %v (reason=%v)",
			got, result.ValueAt(vm.Keyword("reason")))
	}
	rendered := bindAndRenderGoDecl(t, result)
	if !strings.Contains(rendered, "arg0 int") {
		t.Fatalf("expected ^long param to lower to a native int param, got:\n%s", rendered)
	}
}

// #530 review follow-up: a non-Named tag shape (^{:tag [long]}) has no name, so
// tag->arg-type's guard must let it warn-and-box rather than throw on (name t).
func TestLowerGoNonNamedHintWarnsAndBoxes(t *testing.T) {
	ensureLoader()

	var fn vm.Value
	out := captureLetGoOut(t, func() {
		fn = buildLispIR(t, `(defn tv [^{:tag [long]} x] x)`)
	})
	if !strings.Contains(out, "ignoring unsupported param type hint") {
		t.Fatalf("expected a warning for a non-Named tag shape; stdout:\n%s", out)
	}

	optimizeLispIR(t, fn)
	result := lowerGo(t, fn, ":strict")
	if got := result.ValueAt(vm.Keyword("status")); got != vm.Keyword("lowered") {
		t.Fatalf("expected :lowered (not a throw) for a non-Named tag, got %v (reason=%v)",
			got, result.ValueAt(vm.Keyword("reason")))
	}
	rendered := bindAndRenderGoDecl(t, result)
	if !strings.Contains(rendered, "arg0 vm.Value") {
		t.Fatalf("expected non-Named tag to leave the param boxed, got:\n%s", rendered)
	}
}

// Regression for PR #235 review (robustness): a genuinely ambiguous :number
// result — e.g. (+ x x) where x is only known to be {int,float} — has no native
// Go type, so go-type-spec must give it a lowering target (vm.Value) instead of
// crashing strict lower-go. This is the backstop for honest :number results
// that contagion can't narrow.
func TestLowerGoStrictAmbiguousNumberResultBoxesToValue(t *testing.T) {
	ensureLoader()

	fn := buildLispIR(t, `(defn addn [x] (+ x x))`)
	seedArgTypes(t, fn, "[:number]")
	optimizeLispIR(t, fn)
	result := lowerGo(t, fn, ":strict")

	if got := result.ValueAt(vm.Keyword("status")); got != vm.Keyword("lowered") {
		t.Fatalf("expected :lowered status for an ambiguous :number result, got %v (reason=%v)",
			got, result.ValueAt(vm.Keyword("reason")))
	}
}

// Regression for PR #235: quot is now a first-class IR op. int/int quot lowers
// to native Go `/` (Go integer division truncates toward zero exactly like
// clojure.core/quot) and is typed :int.
func TestLowerGoStrictQuotIntIntLowersNative(t *testing.T) {
	ensureLoader()

	fn := buildLispIR(t, `(defn qii [x y] (quot x y))`)
	seedArgTypes(t, fn, "[:int :int]")
	optimizeLispIR(t, fn)
	result := lowerGo(t, fn, ":strict")

	if got := result.ValueAt(vm.Keyword("status")); got != vm.Keyword("lowered") {
		t.Fatalf("expected :lowered status for int/int quot, got %v (reason=%v)",
			got, result.ValueAt(vm.Keyword("reason")))
	}
	rendered := bindAndRenderGoDecl(t, result)
	if !strings.Contains(rendered, "/") || strings.Contains(rendered, "QuotValue") {
		t.Fatalf("expected int/int quot to lower to native Go division, got:\n%s", rendered)
	}
}

// Regression for PR #235: a mixed-operand quot can NOT use native Go `/` (float
// `/` does not truncate; int/float `/` isn't valid Go), so it must route through
// rt.QuotValue, which truncates per the numeric tower at runtime.
func TestLowerGoStrictQuotMixedRoutesThroughQuotValue(t *testing.T) {
	ensureLoader()

	fn := buildLispIR(t, `(defn qif [x] (quot x 2.0))`)
	seedArgTypes(t, fn, "[:int]")
	optimizeLispIR(t, fn)
	result := lowerGo(t, fn, ":strict")

	if got := result.ValueAt(vm.Keyword("status")); got != vm.Keyword("lowered") {
		t.Fatalf("expected :lowered status for mixed quot, got %v (reason=%v)",
			got, result.ValueAt(vm.Keyword("reason")))
	}
	rendered := bindAndRenderGoDecl(t, result)
	if !strings.Contains(rendered, "QuotValue") {
		t.Fatalf("expected mixed int/float quot to route through rt.QuotValue, got:\n%s", rendered)
	}
}

// Regression for PR #235: div (/) is a first-class IR op. float/float division
// has a native Go type (float64) and lowers to native `/` (matches clojure.core//
// on floats).
func TestLowerGoStrictDivFloatFloatLowersNative(t *testing.T) {
	ensureLoader()

	fn := buildLispIR(t, `(defn dff [x y] (/ x y))`)
	seedArgTypes(t, fn, "[:float :float]")
	optimizeLispIR(t, fn)
	result := lowerGo(t, fn, ":strict")

	if got := result.ValueAt(vm.Keyword("status")); got != vm.Keyword("lowered") {
		t.Fatalf("expected :lowered for float/float div, got %v (reason=%v)",
			got, result.ValueAt(vm.Keyword("reason")))
	}
	rendered := bindAndRenderGoDecl(t, result)
	if !strings.Contains(rendered, "/") || strings.Contains(rendered, "DivValue") {
		t.Fatalf("expected float/float div to lower to native Go division, got:\n%s", rendered)
	}
}

// Regression for PR #235: int/int div yields a Ratio (or Int when exact), which
// has no native Go scalar type, so it must route through rt.DivValue (matching
// clojure.core//) rather than native Go `/` (which would be integer division).
func TestLowerGoStrictDivIntIntRoutesThroughDivValue(t *testing.T) {
	ensureLoader()

	fn := buildLispIR(t, `(defn dii [x y] (/ x y))`)
	seedArgTypes(t, fn, "[:int :int]")
	optimizeLispIR(t, fn)
	result := lowerGo(t, fn, ":strict")

	if got := result.ValueAt(vm.Keyword("status")); got != vm.Keyword("lowered") {
		t.Fatalf("expected :lowered for int/int div, got %v (reason=%v)",
			got, result.ValueAt(vm.Keyword("reason")))
	}
	rendered := bindAndRenderGoDecl(t, result)
	if !strings.Contains(rendered, "DivValue") {
		t.Fatalf("expected int/int div (Ratio-producing) to route through rt.DivValue, got:\n%s", rendered)
	}
}

func TestLowerGoStrictBitwiseIntLowersNative(t *testing.T) {
	ensureLoader()

	cases := []struct {
		name   string
		src    string
		argtys string
		want   string
	}{
		{name: "bit-and", src: `(defn band [x y] (bit-and x y))`, argtys: "[:int :int]", want: "&"},
		{name: "bit-or", src: `(defn bor [x y] (bit-or x y))`, argtys: "[:int :int]", want: "|"},
		{name: "bit-xor", src: `(defn bxor [x y] (bit-xor x y))`, argtys: "[:int :int]", want: "^"},
		{name: "bit-not", src: `(defn bnot [x] (bit-not x))`, argtys: "[:int]", want: "^"},
		{name: "bit-shift-left", src: `(defn bshl [x y] (bit-shift-left x y))`, argtys: "[:int :int]", want: "<<"},
		{name: "bit-shift-right", src: `(defn bshr [x y] (bit-shift-right x y))`, argtys: "[:int :int]", want: ">>"},
		{name: "unsigned-bit-shift-right", src: `(defn bushr [x y] (unsigned-bit-shift-right x y))`, argtys: "[:int :int]", want: ">>"},
		{name: "bit-and-not", src: `(defn bandnot [x y] (bit-and-not x y))`, argtys: "[:int :int]", want: "&^"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fn := buildLispIR(t, tc.src)
			seedArgTypes(t, fn, tc.argtys)
			optimizeLispIR(t, fn)
			result := lowerGo(t, fn, ":strict")

			if got := result.ValueAt(vm.Keyword("status")); got != vm.Keyword("lowered") {
				t.Fatalf("expected :lowered status, got %v (reason=%v)",
					got, result.ValueAt(vm.Keyword("reason")))
			}
			rendered := bindAndRenderGoDecl(t, result)
			if !strings.Contains(rendered, tc.want) {
				t.Fatalf("expected %s to lower to native Go op %q, got:\n%s", tc.name, tc.want, rendered)
			}
		})
	}
}

func TestLowerGoFileRendersFullGoFile(t *testing.T) {
	ensureLoader()

	fn := buildLispIR(t, `(defn add [x y] (+ x y))`)
	seedArgTypes(t, fn, "[:int :int]")
	optimizeLispIR(t, fn)
	result := lowerGo(t, fn, ":strict")

	passVarCounter++
	varName := fmt.Sprintf("*lower-go-file-src-%d*", passVarCounter)
	rt.NS(rt.NameCoreNS).Def(varName, result)
	file := runLispExpr(t, fmt.Sprintf(`(ir.lower-go/file "main" [%s])`, varName))
	rendered := bindAndRenderGoFile(t, file)

	if !strings.HasPrefix(rendered, "package main") {
		t.Fatalf("expected package header\n--- go ---\n%s", rendered)
	}
	if !strings.Contains(rendered, "func Add(") {
		t.Fatalf("expected func decl in file\n--- go ---\n%s", rendered)
	}
}

// Regression: distinct-imports replaced a prior unaliased import with its
// aliased duplicate via (pop out), which removes whatever import is LAST —
// dropping an unrelated interleaved import and keeping the same path twice.
// The dedup must replace by index of the prior same-path entry.
func TestLowerGoFileDedupesInterleavedAliasedImports(t *testing.T) {
	ensureLoader()

	file := runLispExpr(t, `(ir.lower-go/file "main"
	  [{:imports [{:path "example.com/a"}
	              {:path "example.com/b"}
	              {:path "example.com/a" :alias "a"}]
	    :decl nil}])`)
	rendered := bindAndRenderGoFile(t, file)

	if !strings.Contains(rendered, `"example.com/b"`) {
		t.Fatalf("interleaved import example.com/b was dropped by dedup\n--- go ---\n%s", rendered)
	}
	if got := strings.Count(rendered, `"example.com/a"`); got != 1 {
		t.Fatalf("expected exactly 1 import of example.com/a, got %d\n--- go ---\n%s", got, rendered)
	}
	if !strings.Contains(rendered, `a "example.com/a"`) {
		t.Fatalf("expected the aliased form of example.com/a to win\n--- go ---\n%s", rendered)
	}
}

func TestLowerGoStrictBranchLowersToIfStmt(t *testing.T) {
	ensureLoader()

	fn := buildLispIR(t, `(defn choose [flag x] (if flag x 0))`)
	seedArgTypes(t, fn, "[:bool :int]")
	optimizeLispIR(t, fn)
	result := lowerGo(t, fn, ":strict")

	if got := result.ValueAt(vm.Keyword("status")); got != vm.Keyword("lowered") {
		t.Fatalf("expected :lowered status, got %v", got)
	}

	rendered := bindAndRenderGoDecl(t, result)
	if !strings.Contains(rendered, "if ") {
		t.Fatalf("expected branch lowering to contain if\n--- go ---\n%s", rendered)
	}
	if !strings.Contains(rendered, "return") {
		t.Fatalf("expected branch lowering to return from each arm\n--- go ---\n%s", rendered)
	}
}

func TestLowerGoStrictCallLowersViaInvokeValue(t *testing.T) {
	ensureLoader()

	fn := buildLispIR(t, `(defn stringify [x] (str x))`)
	optimizeLispIR(t, fn)
	result := lowerGo(t, fn, ":strict")

	if got := result.ValueAt(vm.Keyword("status")); got != vm.Keyword("lowered") {
		t.Fatalf("expected :lowered status, got %v", got)
	}

	rendered := bindAndRenderGoDecl(t, result)
	if !strings.Contains(rendered, "rt.InvokeValue") {
		t.Fatalf("expected generic call lowering via rt.InvokeValue\n--- go ---\n%s", rendered)
	}
	if !strings.Contains(rendered, "error") || !strings.Contains(rendered, "!= nil") {
		t.Fatalf("expected call lowering to thread error handling\n--- go ---\n%s", rendered)
	}

	passVarCounter++
	varName := fmt.Sprintf("*lower-go-call-file-%d*", passVarCounter)
	rt.NS(rt.NameCoreNS).Def(varName, result)
	file := runLispExpr(t, fmt.Sprintf(`(ir.lower-go/file "main" [%s])`, varName))
	fileSrc := bindAndRenderGoFile(t, file)
	if !strings.Contains(fileSrc, `"github.com/nooga/let-go/pkg/rt"`) ||
		!strings.Contains(fileSrc, `"github.com/nooga/let-go/pkg/vm"`) {
		t.Fatalf("expected rt/vm imports in rendered file\n--- go ---\n%s", fileSrc)
	}
}

func TestLowerGoStrictDecUnknownValueUsesRuntimeHelper(t *testing.T) {
	ensureLoader()

	fn := buildLispIR(t, `(defn dec-count [xs] (dec (count xs)))`)
	optimizeLispIR(t, fn)
	result := lowerGo(t, fn, ":strict")

	if got := result.ValueAt(vm.Keyword("status")); got != vm.Keyword("lowered") {
		t.Fatalf("expected :lowered status, got %v", got)
	}

	rendered := bindAndRenderGoDecl(t, result)
	if !strings.Contains(rendered, "rt.SubValue") {
		t.Fatalf("expected vm.Value dec to lower via rt.SubValue\n--- go ---\n%s", rendered)
	}
	if strings.Contains(rendered, " - 1") {
		t.Fatalf("vm.Value dec lowered to native subtraction\n--- go ---\n%s", rendered)
	}
}

func TestLowerGoStrictDynamicFnArgCallLowersViaInvokeValue(t *testing.T) {
	ensureLoader()

	fn := buildLispIR(t, `(defn apply1 [f x] (f x))`)
	optimizeLispIR(t, fn)
	result := lowerGo(t, fn, ":strict")

	if got := result.ValueAt(vm.Keyword("status")); got != vm.Keyword("lowered") {
		t.Fatalf("expected :lowered status, got %v", got)
	}

	rendered := bindAndRenderGoDecl(t, result)
	if !strings.Contains(rendered, "rt.InvokeValue") {
		t.Fatalf("expected dynamic fn arg call lowering via rt.InvokeValue\n--- go ---\n%s", rendered)
	}
}

func TestLowerGoStrictIdentityClosureLowersToWrappedGoClosure(t *testing.T) {
	ensureLoader()

	fn := buildLispIR(t, `(defn make-id [] (fn* [x] x))`)
	optimizeLispIR(t, fn)
	result := lowerGo(t, fn, ":strict")

	if got := result.ValueAt(vm.Keyword("status")); got != vm.Keyword("lowered") {
		t.Fatalf("expected :lowered status, got %v", got)
	}

	rendered := bindAndRenderGoClosures(t, result)
	if !strings.Contains(rendered, "newClosure_") {
		t.Fatalf("expected closure lowering to construct a closure struct\n--- go ---\n%s", rendered)
	}
	if !strings.Contains(rendered, "func(ec *vm.ExecContext, arg0 vm.Value) vm.Value") {
		t.Fatalf("expected identity closure to lower to a vm.Value-typed Go closure\n--- go ---\n%s", rendered)
	}
	if !strings.Contains(rendered, "return arg0") {
		t.Fatalf("expected identity closure body to return the inner argument\n--- go ---\n%s", rendered)
	}
}

// TestLowerGoClosureCapturingLoopCarriedBlockParam: a closure defined inside a
// loop, capturing the loop-carried binding, must lower to Go. The optimizer
// threads the closure's fn-template AND its captured loop var through the loop
// header as block-parameters (:block-arg); closure-info must follow that
// block-param lineage back through branch-target-args to the originating
// :const template. Before the fix it hit :else nil and the whole body fell back
// as "unsupported function body shape".
func TestLowerGoClosureCapturingLoopCarriedBlockParam(t *testing.T) {
	ensureLoader()

	fn := buildLispIR(t, `(defn lc [xs]
		(loop [seen #{}]
			(let [more (filter (fn* [x] (not (seen x))) xs)]
				(if (empty? more) seen (recur (into seen more))))))`)
	optimizeLispIR(t, fn)
	result := lowerGo(t, fn, ":bridge")

	if got := result.ValueAt(vm.Keyword("status")); got != vm.Keyword("lowered") {
		reason := result.ValueAt(vm.Keyword("reason"))
		t.Fatalf("expected closure-over-loop-block-param to lower; got status=%v reason=%v", got, reason)
	}
}

// TestLowerGoSequentialJoinsInLoopLowerInPolynomialTime: a loop body made of
// many one-armed `when`s must lower in time polynomial in their number. licm
// threads each hoisted constant through every block of the loop as a block
// parameter, so every join carries parameters whose lineage runs back through
// all the joins before it and around the back edge. Resolving those
// parameters by a per-query walk that cannot cache answers reached through the
// loop header visits every path through the joins, doubling the lowering time
// with each `when`: at this size that is hours, against a few seconds when each
// parameter is solved once per function.
func TestLowerGoSequentialJoinsInLoopLowerInPolynomialTime(t *testing.T) {
	ensureLoader()

	const joins = 20
	var body strings.Builder
	for k := 0; k < joins; k++ {
		fmt.Fprintf(&body, "\n\t\t\t\t(when (= %d (aget a i)) (aset a i 0))", k)
	}
	start := time.Now()
	v := runLispExpr(t, fmt.Sprintf(
		`(do (create-ns (quote joinsinloop))
		     (intern (quote joinsinloop) (quote clear-matches))
		     (ir.passes.pipeline/lower-ns-to-go "joinsinloop" (quote joinsinloop)
		       [(quote (defn clear-matches [a n]
		                 (loop [i 0]
		                   (when (< i n)%s
		                     (recur (inc i))))
		                 nil))]))`, body.String()))
	elapsed := time.Since(start)

	got := string(v.(vm.String))
	if !strings.Contains(got, "func ClearMatches(") {
		t.Fatalf("expected clear-matches to lower to a Go function:\n%s", got)
	}
	if n := strings.Count(got, `"clojure.core", "aset")`); n != joins {
		t.Fatalf("expected %d aset calls, one per when, got %d:\n%s", joins, n, got)
	}
	if elapsed > 2*time.Minute {
		t.Fatalf("lowering %d sequential joins in a loop took %v; expected seconds", joins, elapsed)
	}
}

func TestLowerGoStrictCapturedClosureUsesOuterGoLocal(t *testing.T) {
	ensureLoader()

	fn := buildLispIR(t, `(defn make-const [x] (fn* [] x))`)
	optimizeLispIR(t, fn)
	result := lowerGo(t, fn, ":strict")

	if got := result.ValueAt(vm.Keyword("status")); got != vm.Keyword("lowered") {
		t.Fatalf("expected :lowered status, got %v", got)
	}

	rendered := bindAndRenderGoClosures(t, result)
	if !strings.Contains(rendered, "newClosure_") {
		t.Fatalf("expected captured closure to construct a closure struct\n--- go ---\n%s", rendered)
	}
	if !regexp.MustCompile(`func\(ec \*vm\.ExecContext, c[0-9]+_cap0 vm\.Value\) vm\.Value`).MatchString(rendered) {
		t.Fatalf("expected captured closure to lower to a zero-arg Go closure taking its capture\n--- go ---\n%s", rendered)
	}
	if !regexp.MustCompile(`return c[0-9]+_cap0`).MatchString(rendered) {
		t.Fatalf("expected captured closure to return its capture\n--- go ---\n%s", rendered)
	}
	if !strings.Contains(rendered, "(ec, arg0)") {
		t.Fatalf("expected the constructor to receive the outer Go local\n--- go ---\n%s", rendered)
	}
}

func TestLowerGoStrictKeywordClosureLowersToVmKeyword(t *testing.T) {
	ensureLoader()

	fn := buildLispIR(t, `(defn make-keyword [] (fn* [] :ok))`)
	optimizeLispIR(t, fn)
	result := lowerGo(t, fn, ":strict")

	if got := result.ValueAt(vm.Keyword("status")); got != vm.Keyword("lowered") {
		t.Fatalf("expected :lowered status, got %v", got)
	}

	rendered := bindAndRenderGoClosures(t, result)
	if !strings.Contains(rendered, `vm.Keyword("ok")`) {
		t.Fatalf("expected keyword literal to lower through vm.Keyword\n--- go ---\n%s", rendered)
	}
	if !strings.Contains(rendered, "newClosure_") {
		t.Fatalf("expected keyword-returning closure to construct a closure struct\n--- go ---\n%s", rendered)
	}
}

func TestLowerGoStrictMultiArityClosureLowersToNativeMultiArity(t *testing.T) {
	ensureLoader()

	fn := buildLispIR(t, `(defn make-multi [] (fn* ([] :zero) ([x] x)))`)
	optimizeLispIR(t, fn)
	result := lowerGo(t, fn, ":strict")

	if got := result.ValueAt(vm.Keyword("status")); got != vm.Keyword("lowered") {
		t.Fatalf("expected :lowered status, got %v", got)
	}

	rendered := bindAndRenderGoClosures(t, result)
	if !strings.Contains(rendered, "rt.MakeNativeMultiArity") {
		t.Fatalf("expected multi-arity closure to lower via rt.MakeNativeMultiArity\n--- go ---\n%s", rendered)
	}
	if !strings.Contains(rendered, "func(ec *vm.ExecContext) vm.Value") || !strings.Contains(rendered, "func(ec *vm.ExecContext, arg0 vm.Value) vm.Value") {
		t.Fatalf("expected both arity branches to lower as Go closures\n--- go ---\n%s", rendered)
	}
}

func TestLowerGoStrictCapturedMultiArityClosureUsesOuterGoLocals(t *testing.T) {
	ensureLoader()

	fn := buildLispIR(t, `(defn make-multi [x] (fn* ([] x) ([y] y)))`)
	optimizeLispIR(t, fn)
	result := lowerGo(t, fn, ":strict")

	if got := result.ValueAt(vm.Keyword("status")); got != vm.Keyword("lowered") {
		t.Fatalf("expected :lowered status, got %v", got)
	}

	rendered := bindAndRenderGoClosures(t, result)
	if !strings.Contains(rendered, "rt.MakeNativeMultiArity") {
		t.Fatalf("expected captured multi-arity closure to lower via rt.MakeNativeMultiArity\n--- go ---\n%s", rendered)
	}
	if !regexp.MustCompile(`return c[0-9]+_cap0`).MatchString(rendered) {
		t.Fatalf("expected zero-arity branch to return its capture of the outer Go local\n--- go ---\n%s", rendered)
	}
}

func TestLowerGoStrictLiteralMapLowersToVmPersistentMap(t *testing.T) {
	ensureLoader()

	fn := buildLispIR(t, `(defn literal-map [] {:a 1 :b 2})`)
	optimizeLispIR(t, fn)
	result := lowerGo(t, fn, ":strict")

	if got := result.ValueAt(vm.Keyword("status")); got != vm.Keyword("lowered") {
		t.Fatalf("expected :lowered status, got %v", got)
	}

	rendered := bindAndRenderGoDecl(t, result)
	if !strings.Contains(rendered, "vm.NewPersistentMap") {
		t.Fatalf("expected literal map to lower through vm.NewPersistentMap\n--- go ---\n%s", rendered)
	}
	if !strings.Contains(rendered, `vm.Keyword("a")`) || !strings.Contains(rendered, `vm.Int(1)`) {
		t.Fatalf("expected literal map entries to lower as boxed vm values\n--- go ---\n%s", rendered)
	}
}

func TestLowerGoStrictQuotedListLowersToVmList(t *testing.T) {
	ensureLoader()

	fn := buildLispIR(t, `(defn quoted-list [] '(1 2))`)
	optimizeLispIR(t, fn)
	result := lowerGo(t, fn, ":strict")

	if got := result.ValueAt(vm.Keyword("status")); got != vm.Keyword("lowered") {
		t.Fatalf("expected :lowered status, got %v", got)
	}

	rendered := bindAndRenderGoDecl(t, result)
	if !strings.Contains(rendered, "vm.NewList") {
		t.Fatalf("expected quoted list to lower through vm.NewList\n--- go ---\n%s", rendered)
	}
	if !strings.Contains(rendered, `vm.Int(1)`) || !strings.Contains(rendered, `vm.Int(2)`) {
		t.Fatalf("expected quoted list elements to lower as boxed vm values\n--- go ---\n%s", rendered)
	}
}

func TestLowerGoStrictCharConstLowersToVmChar(t *testing.T) {
	ensureLoader()

	fn := buildLispIR(t, `(defn char-lit [] (quote \a))`)
	optimizeLispIR(t, fn)
	result := lowerGo(t, fn, ":strict")

	if got := result.ValueAt(vm.Keyword("status")); got != vm.Keyword("lowered") {
		t.Fatalf("expected :lowered status, got %v", got)
	}

	rendered := bindAndRenderGoDecl(t, result)
	if !strings.Contains(rendered, "vm.Char('a')") {
		t.Fatalf("expected char literal to lower through vm.Char with a Go rune literal\n--- go ---\n%s", rendered)
	}
}

func TestLowerGoStrictJoinValueFeedsLaterArithmetic(t *testing.T) {
	ensureLoader()

	fn := buildLispIR(t, `(defn maybe-inc [flag x]
	                       (+ (if flag x 0) 1))`)
	seedArgTypes(t, fn, "[:bool :int]")
	optimizeLispIR(t, fn)
	result := lowerGo(t, fn, ":strict")

	if got := result.ValueAt(vm.Keyword("status")); got != vm.Keyword("lowered") {
		t.Fatalf("expected :lowered status, got %v", got)
	}

	rendered := bindAndRenderGoDecl(t, result)
	// Structured emission lowers the value-if to an if/else that assigns the
	// join local, then the continuation consumes it — no goto/labels.
	if !strings.Contains(rendered, "} else {") {
		t.Fatalf("expected join lowering to use a structured if/else\n--- go ---\n%s", rendered)
	}
	if strings.Contains(rendered, "goto ") {
		t.Fatalf("expected structured (goto-free) join lowering\n--- go ---\n%s", rendered)
	}
	// The join value must still feed the later arithmetic. Depending on
	// whether typeinfer narrows the join param to int, this is either a
	// Go-native `+ 1` or rt.AddValue.
	if !strings.Contains(rendered, "+ 1") && !strings.Contains(rendered, "rt.AddValue") {
		t.Fatalf("expected joined value to feed later arithmetic\n--- go ---\n%s", rendered)
	}
}

func TestLowerGoStrictLoopLowersToCFG(t *testing.T) {
	ensureLoader()

	fn := buildLispIR(t, `(defn sum-to-n [n]
	                       (loop* [i 0 acc 0]
	                         (if (< i n)
	                           (recur (+ i 1) (+ acc i))
	                           acc)))`)
	seedArgTypes(t, fn, "[:int]")
	optimizeLispIR(t, fn)
	result := lowerGo(t, fn, ":strict")

	if got := result.ValueAt(vm.Keyword("status")); got != vm.Keyword("lowered") {
		t.Fatalf("expected :lowered status, got %v", got)
	}

	rendered := bindAndRenderGoDecl(t, result)
	// Structured emission lowers loop*/recur to a `for { ... }` with the
	// recur arm as `continue` and the exit arm as `break` — no goto/labels.
	if !strings.Contains(rendered, "for {") {
		t.Fatalf("expected loop lowering to use a structured for-loop\n--- go ---\n%s", rendered)
	}
	if !strings.Contains(rendered, "continue") || !strings.Contains(rendered, "break") {
		t.Fatalf("expected loop lowering to use continue/break for the back-edge and exit\n--- go ---\n%s", rendered)
	}
	if strings.Contains(rendered, "goto ") {
		t.Fatalf("expected structured (goto-free) loop lowering\n--- go ---\n%s", rendered)
	}
	if !strings.Contains(rendered, "if ") || !strings.Contains(rendered, "return") {
		t.Fatalf("expected loop lowering to preserve conditional exit\n--- go ---\n%s", rendered)
	}
}

func TestLowerGoStrictMultiArityDefnLowersToNativeMultiArity(t *testing.T) {
	ensureLoader()

	fn := buildLispIR(t, `(defn foo ([x] x) ([x y] (+ x y)))`)
	optimizeLispIR(t, fn)
	result := lowerGo(t, fn, ":strict")

	if got := result.ValueAt(vm.Keyword("status")); got != vm.Keyword("lowered") {
		t.Fatalf("expected :lowered status, got %v (reason: %v)", got, result.ValueAt(vm.Keyword("reason")))
	}

	rendered := bindAndRenderGoClosures(t, result)
	if !strings.Contains(rendered, "rt.MakeNativeMultiArity") {
		t.Fatalf("expected multi-arity defn to lower via rt.MakeNativeMultiArity\n--- go ---\n%s", rendered)
	}
	if !strings.Contains(rendered, "func(ec *vm.ExecContext, arg0 vm.Value) vm.Value") {
		t.Fatalf("expected single-arg branch to lower as Go closure\n--- go ---\n%s", rendered)
	}
	if !strings.Contains(rendered, "func(ec *vm.ExecContext, arg0 vm.Value, arg1 vm.Value) vm.Value") {
		t.Fatalf("expected two-arg branch to lower as Go closure\n--- go ---\n%s", rendered)
	}
}

func TestLowerGoBridgeLowersUUIDConst(t *testing.T) {
	ensureLoader()

	fn := buildLispIR(t, `(defn a-uuid [] #uuid "123e4567-e89b-12d3-a456-426614174000")`)
	optimizeLispIR(t, fn)
	result := lowerGo(t, fn, ":bridge")

	if got := result.ValueAt(vm.Keyword("status")); got != vm.Keyword("lowered") {
		t.Fatalf("expected :lowered status, got %v", got)
	}
	rendered := bindAndRenderGoDecl(t, result)
	if !strings.Contains(rendered, `vm.ParseUUID("123e4567-e89b-12d3-a456-426614174000")`) {
		t.Fatalf("expected UUID const to lower through vm.ParseUUID with the bare canonical string\n--- go ---\n%s", rendered)
	}
}

func TestLowerGoBridgeLowersBigDecimalConst(t *testing.T) {
	ensureLoader()

	fn := buildLispIR(t, `(defn a-bigdec [] 123.456M)`)
	optimizeLispIR(t, fn)
	result := lowerGo(t, fn, ":bridge")

	if got := result.ValueAt(vm.Keyword("status")); got != vm.Keyword("lowered") {
		t.Fatalf("expected :lowered status, got %v", got)
	}
	rendered := bindAndRenderGoDecl(t, result)
	// str on a BigDecimal drops the M suffix, so the emitted parse string is the
	// plain numeric form that vm.MustBigDecimalFromString round-trips.
	if !strings.Contains(rendered, `vm.MustBigDecimalFromString("123.456")`) {
		t.Fatalf("expected BigDecimal const to lower through vm.MustBigDecimalFromString\n--- go ---\n%s", rendered)
	}
}

func TestLowerGoBridgeLowersRatioConst(t *testing.T) {
	ensureLoader()

	fn := buildLispIR(t, `(defn a-ratio [] 1/2)`)
	optimizeLispIR(t, fn)
	result := lowerGo(t, fn, ":bridge")

	if got := result.ValueAt(vm.Keyword("status")); got != vm.Keyword("lowered") {
		t.Fatalf("expected :lowered status, got %v", got)
	}
	rendered := bindAndRenderGoDecl(t, result)
	if !strings.Contains(rendered, `vm.MustRatioFromString("1/2")`) {
		t.Fatalf("expected Ratio const to lower through vm.MustRatioFromString\n--- go ---\n%s", rendered)
	}
}

func TestLowerGoBridgeLowersBigIntConst(t *testing.T) {
	ensureLoader()

	// BigInt satisfies integer? but not int?, so it must NOT lower through the
	// native int-lit path (gogen/int-lit can't render an arbitrary-precision
	// *vm.BigInt — it produced an ExceptionInfo that leaked into the func body).
	fn := buildLispIR(t, `(defn a-bigint [] 12345678901234567890N)`)
	optimizeLispIR(t, fn)
	result := lowerGo(t, fn, ":bridge")

	if got := result.ValueAt(vm.Keyword("status")); got != vm.Keyword("lowered") {
		t.Fatalf("expected :lowered status, got %v", got)
	}
	rendered := bindAndRenderGoDecl(t, result)
	if !strings.Contains(rendered, `vm.MustBigIntFromString("12345678901234567890")`) {
		t.Fatalf("expected BigInt const to lower through vm.MustBigIntFromString\n--- go ---\n%s", rendered)
	}
}

func TestLowerGoBridgeLowersZeroArgVariadicOp(t *testing.T) {
	ensureLoader()

	// (+) with zero args: build-builtin-op built an empty arg vector, then
	// fold-binary-chain indexed (nth args 0) out of bounds during IR build.
	// 0-arg must fall back to a normal call (runtime + returns 0).
	fn := buildLispIR(t, `(defn z [] (+))`)
	optimizeLispIR(t, fn)
	result := lowerGo(t, fn, ":bridge")

	if got := result.ValueAt(vm.Keyword("status")); got != vm.Keyword("lowered") {
		t.Fatalf("expected :lowered status, got %v", got)
	}
}

func TestLowerGoBridgeLowersEmptyDo(t *testing.T) {
	ensureLoader()

	// (if true (do)) — the empty (do) is `when`-without-body's expansion. build-do
	// returned nil (Clojure nil, not an InstId), so the if's true branch passed a
	// nil block-arg; typeinfer's compute-uses then did (nth acc nil) → crash.
	fn := buildLispIR(t, `(defn w [] (if true (do)))`)
	optimizeLispIR(t, fn)
	result := lowerGo(t, fn, ":bridge")

	if got := result.ValueAt(vm.Keyword("status")); got != vm.Keyword("lowered") {
		t.Fatalf("expected :lowered status, got %v", got)
	}
}

func TestLowerGoBridgeLowersEmptyLetBody(t *testing.T) {
	ensureLoader()

	// (if true (let [x 1])) — empty `let` body is the same class as empty (do):
	// `when-first` without a body expands to (let* [x (first s)]). build-let used
	// the same body loop and returned a bare nil, crashing typeinfer as above.
	fn := buildLispIR(t, `(defn w [] (if true (let* [x 1])))`)
	optimizeLispIR(t, fn)
	result := lowerGo(t, fn, ":bridge")

	if got := result.ValueAt(vm.Keyword("status")); got != vm.Keyword("lowered") {
		t.Fatalf("expected :lowered status, got %v", got)
	}
}

func TestLowerGoBridgeLowersDefWithValue(t *testing.T) {
	ensureLoader()

	// (def x v) — interns x at runtime (rt.InternVar, NOT LookupVar which only
	// resolves an existing var) and sets its root; result is the var.
	fn := buildLispIR(t, `(defn d [] (def dvar 1))`)
	optimizeLispIR(t, fn)
	result := lowerGo(t, fn, ":bridge")

	if got := result.ValueAt(vm.Keyword("status")); got != vm.Keyword("lowered") {
		t.Fatalf("expected :lowered status, got %v", got)
	}
	rendered := bindAndRenderGoDecl(t, result)
	if !strings.Contains(rendered, `rt.InternVar("`) || !strings.Contains(rendered, `"dvar")`) {
		t.Fatalf("expected def to intern via rt.InternVar(ns, \"dvar\")\n--- go ---\n%s", rendered)
	}
	if !strings.Contains(rendered, ".SetRoot(vm.Int(1))") {
		t.Fatalf("expected def value to set the var root\n--- go ---\n%s", rendered)
	}
}

func TestLowerGoBridgeLowersDefNoValue(t *testing.T) {
	ensureLoader()

	// (def x) — forward declaration: intern the var, leave its root unaffected.
	fn := buildLispIR(t, `(defn d [] (def dvar))`)
	optimizeLispIR(t, fn)
	result := lowerGo(t, fn, ":bridge")

	if got := result.ValueAt(vm.Keyword("status")); got != vm.Keyword("lowered") {
		t.Fatalf("expected :lowered status, got %v", got)
	}
	rendered := bindAndRenderGoDecl(t, result)
	if !strings.Contains(rendered, `rt.InternVar("`) {
		t.Fatalf("expected (def x) to intern via rt.InternVar\n--- go ---\n%s", rendered)
	}
	if strings.Contains(rendered, ".SetRoot(") {
		t.Fatalf("expected no-value def to leave root unaffected (no SetRoot)\n--- go ---\n%s", rendered)
	}
}

func TestLowerGoBridgeDefEmitsDynamicMeta(t *testing.T) {
	ensureLoader()

	// (def ^:dynamic x v) — the lowered Go must reproduce the bytecode
	// defCompiler's var setup: intern, apply the meta map (which carries the
	// :dynamic flag), then set the root. Without this the runtime-interned var
	// silently loses its dynamic flag / metadata.
	fn := buildLispIR(t, `(defn d [] (def ^:dynamic dynmetav 1))`)
	optimizeLispIR(t, fn)
	result := lowerGo(t, fn, ":bridge")

	rendered := bindAndRenderGoDecl(t, result)
	if !strings.Contains(rendered, "rt.ApplyVarMeta(") {
		t.Fatalf("expected rt.ApplyVarMeta for ^:dynamic def\n--- go ---\n%s", rendered)
	}
	if !strings.Contains(rendered, `vm.Keyword("dynamic")`) {
		t.Fatalf("expected emitted meta to carry :dynamic\n--- go ---\n%s", rendered)
	}
	if !strings.Contains(rendered, ".SetRoot(vm.Int(1))") {
		t.Fatalf("expected def value to still set the var root\n--- go ---\n%s", rendered)
	}
}

func TestLowerGoBridgeDefEmitsDocstringMeta(t *testing.T) {
	ensureLoader()

	// (def x "doc" v) — the docstring becomes :doc metadata (exactly as the
	// bytecode defCompiler merges it), so the lowered Go must emit it.
	fn := buildLispIR(t, `(defn d [] (def docmetav "the doc" 1))`)
	optimizeLispIR(t, fn)
	result := lowerGo(t, fn, ":bridge")

	rendered := bindAndRenderGoDecl(t, result)
	if !strings.Contains(rendered, "rt.ApplyVarMeta(") ||
		!strings.Contains(rendered, `vm.Keyword("doc")`) ||
		!strings.Contains(rendered, `vm.String("the doc")`) {
		t.Fatalf("expected docstring to lower into :doc meta\n--- go ---\n%s", rendered)
	}
	if !strings.Contains(rendered, ".SetRoot(vm.Int(1))") {
		t.Fatalf("expected def value to still set the var root\n--- go ---\n%s", rendered)
	}
}

func TestLowerGoBridgeDefNoMetaOmitsApplyVarMeta(t *testing.T) {
	ensureLoader()

	// A plain (def x v) carries no metadata, so no rt.ApplyVarMeta call should
	// be emitted — only intern + SetRoot.
	fn := buildLispIR(t, `(defn d [] (def plainmetav 1))`)
	optimizeLispIR(t, fn)
	result := lowerGo(t, fn, ":bridge")

	rendered := bindAndRenderGoDecl(t, result)
	if strings.Contains(rendered, "rt.ApplyVarMeta(") {
		t.Fatalf("plain def must not emit rt.ApplyVarMeta\n--- go ---\n%s", rendered)
	}
}

func TestBuildDefAppliesVarMetaAndDynamicFlag(t *testing.T) {
	ensureLoader()

	// build-def interns the var at build time (like the bytecode defCompiler's
	// compile-time LookupOrAdd), so it must ALSO apply the metadata/flags then —
	// otherwise the bytecode-lowered path drops ^:dynamic / type hints.
	buildLispIR(t, `(defn d [] (def ^:dynamic ^{:tag (quote Integer)} dynflagprobe 1))`)

	v := rt.NS(rt.NameCoreNS).Lookup(vm.Symbol("dynflagprobe"))
	vr, ok := v.(*vm.Var)
	if !ok {
		t.Fatalf("dynflagprobe not interned as a Var, got %T", v)
	}
	if !vr.IsDynamic() {
		t.Fatalf("expected build-def to mark ^:dynamic var dynamic")
	}
	meta := vr.Meta()
	m, ok := meta.(interface {
		ValueAt(vm.Value) vm.Value
	})
	if !ok {
		t.Fatalf("expected var meta to be a map, got %T", meta)
	}
	if got := m.ValueAt(vm.Keyword("tag")); got == vm.NIL {
		t.Fatalf("expected :tag type hint preserved in var meta, got %v", meta)
	}
}

func TestBuildDefThreeArgRequiresStringDoc(t *testing.T) {
	ensureLoader()

	// (def x non-string v) is invalid: the 3-arg form's middle argument must be
	// a docstring. build-def must reject it rather than silently treating the
	// non-string as a discarded value (matching the bytecode defCompiler).
	err := runLispExprErr(`(ir.build/build-fn (quote (defn d [] (def badx 1 2))))`)
	if err == nil {
		t.Fatalf("expected build error for 3-arg def with non-string docstring")
	}
}

func TestLowerGoBridgeLowersEmptyFnBody(t *testing.T) {
	ensureLoader()

	// (defn f []) — empty body returns nil. build-body-result materialises a
	// nil-const so the fn has a typed return; previously :return [] gave
	// result-node nothing to type → "unsupported result type".
	fn := buildLispIR(t, `(defn f [])`)
	optimizeLispIR(t, fn)
	result := lowerGo(t, fn, ":bridge")

	if got := result.ValueAt(vm.Keyword("status")); got != vm.Keyword("lowered") {
		t.Fatalf("expected :lowered status, got %v", got)
	}
	rendered := bindAndRenderGoDecl(t, result)
	if !strings.Contains(rendered, "return vm.NIL") {
		t.Fatalf("expected empty-body fn to return vm.NIL\n--- go ---\n%s", rendered)
	}
}

func TestLowerGoBridgeLowersRecordCtorShorthand(t *testing.T) {
	ensureLoader()

	// (Name. args...) record-constructor shorthand rewrites to (->Name args...),
	// the positional ctor defrecord defines. Define the record so ->TCtor exists.
	runLispExpr(t, `(defrecord TCtor [a b])`)
	fn := buildLispIR(t, `(defn g [] (TCtor. 1 2))`)
	optimizeLispIR(t, fn)
	result := lowerGo(t, fn, ":bridge")

	if got := result.ValueAt(vm.Keyword("status")); got != vm.Keyword("lowered") {
		t.Fatalf("expected :lowered status, got %v", got)
	}
	rendered := bindAndRenderGoDecl(t, result)
	if !strings.Contains(rendered, "->TCtor") {
		t.Fatalf("expected (TCtor. ...) to lower as a call to ->TCtor\n--- go ---\n%s", rendered)
	}
}

func TestLowerGoStrictVecDestructureDefn(t *testing.T) {
	ensureLoader()

	fn := buildLispIR(t, `(defn vec-dest [x [a b]] (+ x a b))`)
	optimizeLispIR(t, fn)
	result := lowerGo(t, fn, ":strict")

	if got := result.ValueAt(vm.Keyword("status")); got != vm.Keyword("lowered") {
		t.Fatalf("expected :lowered status, got %v (reason: %v)", got, result.ValueAt(vm.Keyword("reason")))
	}

	rendered := bindAndRenderGoDecl(t, result)
	if !strings.Contains(rendered, "func VecDest(") {
		t.Fatalf("expected func decl\n--- go ---\n%s", rendered)
	}
	if !strings.Contains(rendered, "rt.AddValue") && !strings.Contains(rendered, "+") {
		t.Fatalf("expected arithmetic in lowered body\n--- go ---\n%s", rendered)
	}
}

func TestLowerGoStrictMapKeysDestructureDefn(t *testing.T) {
	ensureLoader()

	fn := buildLispIR(t, `(defn map-dest [{:keys [a b]}] (+ a b))`)
	optimizeLispIR(t, fn)
	result := lowerGo(t, fn, ":strict")

	if got := result.ValueAt(vm.Keyword("status")); got != vm.Keyword("lowered") {
		t.Fatalf("expected :lowered status, got %v (reason: %v)", got, result.ValueAt(vm.Keyword("reason")))
	}

	rendered := bindAndRenderGoDecl(t, result)
	// Destructured locals don't carry an inferred numeric type, so + on
	// them routes through rt.AddValue instead of a Go-native `+`.
	if !strings.Contains(rendered, "rt.AddValue") && !strings.Contains(rendered, "+") {
		t.Fatalf("expected arithmetic in lowered body\n--- go ---\n%s", rendered)
	}
}

func TestLowerGoStrictNestedDestructureDefn(t *testing.T) {
	ensureLoader()

	fn := buildLispIR(t, `(defn nested-dest [[a {:keys [b]}]] (+ a b))`)
	optimizeLispIR(t, fn)
	result := lowerGo(t, fn, ":strict")

	if got := result.ValueAt(vm.Keyword("status")); got != vm.Keyword("lowered") {
		t.Fatalf("expected :lowered status, got %v (reason: %v)", got, result.ValueAt(vm.Keyword("reason")))
	}

	rendered := bindAndRenderGoDecl(t, result)
	if !strings.Contains(rendered, "rt.AddValue") && !strings.Contains(rendered, "+") {
		t.Fatalf("expected arithmetic in lowered body\n--- go ---\n%s", rendered)
	}
}

func TestLowerGoNoSelfAssignment(t *testing.T) {
	ensureLoader()
	fn := buildLispIR(t, `(defn test-loop [x y]
	                       (loop [a x b y]
	                         (if (not= a 0)
	                           (recur a b)
	                           b)))`)
	seedArgTypes(t, fn, "[:int :int]")
	optimizeLispIR(t, fn)
	result := lowerGo(t, fn, ":strict")
	rendered := bindAndRenderGoDecl(t, result)
	for _, line := range strings.Split(rendered, "\n") {
		trimmed := strings.TrimSpace(line)
		if strings.Contains(trimmed, "=") && !strings.HasPrefix(trimmed, "//") {
			parts := strings.Split(trimmed, "=")
			if len(parts) == 2 {
				lhs := strings.TrimSpace(parts[0])
				rhs := strings.TrimSpace(parts[1])
				if lhs != "" && lhs == rhs {
					t.Fatalf("self-assignment emitted: %q\n--- go ---\n%s", trimmed, rendered)
				}
			}
		}
	}
}

func TestBlockParamsCarrySourceName(t *testing.T) {
	ensureLoader()
	fn := buildLispIR(t, `(defn sum [n] (loop [i 0 acc 0] (if (= i n) acc (recur (+ i 1) (+ acc i)))))`)
	seedArgTypes(t, fn, "[:int]")
	passVarCounter++
	v := fmt.Sprintf("*bp-%d*", passVarCounter)
	rt.NS(rt.NameCoreNS).Def(v, fn)
	out := runLispExpr(t, fmt.Sprintf(`
	  (let [f %s
	        params (mapcat (fn [b] (ir/block-params b f)) (ir/blocks f))
	        named  (filter (fn [p]
	                         (some (fn [si] (ir/source-info-symbol si))
	                               (ir/source-infos p f)))
	                       params)]
	    (pr-str [(count params) (count named)]))`, v))
	s := string(out.(vm.String))
	if strings.HasSuffix(s, " 0]") {
		t.Fatalf("no block params carry a source name: %s", s)
	}
}

func TestLowerGoReturnHintPreservesUserSourceSpan(t *testing.T) {
	ensureLoader()

	const sourceName = "return-hint-source.lg"
	const source = "\n\n(ir.build/build-fn '(defn hinted ^String []\n  (+ 1 2)))"
	c := compiler.NewCompiler(vm.NewConsts(), rt.NS(rt.NameCoreNS))
	c.SetSource(sourceName)
	_, fn, err := c.CompileMultiple(strings.NewReader(source))
	if err != nil {
		t.Fatalf("build hinted function: %v", err)
	}

	optimizeLispIR(t, fn)
	result := lowerGo(t, fn, ":strict")
	if got := result.ValueAt(vm.Keyword("status")); got != vm.Keyword("lowered") {
		t.Fatalf("expected :lowered status, got %v", got)
	}

	passVarCounter++
	varName := fmt.Sprintf("*hint-source-fn-%d*", passVarCounter)
	rt.NS(rt.NameCoreNS).Def(varName, fn)
	infos := runLispExpr(t, fmt.Sprintf(`
	  (vec (mapcat (fn [b]
	                 (mapcat (fn [nid] (ir/source-infos nid %s))
	                         (ir/block-insts b %s)))
	               (ir/blocks %s)))`, varName, varName, varName))

	found := false
	for _, value := range infos.Unbox().([]vm.Value) {
		boxed, ok := value.(*vm.Boxed)
		if !ok {
			continue
		}
		si, ok := boxed.Unbox().(vm.SourceInfo)
		if ok && si.File == sourceName && si.Line == 3 {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("lowered hinted function lost source span %s:4", sourceName)
	}
}

func TestLowerGoDotDotPreservesUserSourceSpan(t *testing.T) {
	ensureLoader()

	const sourceName = "dotdot-source.lg"
	const source = "\n\n(let [body (ir.passes.pipeline/expand-all\n              '(.. value (replace \"a\" \"b\")))]\n  (ir.build/build-fn (list 'defn 'chain (vector 'value) body)))"
	c := compiler.NewCompiler(vm.NewConsts(), rt.NS(rt.NameCoreNS))
	c.SetSource(sourceName)
	_, fn, err := c.CompileMultiple(strings.NewReader(source))
	if err != nil {
		t.Fatalf("build dotdot function: %v", err)
	}

	optimizeLispIR(t, fn)
	result := lowerGo(t, fn, ":strict")
	if got := result.ValueAt(vm.Keyword("status")); got != vm.Keyword("lowered") {
		t.Fatalf("expected :lowered status, got %v", got)
	}

	passVarCounter++
	varName := fmt.Sprintf("*dotdot-source-fn-%d*", passVarCounter)
	rt.NS(rt.NameCoreNS).Def(varName, fn)
	infos := runLispExpr(t, fmt.Sprintf(`
	  (vec (mapcat (fn [b]
	                 (mapcat (fn [nid] (ir/source-infos nid %s))
	                         (ir/block-insts b %s)))
	               (ir/blocks %s)))`, varName, varName, varName))

	found := false
	for _, value := range infos.Unbox().([]vm.Value) {
		boxed, ok := value.(*vm.Boxed)
		if !ok {
			continue
		}
		si, ok := boxed.Unbox().(vm.SourceInfo)
		if ok && si.File == sourceName && si.Line == 3 {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("lowered dotdot function lost source span %s:4", sourceName)
	}
}

func TestLowerGoCoalescesLineageByName(t *testing.T) {
	ensureLoader()
	fn := buildLispIR(t, `(defn sum [n] (loop [i 0 acc 0] (if (= i n) acc (recur (+ i 1) (+ acc i)))))`)
	seedArgTypes(t, fn, "[:int]")
	optimizeLispIR(t, fn)
	rendered := bindAndRenderGoDecl(t, lowerGo(t, fn, ":strict"))
	if regexp.MustCompile(`acc_\d+`).MatchString(rendered) {
		t.Fatalf("expected coalesced `acc`, found versioned acc_NN:\n%s", rendered)
	}
	if !strings.Contains(rendered, "acc") {
		t.Fatalf("expected `acc`:\n%s", rendered)
	}
}

func TestLowerGoReassignsInPlaceNoDiscardNet(t *testing.T) {
	ensureLoader()
	fn := buildLispIR(t, `(defn sum [n] (loop [i 0 acc 0] (if (= i n) acc (recur (+ i 1) (+ acc i)))))`)
	seedArgTypes(t, fn, "[:int]")
	optimizeLispIR(t, fn)
	rendered := bindAndRenderGoDecl(t, lowerGo(t, fn, ":strict"))
	// The `_, _, ... = v3, v6` discard net masks declared-but-unread locals
	// instead of not declaring them. Read-set gating must make it unnecessary.
	if regexp.MustCompile(`(?m)^\s*_(, _)+ = `).MatchString(rendered) {
		t.Fatalf("discard net still present\n--- go ---\n%s", rendered)
	}
}

// writeOnlyLocals returns declared locals (`var NAME T`) that are never read in
// the rendered Go: every occurrence is either the declaration or an assignment
// LHS. Such a local is a dead store — Go would reject it as declared-and-not-used
// (or ineffassign would flag it). callErr is excused (error plumbing).
func writeOnlyLocals(rendered string) []string {
	declRe := regexp.MustCompile(`^\s*var (\w+) `)
	declared := []string{}
	reads := map[string]int{}
	lines := strings.Split(rendered, "\n")
	for _, ln := range lines {
		if m := declRe.FindStringSubmatch(ln); m != nil {
			if m[1] != "callErr" {
				declared = append(declared, m[1])
			}
			continue
		}
		// Assignment? Split on the first " = " (not ":=", not "==").
		rhs := ln
		if idx := strings.Index(ln, " = "); idx >= 0 && !strings.Contains(ln[:idx], ":") {
			rhs = ln[idx+3:]
		}
		for _, name := range declared {
			if regexp.MustCompile(`\b` + regexp.QuoteMeta(name) + `\b`).MatchString(rhs) {
				reads[name]++
			}
		}
	}
	var dead []string
	for _, name := range declared {
		if reads[name] == 0 {
			dead = append(dead, name)
		}
	}
	return dead
}

func TestLowerGoDeadCallResultRoutedToBlank(t *testing.T) {
	ensureLoader()
	// `(vec (reverse path))` is built with the `(reverse path)` subexpression
	// duplicated; one copy is dead. The dead side-effecting call must be
	// discarded via `_, callErr =`, never stored in a declared-but-unread local.
	fn := buildLispIR(t, `(defn f [path] (vec (reverse path)))`)
	seedArgTypes(t, fn, "[:string]")
	optimizeLispIR(t, fn)
	rendered := bindAndRenderGoDecl(t, lowerGo(t, fn, ":strict"))
	if dead := writeOnlyLocals(rendered); len(dead) > 0 {
		t.Fatalf("declared-but-unread locals (dead stores): %v\n--- go ---\n%s", dead, rendered)
	}
}

func TestLowerGoCapturedNameNotShadowedByBlockParam(t *testing.T) {
	ensureLoader()
	// `bad` is captured by the closure AND used inside an if-branch, so it is
	// threaded through a block-param. If that param coalesces to "bad", it
	// shadows the lexical capture and (the init copy being a self-assign) is
	// never assigned — the closure then reads a zero value, and the outer `bad`
	// becomes unused. Captured names must stay versioned so the copy is real.
	fn := buildLispIR(t, `(defn h [xs] (let [bad (count xs)] (map (fn* [s] (if s (contains? bad s) nil)) xs)))`)
	optimizeLispIR(t, fn)
	rendered := bindAndRenderGoDecl(t, lowerGo(t, fn, ":strict"))
	if n := strings.Count(rendered, "var bad vm.Value"); n > 1 {
		t.Fatalf("captured `bad` shadowed by an inner block-param local (%d decls)\n--- go ---\n%s", n, rendered)
	}
}

func TestLowerGoInlinesConstantBlockParams(t *testing.T) {
	ensureLoader()
	// `:k` is carried through a staircase of merge block-params, each holding
	// only the constant. A constant block-param is freely re-materializable
	// (consts are block-free), so it must lower to the literal inline — no local,
	// no `vN = vm.Keyword("k")` forwarding copy. The function just returns :k.
	fn := buildLispIR(t, `(defn f [a b] (if a :k (if b :k :k)))`)
	seedArgTypes(t, fn, "[:any :any]")
	optimizeLispIR(t, fn)
	rendered := bindAndRenderGoDecl(t, lowerGo(t, fn, ":strict"))
	if m := regexp.MustCompile(`(?m)^\s*v\d+ = vm\.Keyword\("k"\)$`).FindString(rendered); m != "" {
		t.Fatalf("constant block-param not inlined: %q\n--- go ---\n%s", strings.TrimSpace(m), rendered)
	}
	if !strings.Contains(rendered, `return vm.Keyword("k")`) {
		t.Fatalf("expected `return vm.Keyword(\"k\")` (inlined const param)\n--- go ---\n%s", rendered)
	}
}

func TestLowerGoLowersVarOperandInSideEffectingCall(t *testing.T) {
	ensureLoader()
	// A `(var *ns*)` operand now lowers to rt.LookupVar(ns,name) (RC2), so a
	// push-binding!/pop-binding! call carrying it lowers cleanly instead of
	// forcing whole-function fallback. The side-effecting calls must still be
	// PRESENT in the rendered Go (never silently dropped) — that invariant is
	// the original point of this test and is preserved by the assertions below.
	fn := buildLispIR(t, `(defn cf [form caller-ns]
	  (do
	    (push-binding! (var *ns*) (first caller-ns))
	    (let [r (do (count form))]
	      (do (pop-binding! (var *ns*)) r))))`)
	optimizeLispIR(t, fn)
	result := lowerGo(t, fn, ":bridge")
	if got := result.ValueAt(vm.Keyword("status")); got != vm.Keyword("lowered") {
		t.Fatalf("expected :lowered now that (var *ns*) lowers, got %v reason=%v",
			got, result.ValueAt(vm.Keyword("reason")))
	}
	rendered := bindAndRenderGoDecl(t, result)
	// The var operand renders via rt.LookupVar; both side-effecting binding
	// calls survive (not dropped).
	for _, want := range []string{
		`rt.LookupVar("core", "*ns*")`,
		`"push-binding!"`,
		`"pop-binding!"`,
	} {
		if !strings.Contains(rendered, want) {
			t.Fatalf("rendered Go missing %q\n%s", want, rendered)
		}
	}
}

// TestLowerGoCharLiteral (ITER-0001): character literals lower to vm.Char, and
// in a primitive-typed (char-returning) context they UNBOX to a vm.Char-typed
// return rather than vm.Value — consistent with int. Before the fix, build-form
// had no char? case and threw "unrecognized form".
func TestLowerGoCharLiteral(t *testing.T) {
	ensureLoader()

	fn := buildLispIR(t, `(defn whitespace? [c] (or (= c \space) (= c \tab)))`)
	optimizeLispIR(t, fn)
	result := lowerGo(t, fn, ":bridge")
	if got := result.ValueAt(vm.Keyword("status")); got != vm.Keyword("lowered") {
		t.Fatalf("char-literal defn should lower; got %v reason=%v", got, result.ValueAt(vm.Keyword("reason")))
	}
	if r := bindAndRenderGoDecl(t, result); !strings.Contains(r, `vm.Char(' ')`) {
		t.Fatalf("expected vm.Char(' ')\n%s", r)
	}

	fn2 := buildLispIR(t, `(defn ch [] \a)`)
	optimizeLispIR(t, fn2)
	result2 := lowerGo(t, fn2, ":bridge")
	r2 := bindAndRenderGoDecl(t, result2)
	if !strings.Contains(r2, "func Ch(ec *vm.ExecContext) vm.Char") {
		t.Fatalf("expected char return to UNBOX to vm.Char\n%s", r2)
	}
}

// With a same-ns single-arity sibling registered in *lowered-registry*, an
// intra-ns call lowers to a direct Go call (no InvokeValue / LookupVar).
func TestLowerGoIntraNsCallLiftsToDirect(t *testing.T) {
	ensureLoader()
	// Define a dummy callee function in the core namespace so the symbol resolves.
	runLispExpr(t, `(defn callee [x] x)`)
	fn := buildLispIR(t, `(defn caller [y] (callee y))`)
	optimizeLispIR(t, fn)
	passVarCounter++
	varName := fmt.Sprintf("*lower-go-direct-%d*", passVarCounter)
	rt.NS(rt.NameCoreNS).Def(varName, fn)

	// Get the var reference and set it directly
	lowerGoNS := rt.NS("ir.lower-go")
	if lowerGoNS == nil {
		t.Fatalf("ir.lower-go namespace not found")
	}
	loweredRegistryVar := lowerGoNS.LookupLocal(vm.Symbol("*lowered-registry*"))
	if loweredRegistryVar == nil {
		t.Fatalf("*lowered-registry* var not found")
	}

	// Register `callee` as a same-ns single-arity sibling, matching the shape
	// lower-go/registry-entry-from-result produces. Key is [ns-sym name arity];
	// an unqualified intra-ns call matches by name+arity (ns optional), so the
	// key's ns is not load-bearing here.
	registryKey := vm.NewPersistentVector([]vm.Value{
		vm.Symbol("core"), vm.String("callee"), vm.Int(1),
	})
	registryEntry := vm.NewPersistentMap([]vm.Value{
		vm.Keyword("go-name"), vm.String("callee"),
		vm.Keyword("arity"), vm.Int(1),
		vm.Keyword("needs-error?"), vm.FALSE,
		vm.Keyword("param-specs"), vm.NewPersistentVector([]vm.Value{vm.String("vm.Value")}),
		vm.Keyword("result-spec"), vm.String("vm.Value"),
		vm.Keyword("native?"), vm.FALSE,
		vm.Keyword("go-pkg"), vm.NIL,
	})
	registryMap := vm.NewPersistentMap([]vm.Value{registryKey, registryEntry})
	oldVal := loweredRegistryVar.Deref()
	loweredRegistryVar.SetRoot(registryMap)
	defer loweredRegistryVar.SetRoot(oldVal)

	v := runLispExpr(t, fmt.Sprintf(
		`(gogen/render (:decl (ir.lower-go/lower %s :bridge)))`, varName))
	s, ok := v.(vm.String)
	if !ok {
		t.Fatalf("expected rendered Go string, got %T", v)
	}
	got := string(s)
	if !strings.Contains(got, "callee(") {
		t.Fatalf("expected a direct callee(...) call:\n%s", got)
	}
	if strings.Contains(got, "InvokeValue") {
		t.Fatalf("expected NO InvokeValue for the lifted intra-ns call:\n%s", got)
	}
}

// With *lowered-registry* empty (the default), behavior is unchanged: the call
// stays on the rt.InvokeValue / LookupVar path. Guards the bytecode path.
func TestLowerGoCallDefaultStaysInvokeValue(t *testing.T) {
	ensureLoader()
	// Define a dummy callee function so the symbol resolves.
	runLispExpr(t, `(defn callee [x] x)`)
	fn := buildLispIR(t, `(defn caller [y] (callee y))`)
	optimizeLispIR(t, fn)
	passVarCounter++
	varName := fmt.Sprintf("*lower-go-noopt-%d*", passVarCounter)
	rt.NS(rt.NameCoreNS).Def(varName, fn)
	v := runLispExpr(t, fmt.Sprintf(
		`(gogen/render (:decl (ir.lower-go/lower %s :bridge)))`, varName))
	got := string(v.(vm.String))
	if !strings.Contains(got, "InvokeValue") {
		t.Fatalf("expected InvokeValue when *lowered-registry* is empty:\n%s", got)
	}
}

func TestLowerGoWarnsWhenKnownDirectCandidateFallsBack(t *testing.T) {
	ensureLoader()
	runLispExpr(t, `(defn warning-callee [x] x)`)

	const sourceName = "lower-warning-source.lg"
	const source = "\n\n(ir.build/build-fn '(defn warning-caller [y]\n  (warning-callee y)))"
	c := compiler.NewCompiler(vm.NewConsts(), rt.CoreNS).SetSource(sourceName)
	_, fn, err := c.CompileMultiple(strings.NewReader(source))
	if err != nil {
		t.Fatal(err)
	}
	optimizeLispIR(t, fn)

	lowerGoNS := rt.NS("ir.lower-go")
	registryVar := lowerGoNS.LookupLocal(vm.Symbol("*lowered-registry*"))
	registryKey := vm.NewPersistentVector([]vm.Value{
		vm.Symbol("core"), vm.String("warning-callee"), vm.Int(1),
	})
	registryEntry := vm.NewPersistentMap([]vm.Value{
		vm.Keyword("go-name"), vm.String("warningCallee"),
		vm.Keyword("arity"), vm.Int(1),
		vm.Keyword("needs-error?"), vm.FALSE,
		vm.Keyword("param-specs"), vm.NewPersistentVector([]vm.Value{vm.String("unsupported.Type")}),
		vm.Keyword("result-spec"), vm.String("vm.Value"),
		vm.Keyword("native?"), vm.FALSE,
		vm.Keyword("go-pkg"), vm.NIL,
	})
	oldRegistry := registryVar.Root()
	registryVar.SetRoot(vm.NewPersistentMap([]vm.Value{registryKey, registryEntry}))
	defer registryVar.SetRoot(oldRegistry)

	warnVar := rt.CoreNS.LookupLocal(vm.Symbol("*warn-on-reflection*"))
	oldWarning := warnVar.Root()
	warnVar.SetRoot(vm.TRUE)
	defer warnVar.SetRoot(oldWarning)
	var output bytes.Buffer
	restore := rt.SetReflectionWarningWriter(&output)
	defer restore()
	rt.ResetReflectionWarnings()

	first := lowerGo(t, fn, ":bridge")
	second := lowerGo(t, fn, ":bridge")
	for _, result := range []*vm.PersistentMap{first, second} {
		rendered := bindAndRenderGoDecl(t, result)
		if !strings.Contains(rendered, "InvokeValueEC") {
			t.Fatalf("expected fallback trampoline:\n%s", rendered)
		}
	}
	got := output.String()
	if count := strings.Count(got, "reflection warning"); count != 1 {
		t.Fatalf("warning count = %d, want once for the fallback site:\n%s", count, got)
	}
	if !strings.Contains(got, sourceName+":4:") || !strings.Contains(got, "direct-native-fallback") {
		t.Fatalf("warning lost lowering source/kind:\n%s", got)
	}

	output.Reset()
	rt.ResetReflectionWarnings()
	directEntry := registryEntry.Assoc(
		vm.Keyword("param-specs"),
		vm.NewPersistentVector([]vm.Value{vm.String("vm.Value")}),
	).(vm.Value)
	registryVar.SetRoot(vm.NewPersistentMap([]vm.Value{registryKey, directEntry}))
	direct := lowerGo(t, fn, ":bridge")
	if rendered := bindAndRenderGoDecl(t, direct); strings.Contains(rendered, "InvokeValueEC") {
		t.Fatalf("supported candidate did not lower directly:\n%s", rendered)
	}
	if output.Len() != 0 {
		t.Fatalf("successfully direct-lowered call warned: %s", output.String())
	}
}

func TestLowerGoDoesNotWarnForUnrelatedGenericCall(t *testing.T) {
	ensureLoader()
	fn := buildLispIR(t, `(defn generic-caller [f x] (f x))`)
	optimizeLispIR(t, fn)

	warnVar := rt.CoreNS.LookupLocal(vm.Symbol("*warn-on-reflection*"))
	oldWarning := warnVar.Root()
	warnVar.SetRoot(vm.TRUE)
	defer warnVar.SetRoot(oldWarning)
	var output bytes.Buffer
	restore := rt.SetReflectionWarningWriter(&output)
	defer restore()
	rt.ResetReflectionWarnings()

	lowerGo(t, fn, ":bridge")
	if output.Len() != 0 {
		t.Fatalf("unrelated generic IFn dispatch warned: %s", output.String())
	}
}

// End-to-end: lower-ns-to-go discovers the lowered sibling and lifts the
// intra-ns call (caller -> callee) to a direct Go call.
func TestLowerNsToGoLiftsIntraNsCall(t *testing.T) {
	ensureLoader()
	// Intern the siblings into the target ns BEFORE lowering, mirroring the real
	// loader (which defs every fn into its ns before lowering runs). This makes
	// the unqualified `callee` call resolve to directtest/callee — not the
	// clojure.core fallback — so the intra-ns direct-call match fires. Done in a
	// single eval with explicit (intern ns sym) so it doesn't depend on in-ns
	// persisting across separate runLispExpr calls.
	v := runLispExpr(t,
		`(do (create-ns (quote directtest))
		     (intern (quote directtest) (quote callee))
		     (intern (quote directtest) (quote caller))
		     (ir.passes.pipeline/lower-ns-to-go "directtest" (quote directtest)
		       [(quote (defn callee [x] x)) (quote (defn caller [y] (callee y)))]))`)
	got := string(v.(vm.String))
	// With two-pass lowering in place:
	// - pass 1 discovers callee as override-eligible (single-arity, vm.Value uniform)
	// - pass 2 re-lowers with *lowered-registry* bound
	// - caller should emit a direct callee(...) call, NOT InvokeValue+LookupVar
	hasDirectCall := strings.Contains(got, "Callee(") && !regexp.MustCompile(`InvokeValue\([^\n]*LookupVar\([^\n]*"callee"`).MatchString(got)
	if !hasDirectCall {
		t.Fatalf("expected direct Callee(...) call (no InvokeValue+LookupVar for callee) in:\n%s", got)
	}
}

// A cross-namespace callee that stays on the trampoline (clojure.core/str —
// variadic, so it is NOT a fixed-arity native-direct target) is lifted to
// cached-var IFn dispatch — it no longer pays a per-call rt.LookupVar at the
// call site. (count, formerly used here, is now a native-direct call into
// corefns.Count, so it no longer exercises the cached-var fallback.)
// Cross-ns cached-var dispatch: a call to a non-native fn in another namespace
// lifts to shared rt.CachedVarFnEC IFn dispatch. Uses a user-defined fn (uxns/uxfn)
// rather than a core primitive — core primitives like str/deref are now //lg:
// native and direct-link, so they no longer exercise this path; a user fn always
// does.
func TestLowerNsToGoLiftsCrossNsCall(t *testing.T) {
	ensureLoader()
	runLispExpr(t, `(create-ns (quote uxns))`)
	runLispExpr(t, `(intern (quote uxns) (quote uxfn) (fn* [x] x))`)
	runLispExpr(t, `(create-ns (quote directtest2))`)
	v := runLispExpr(t,
		`(ir.passes.pipeline/lower-ns-to-go "directtest2" (quote directtest2)
		   [(quote (defn caller2 [y] (uxns/uxfn y)))])`)
	src := string(v.(vm.String))
	f := parseLoweredGo(t, src)
	caller, ok := findFunc(f, func(n string) bool { return n == "Caller2" })
	if !ok {
		t.Fatalf("no Caller2 in:\n%s", src)
	}
	if _, ok := findIFnDispatch(caller.Body); !ok {
		t.Fatalf("expected cross-ns call to lift to cached-var IFn dispatch:\n%s", src)
	}
	if callsLookupVarNamed(caller, "uxfn") {
		t.Fatalf("caller2 must not do a per-call rt.LookupVar for uxfn:\n%s", src)
	}
}

// IFn-dispatch lowering: a cross-ns callee (clojure.core/count) makes the
// lowered package declare a package-level cached `var __v_* *vm.Var`. Resolution
// + memoization happen at the call site via the shared rt.CachedVarFnEC helper (no
// per-callee accessor func is emitted), and NOT eagerly in init() — blank-
// imported lowered packages run init() before the bundle replay loads
// namespaces, where the lookup would return nil.
//
// Assertions are structural (go/ast), not regex over rendered text.
func TestLowerGoCrossNsEmitsCachedVar(t *testing.T) {
	ensureLoader()
	runLispExpr(t, `(create-ns (quote uxns))`)
	runLispExpr(t, `(intern (quote uxns) (quote uxfn) (fn* [x] x))`)
	runLispExpr(t, `(create-ns (quote crossnsvar))`)
	v := runLispExpr(t,
		`(ir.passes.pipeline/lower-ns-to-go "crossnsvar" (quote crossnsvar)
		   [(quote (defn caller3 [y] (uxns/uxfn y)))])`)
	src := string(v.(vm.String))
	f := parseLoweredGo(t, src)

	isStrVar := func(n string) bool {
		return strings.HasPrefix(n, "__v_") && strings.HasSuffix(n, "uxfn")
	}

	// 1. package-level cached *vm.Var decl for str.
	name, typ, ok := findPkgVar(f, isStrVar)
	if !ok {
		t.Fatalf("expected package-level cached var for str:\n%s", src)
	}
	if typ != "*vm.Var" {
		t.Fatalf("cached var %s has type %q, want *vm.Var", name, typ)
	}

	// 2. the call site resolves it via the shared rt.CachedVarFnEC helper, and NO
	//    per-callee accessor func is emitted (that bloat is what rt.CachedVarFnEC
	//    replaces).
	if _, ok := findIFnDispatch(f); !ok {
		t.Fatalf("expected rt.CachedVarFnEC IFn dispatch for str:\n%s", src)
	}
	if _, ok := findFunc(f, func(n string) bool { return strings.HasPrefix(n, "__getv_") }); ok {
		t.Fatalf("no per-callee accessor func should be emitted (use rt.CachedVarFnEC):\n%s", src)
	}

	// 3. resolution is lazy: no init() may eagerly call rt.LookupVar (that would
	//    cache nil before bundle replay loads namespaces).
	for _, in := range initFuncs(f) {
		if callsLookupVarNamed(in, "str") {
			t.Fatalf("cached var must NOT be resolved eagerly in init():\n%s", src)
		}
	}
}

// Task 2 (IFn-dispatch lowering): a cross-ns call lowers its CALL SITE to the
// cached-var IFn dispatch
//
//	ec.Invoke(rt.CachedVarFnEC(ec, &__v_<ns>_<name>, "ns", "name"), []vm.Value{...})
//
// keeping the per-call .Deref() as the override seam, and NO per-call
// rt.LookupVar at the call site.
func TestLowerGoCrossNsCallLiftsToIFn(t *testing.T) {
	ensureLoader()
	runLispExpr(t, `(create-ns (quote uxns))`)
	runLispExpr(t, `(intern (quote uxns) (quote uxfn) (fn* [x] x))`)
	runLispExpr(t, `(create-ns (quote crossnsifn))`)
	v := runLispExpr(t,
		`(ir.passes.pipeline/lower-ns-to-go "crossnsifn" (quote crossnsifn)
		   [(quote (defn caller4 [y] (uxns/uxfn y)))])`)
	src := string(v.(vm.String))
	f := parseLoweredGo(t, src)

	caller, ok := findFunc(f, func(n string) bool { return n == "Caller4" })
	if !ok {
		t.Fatalf("no Caller4 in:\n%s", src)
	}
	d, ok := findIFnDispatch(caller.Body)
	if !ok {
		t.Fatalf("expected cached-var IFn dispatch in caller4:\n%s", src)
	}
	if d.nargs != 1 {
		t.Fatalf("Invoke got %d args, want 1", d.nargs)
	}
	if !strings.HasSuffix(d.varName, "uxfn") {
		t.Fatalf("dispatch var %q does not target uxfn", d.varName)
	}
	if d.nsArg != "uxns" || d.nameArg != "uxfn" {
		t.Fatalf("CachedVarFnEC resolves (%q,%q), want (uxns,uxfn)", d.nsArg, d.nameArg)
	}
	// The call site must NOT do a per-call rt.LookupVar for str anymore.
	if callsLookupVarNamed(caller, "str") {
		t.Fatalf("caller4 still does a per-call rt.LookupVar for str:\n%s", src)
	}
}

// Task 2: a callee that is NOT a static load-var (here, an invoked parameter)
// must stay on the rt.InvokeValue trampoline — cached-var dispatch only applies
// to resolvable vars.
func TestLowerGoNonVarCallStaysTrampoline(t *testing.T) {
	ensureLoader()
	runLispExpr(t, `(create-ns (quote nonvarcall))`)
	v := runLispExpr(t,
		`(ir.passes.pipeline/lower-ns-to-go "nonvarcall" (quote nonvarcall)
		   [(quote (defn apply1 [f y] (f y)))])`)
	src := string(v.(vm.String))
	f := parseLoweredGo(t, src)

	caller, ok := findFunc(f, func(n string) bool { return n == "Apply1" })
	if !ok {
		t.Fatalf("no Apply1 in:\n%s", src)
	}
	if _, ok := findIFnDispatch(caller.Body); ok {
		t.Fatalf("calling a parameter must NOT use cached-var dispatch:\n%s", src)
	}
	if !callsInvokeValue(caller) {
		t.Fatalf("expected rt.InvokeValue trampoline for a parameter call:\n%s", src)
	}
}

// Task 3 (decision: fall back): (deref x) is itself a cross-ns call to
// clojure.core/deref, so it is already lifted to cached-var IFn dispatch by
// the Task-2 path — eliminating the per-call rt.LookupVar. We deliberately do
// NOT lower it to a direct x.(vm.IDeref).Deref(): there is no vm.IDeref Go
// interface, and protocol-based derefables (IDerefProtocol/iderefAdapter) have
// no Go Deref() method, so a type-assert would panic. This pins that the
// optimized cached-var dispatch is used and no IDeref assertion is emitted.
// deref is now a //lg: native primitive (pkg/rt/native_prims.go), so a call to
// it direct-links to rt.Deref rather than going through cached-var IFn dispatch.
// (The cached-var cross-ns mechanism is still exercised by the cross-ns tests
// below, which call a user-defined fn that is never native.)
func TestLowerGoDerefDirectLinks(t *testing.T) {
	ensureLoader()
	runLispExpr(t, `(create-ns (quote derefns))`)
	v := runLispExpr(t,
		`(ir.passes.pipeline/lower-ns-to-go "derefns" (quote derefns)
		   [(quote (defn dr [a] (deref a)))])`)
	src := string(v.(vm.String))

	if !strings.Contains(src, "rt.Deref(") {
		t.Fatalf("expected deref to direct-link to rt.Deref, got:\n%s", src)
	}
	caller, ok := findFunc(parseLoweredGo(t, src), func(n string) bool { return n == "Dr" })
	if !ok {
		t.Fatalf("no Dr in:\n%s", src)
	}
	if callsLookupVarNamed(caller, "deref") {
		t.Fatalf("dr must not do a per-call rt.LookupVar for deref:\n%s", src)
	}
}

func TestLowerGoStrictExactDTypeArgStaysConcrete(t *testing.T) {
	ensureLoader()

	fn := buildLispIR(t, `(defn id-square [x] x)`)

	passVarCounter++
	fnVar := fmt.Sprintf("*lower-go-dtype-fn-%d*", passVarCounter)
	rt.NS(rt.NameCoreNS).Def(fnVar, fn)

	runLispExpr(t, fmt.Sprintf(`(let [s (ir.lattice/new-typeinfra-state %s)
	                                arg0 (ir/fn-load-arg %s 0)]
	                            (ir.lattice/seed-state-from-inst-types! s %s)
	                            (ir.lattice/join-inst-type! s arg0 [:dtype 'Square])
	                            (ir.passes.typeinfer/typeinfer %s s)
	                            (ir.lattice/flush-state-types! s %s))`,
		fnVar, fnVar, fnVar, fnVar, fnVar))

	result := lowerGo(t, fn, ":strict")
	if got := result.ValueAt(vm.Keyword("status")); got != vm.Keyword("lowered") {
		t.Fatalf("expected :lowered status, got %v (reason: %v)", got, result.ValueAt(vm.Keyword("reason")))
	}

	rendered := bindAndRenderGoDecl(t, result)
	if !strings.Contains(rendered, "arg0 *Square") {
		t.Fatalf("expected exact dtype arg to lower as *Square, not vm.Value\n--- dump ---\n%s\n--- go ---\n%s", lispDump(t, fn), rendered)
	}
	if !strings.Contains(rendered, ") *Square") {
		t.Fatalf("expected exact dtype return to stay concrete\n--- go ---\n%s", rendered)
	}
	if strings.Contains(rendered, "arg0 vm.Value") {
		t.Fatalf("dtype arg widened back to vm.Value\n--- go ---\n%s", rendered)
	}
}

// A capturing closure nested inside another capturing closure must get a
// LEXICALLY cumulative arg prefix (c<outer>_c<inner>_...), not a flat
// c<nid>_. nid is unique only within one function IR, so two nested closure
// templates can share a nid; a flat prefix then makes the inner closure's
// param collide with the captured outer param it shadows — the same
// "captured name shadowed by block param" miscompile, one level deeper.
func TestLowerGoNestedCapturedClosurePrefixesAreLexical(t *testing.T) {
	ensureLoader()

	fn := buildLispIR(t, `(defn nested-captures [x]
		(fn* [y]
			(fn* [z]
				[x y z])))`)
	optimizeLispIR(t, fn)
	result := lowerGo(t, fn, ":strict")

	if got := result.ValueAt(vm.Keyword("status")); got != vm.Keyword("lowered") {
		t.Fatalf("expected :lowered status, got %v (reason: %v)", got, result.ValueAt(vm.Keyword("reason")))
	}

	rendered := bindAndRenderGoClosures(t, result)

	// Each capturing closure names its first param <prefix>arg0 where prefix is
	// one or more c<nid>_ segments. The inner prefix must LEXICALLY EXTEND the
	// outer (c<o>_ -> c<o>_c<i>_), which guarantees distinctness regardless of
	// whether the two templates happen to share a nid. A flat per-nid scheme
	// would instead emit sibling prefixes (c<o>_, c<i>_) that are only
	// accidentally distinct. The closure structs render in registration
	// order (the inner literal lowers, and registers, before its outer), so
	// the shorter prefix is the outer one.
	re := regexp.MustCompile(`((?:c[0-9]+_)+)arg0 vm\.Value\)`)
	ms := re.FindAllStringSubmatch(rendered, -1)
	if len(ms) < 2 {
		t.Fatalf("expected two nested prefixed closure params, found %d\n--- go ---\n%s", len(ms), rendered)
	}
	outer, inner := ms[0][1], ms[1][1]
	if len(inner) < len(outer) {
		outer, inner = inner, outer
	}
	if inner == outer || !strings.HasPrefix(inner, outer) {
		t.Fatalf("inner closure prefix %q must lexically extend outer %q (else inner param can shadow captured outer param)\n--- go ---\n%s", inner, outer, rendered)
	}
}

// Brick 4 (multi-arity gate) step 2a: a top-level multi-arity defn must lower
// its arities to DISTINCT Go func names (`<name>_<arity>`), because Go has no
// function overloading — emitting `func foo` twice is a redeclaration error
// (the exact reason multi-arity was gated out of Go-lowering). compile-form*
// binds ir.lower-go/*go-name-suffix* to `_<arity>` per arity so each emits a
// uniquely-named, independently direct-callable helper.
func TestLowerGoMultiArityEmitsDistinctPerArityHelperNames(t *testing.T) {
	ensureLoader()

	// `bar` calls `foo` at a statically-known arity (2) — it must lower to a
	// STATIC direct call `foo_2(ec, …)`, not a CachedVarFn trampoline. That is
	// the whole point of opening the multi-arity gate.
	v := runLispExpr(t, `(do (create-ns 'lgtest)
	                        (intern (the-ns 'lgtest) 'foo)
	                        (intern (the-ns 'lgtest) 'bar)
	                        (ir.passes.pipeline/lower-ns-to-go "lgtest" 'lgtest
	                          '[(defn foo ([x] x) ([x y] y))
	                            (defn bar [a b] (foo a b))]))`)
	src, ok := v.(vm.String)
	if !ok {
		t.Fatalf("expected lower-ns-to-go to return rendered Go source string, got %T (%v)", v, v)
	}
	rendered := string(src)

	// Step 2a: distinct per-arity helpers, no bare-name redeclaration.
	if !strings.Contains(rendered, "func Foo_1(") || !strings.Contains(rendered, "func Foo_2(") {
		t.Fatalf("expected per-arity helpers `func Foo_1(` + `func Foo_2(`\n--- go ---\n%s", rendered)
	}
	if strings.Contains(rendered, "func Foo(ec *vm.ExecContext, arg") {
		t.Fatalf("arities collided on the bare name `func Foo(` (Go redeclaration)\n--- go ---\n%s", rendered)
	}
	// Step 3: the sibling `bar` call resolves to a per-arity STATIC direct call.
	// bar's params render as arg0/arg1, distinguishing its call site from the
	// override adapter's `foo_2(ec, args[0], args[1])`.
	if !strings.Contains(rendered, "Foo_2(ec, arg0") {
		t.Fatalf("expected sibling `(foo a b)` to lower to a direct `Foo_2(ec, arg0, …)` call, not a trampoline\n--- go ---\n%s", rendered)
	}
	if strings.Contains(rendered, `CachedVarFnEC(ec, &__v_lgtest_foo`) {
		t.Fatalf("sibling call to multi-arity `foo` still trampolines via CachedVarFn\n--- go ---\n%s", rendered)
	}
	// Step 2b: one multi-arity override adapter registered under the bare name,
	// dispatching on len(args) (the dynamic/var path). Context-aware via
	// __gogen_wrap; no MakeNativeMultiArity (can't thread ec at package load).
	if !strings.Contains(rendered, "RegisterGoOverrides") || !strings.Contains(rendered, "\"foo\"") {
		t.Fatalf("expected a var-override registration for \"foo\"\n--- go ---\n%s", rendered)
	}
	if !strings.Contains(rendered, "len(args)") {
		t.Fatalf("expected the multi-arity override adapter to switch on len(args)\n--- go ---\n%s", rendered)
	}
}

// go-export-name maps a public lg fn name to its exported Go name. Real names
// keep their exact PascalCase (the naming-switch contract); an all-separator
// name PascalCases to "" — an illegal Go identifier — and MUST fall back to the
// LG_ last-resort (always exported + non-empty) rather than emit `func (ec …)`.
func TestGoExportNameGuardsDegenerateNames(t *testing.T) {
	ensureLoader()
	// Real names: unchanged by the guard.
	for in, want := range map[string]string{
		"conj":     "Conj",
		"vector?":  "VectorQmark",
		"do-thing": "DoThing",
		"conj!":    "ConjBang",
		"->":       "Gt", // leading '-' only drops an empty first segment
	} {
		got := runLispExpr(t, `(ir.lower-go/go-export-name "`+in+`")`)
		if s, ok := got.(vm.String); !ok || string(s) != want {
			t.Fatalf("go-export-name %q = %v, want %q", in, got, want)
		}
	}
	// Degenerate all-separator names collapse to "": must NOT be empty, and must
	// be an exported (LG_-prefixed) identifier.
	for _, in := range []string{"-", "--"} {
		got := runLispExpr(t, `(ir.lower-go/go-export-name "`+in+`")`)
		s, ok := got.(vm.String)
		if !ok || len(string(s)) == 0 {
			t.Fatalf("go-export-name %q must not be empty; got %v", in, got)
		}
		if !strings.HasPrefix(string(s), "LG_") {
			t.Fatalf("go-export-name %q should fall back to an exported LG_ name; got %q", in, string(s))
		}
	}
}

// unchecked-add / unchecked-subtract / unchecked-multiply are first-class IR
// ops (:unchecked-add/-sub/-mul). For int/int they lower to native Go
// arithmetic — Go int ops already wrap at the platform width, which IS the
// unchecked contract — and must not fall into the promoting
// rt.AddValue/SubValue/MulValue helpers that share their op-str.
func TestLowerGoStrictUncheckedIntLowersNative(t *testing.T) {
	ensureLoader()

	cases := []struct {
		name   string
		src    string
		argtys string
		want   string
		reject string
	}{
		{name: "unchecked-add", src: `(defn uadd [x y] (unchecked-add x y))`, argtys: "[:int :int]", want: "+", reject: "AddValue"},
		{name: "unchecked-subtract", src: `(defn usub [x y] (unchecked-subtract x y))`, argtys: "[:int :int]", want: "-", reject: "SubValue"},
		{name: "unchecked-multiply", src: `(defn umul [x y] (unchecked-multiply x y))`, argtys: "[:int :int]", want: "*", reject: "MulValue"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fn := buildLispIR(t, tc.src)
			seedArgTypes(t, fn, tc.argtys)
			optimizeLispIR(t, fn)
			result := lowerGo(t, fn, ":strict")

			if got := result.ValueAt(vm.Keyword("status")); got != vm.Keyword("lowered") {
				t.Fatalf("expected :lowered status, got %v (reason=%v)",
					got, result.ValueAt(vm.Keyword("reason")))
			}
			rendered := bindAndRenderGoDecl(t, result)
			if !strings.Contains(rendered, tc.want) {
				t.Fatalf("expected %s to lower to native Go op %q, got:\n%s", tc.name, tc.want, rendered)
			}
			if strings.Contains(rendered, tc.reject) {
				t.Fatalf("expected %s on int/int to stay native, but it routed through a runtime helper (%s):\n%s", tc.name, tc.reject, rendered)
			}
		})
	}
}

// An operand that is not a proven int must go through the wrapping
// rt.Unchecked<Op>Value helper — never the promoting rt.<Op>Value one, which
// would turn (unchecked-add Long/MAX_VALUE 1) into an overflow error.
func TestLowerGoUncheckedBoxedOperandRoutesToUncheckedHelper(t *testing.T) {
	ensureLoader()

	cases := []struct {
		name   string
		src    string
		want   string
		reject string
	}{
		{name: "unchecked-add", src: `(defn uadd [x y] (unchecked-add x y))`, want: "rt.UncheckedAddValue(", reject: "rt.AddValue("},
		{name: "unchecked-subtract", src: `(defn usub [x y] (unchecked-subtract x y))`, want: "rt.UncheckedSubValue(", reject: "rt.SubValue("},
		{name: "unchecked-multiply", src: `(defn umul [x y] (unchecked-multiply x y))`, want: "rt.UncheckedMulValue(", reject: "rt.MulValue("},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fn := buildLispIR(t, tc.src)
			seedArgTypes(t, fn, "[:any :any]")
			optimizeLispIR(t, fn)
			result := lowerGo(t, fn, ":strict")

			if got := result.ValueAt(vm.Keyword("status")); got != vm.Keyword("lowered") {
				t.Fatalf("expected :lowered status, got %v (reason=%v)",
					got, result.ValueAt(vm.Keyword("reason")))
			}
			rendered := bindAndRenderGoDecl(t, result)
			if !strings.Contains(rendered, tc.want) {
				t.Fatalf("expected %s with boxed operands to call %s, got:\n%s", tc.name, tc.want, rendered)
			}
			if strings.Contains(rendered, tc.reject) {
				t.Fatalf("expected %s to avoid the promoting helper %s, got:\n%s", tc.name, tc.reject, rendered)
			}
		})
	}
}

// Lowered code links a sibling directly, as Clojure's direct linking does: a
// redefinition reaches its lowered callers only once they are recompiled. A
// ^:redef or ^:dynamic fn is never linked directly; callers reach it through
// its var, so with-redefs and binding apply.
func TestLowerGoLinksSiblingsDirectlyExceptRedefAndDynamic(t *testing.T) {
	ensureLoader()

	v := runLispExpr(t, `(do (create-ns 'lgdl)
	                        (doseq [s '[plain redefd dyn use]] (intern (the-ns 'lgdl) s))
	                        (ir.passes.pipeline/lower-ns-to-go "lgdl" 'lgdl
	                          '[(defn plain [x] x)
	                            (defn ^:redef redefd [x] x)
	                            (defn ^:dynamic dyn [x] x)
	                            (defn use [a] [(plain a) (redefd a) (dyn a)])]))`)
	src, ok := v.(vm.String)
	if !ok {
		t.Fatalf("expected lower-ns-to-go to return rendered Go source string, got %T (%v)", v, v)
	}
	rendered := string(src)
	if !strings.Contains(rendered, "Plain(ec, arg0") {
		t.Fatalf("expected `(plain a)` to lower to a direct `Plain(ec, arg0)` call\n--- go ---\n%s", rendered)
	}
	for _, name := range []string{"redefd", "dyn"} {
		if !strings.Contains(rendered, "CachedVarFnEC(ec, &__v_lgdl_"+name) {
			t.Fatalf("expected `(%s a)` to go through its var\n--- go ---\n%s", name, rendered)
		}
	}
}

// #1182: Go may fuse a float64 multiply and add into one multiply-add (arm64
// does, across statements too), rounding once where the VM rounds twice. A
// lowered float64 product is wrapped in float64(...), which rounds it and
// forbids the fusion; an int64 product is left as it is.
func TestLowerGoFloatProductIsRoundedBeforeUse(t *testing.T) {
	ensureLoader()

	fn := buildLispIR(t, `(defn madd ^double [^double x ^double y ^double acc] (+ (* x y) acc))`)
	optimizeLispIR(t, fn)
	result := lowerGo(t, fn, ":strict")
	if got := result.ValueAt(vm.Keyword("status")); got != vm.Keyword("lowered") {
		t.Fatalf("expected :lowered, got %v (reason=%v)", got, result.ValueAt(vm.Keyword("reason")))
	}
	rendered := bindAndRenderGoDecl(t, result)
	if !regexp.MustCompile(`float64\(\w+ \* \w+\)`).MatchString(rendered) {
		t.Fatalf("expected the float64 product wrapped in float64(...), got:\n%s", rendered)
	}

	fn = buildLispIR(t, `(defn imul ^long [^long a ^long b] (* a b))`)
	optimizeLispIR(t, fn)
	rendered = bindAndRenderGoDecl(t, lowerGo(t, fn, ":strict"))
	if strings.Contains(rendered, "float64(") {
		t.Fatalf("an int64 product was wrapped in float64(...):\n%s", rendered)
	}
}
