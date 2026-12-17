/*
 * Copyright (c) 2026 Norman Nunley, Jr <nnunley@gmail.com>
 * Part of the let-go project; see CONTRIBUTORS for full list of authors.
 * SPDX-License-Identifier: MIT
 */

package ir_test

import (
	"regexp"
	"strings"
	"testing"

	"github.com/nooga/let-go/pkg/vm"
)

// #554: a fn whose body lowers to a fully typed signature — the canonical case
// being a loop that infers an int result, `func SumLoop(ec) int` — used to
// register no override at all, because override-uniform-value? demanded
// vm.Value in AND out. The lowered code was emitted and then never reached: the
// var kept its bytecode fn, so every dynamic call ran the VM.
//
// Measured on benchmark/gloat/loop-recur.clj, where the loop sits inside -main:
// the AOT binary ran at 60.0ms against the VM's 60.5ms (no benefit at all),
// while the same program with a boxed return ran 6.9ms — 8.7x, from lowering
// that was already happening.
func TestTypedReturnRegistersBoxedOverride(t *testing.T) {
	ensureLoader()

	v := runLispExpr(t, `(do (create-ns (quote tret))
      (ir.passes.pipeline/lower-ns-to-go "tret" (quote tret)
        [(quote (defn sum-loop [] (loop [i 0 acc 0] (if (< i 1000000) (recur (inc i) (+ acc i)) acc))))]))`)
	s, ok := v.(vm.String)
	if !ok {
		t.Fatalf("expected rendered Go source string, got %T", v)
	}
	src := string(s)

	// Precondition: the body really did lower to a typed int return. If this
	// stops holding the test is no longer exercising #554.
	if !regexp.MustCompile(`func SumLoop\(ec \*vm\.ExecContext\) int`).MatchString(src) {
		t.Fatalf("expected a typed `func SumLoop(ec *vm.ExecContext) int`:\n%s", src)
	}

	// The fix: it registers, and the wrapper boxes the typed result.
	if !strings.Contains(src, "RegisterGoOverrides") {
		t.Fatalf("typed-return fn emitted no init()/RegisterGoOverrides — it is unreachable as an override:\n%s", src)
	}
	if !regexp.MustCompile(`"sum-loop":\s*__gogen_wrap`).MatchString(src) {
		t.Fatalf("sum-loop is NOT in the override map:\n%s", src)
	}
	if !strings.Contains(src, "return vm.Int(SumLoop(ec)), nil") {
		t.Fatalf("expected the wrapper to box the typed return as vm.Int:\n%s", src)
	}
}

// #1183: a typed PARAM registers too, behind a runtime guard. Unboxing an arg
// needs a proof that the runtime value really is that primitive; the direct-call
// path gets it at the call site (coerce-arg-to-type), and the override wrapper
// gets it from a comma-ok assert on each typed arg. When an assert fails, the
// wrapper calls the bytecode fn the override replaced, so no argument is
// mis-asserted and every argument behaves as it does on the VM.
//
// Integer params are the exception and stay off the override path: lowered
// int64 arithmetic wraps on overflow where the bytecode throws, and a guarded
// override would carry that to every call through the var.
func TestTypedParamRegistersGuardedOverride(t *testing.T) {
	ensureLoader()

	v := runLispExpr(t, `(do (create-ns (quote tparam))
      (ir.passes.pipeline/lower-ns-to-go "tparam" (quote tparam)
        [(quote (defn twice [^long n] (* 2 n)))
         (quote (defn half [^double x] (* x 0.5)))
         (quote (defn sumd [^doubles a]
                  (loop [i 0 acc 0.0]
                    (if (< i (alength a)) (recur (inc i) (+ acc (aget a i))) acc))))]))`)
	s, ok := v.(vm.String)
	if !ok {
		t.Fatalf("expected rendered Go source string, got %T", v)
	}
	src := string(s)

	// Precondition: typed PARAMs really were emitted.
	if !regexp.MustCompile(`func Twice\(ec \*vm\.ExecContext, arg0 int64\)`).MatchString(src) {
		t.Fatalf("expected a typed param `func Twice(ec *vm.ExecContext, arg0 int64)`:\n%s", src)
	}
	if !regexp.MustCompile(`func Sumd\(ec \*vm\.ExecContext, arg0 \*vm\.TypedArray\)`).MatchString(src) {
		t.Fatalf("expected a typed-array param `func Sumd(ec *vm.ExecContext, arg0 *vm.TypedArray)`:\n%s", src)
	}

	if regexp.MustCompile(`"twice":\s*__gogen_wrap`).MatchString(src) {
		t.Fatalf("integer-param fn twice registered an override; its int64 arithmetic wraps where the bytecode throws:\n%s", src)
	}
	for _, name := range []string{"half", "sumd"} {
		if !regexp.MustCompile(`"` + name + `":\s*__gogen_wrap`).MatchString(src) {
			t.Fatalf("typed-PARAM fn %s is NOT in the override map (#1183):\n%s", name, src)
		}
	}
	for _, want := range []string{
		// The scalar guard asserts the boxed arg and converts it.
		"t0, k0 := a0.(vm.Float)",
		"Half(ec, float64(t0))",
		// The array guard also checks the element kind.
		"t0, k0 := a0.(*vm.TypedArray)",
		"k0 && t0.Kind() == vm.ArrayFloat",
		// A rejected argument goes to the bytecode fn.
		`rt.CallGoOverrideFallback(ec, "tparam", "half", []vm.Value{a0})`,
		`rt.CallGoOverrideFallback(ec, "tparam", "sumd", []vm.Value{a0})`,
	} {
		if !strings.Contains(src, want) {
			t.Fatalf("guarded override is missing %q:\n%s", want, src)
		}
	}
}

// Past four params the guarded wrapper takes the slice form: it checks the
// arity itself, then guards each arg as the typed forms do.
func TestTypedParamGuardedOverrideSliceForm(t *testing.T) {
	ensureLoader()

	v := runLispExpr(t, `(do (create-ns (quote tparam5))
      (ir.passes.pipeline/lower-ns-to-go "tparam5" (quote tparam5)
        [(quote (defn mix5 [^double a ^double b ^double c ^double d ^double e] (+ a b c d e)))]))`)
	s, ok := v.(vm.String)
	if !ok {
		t.Fatalf("expected rendered Go source string, got %T", v)
	}
	src := string(s)
	for _, want := range []string{
		`"mix5": __gogen_wrap(func(ec *vm.ExecContext, args []vm.Value)`,
		"if len(args) != 5 {",
		"t4, k4 := args[4].(vm.Float)",
		"if k0 && k1 && k2 && k3 && k4 {",
		"Mix5(ec, float64(t0), float64(t1), float64(t2), float64(t3), float64(t4))",
		`rt.CallGoOverrideFallback(ec, "tparam5", "mix5", []vm.Value{args[0], args[1], args[2], args[3], args[4]})`,
	} {
		if !strings.Contains(src, want) {
			t.Fatalf("slice-form guarded override is missing %q:\n%s", want, src)
		}
	}
}

// Multi-arity sibling of TestTypedReturnRegistersBoxedOverride. Both arities of
// `choose` return bool, so before #554's multi-arity arm the whole fn was
// disqualified from override registration (multi-arity-override-groups required
// every arity to be uniformly vm.Value) and emitted no init() at all — the two
// native helpers were unreachable from a dynamic call.
func TestTypedReturnRegistersMultiArityOverride(t *testing.T) {
	ensureLoader()

	v := runLispExpr(t, `(do (create-ns (quote tmulti))
      (ir.passes.pipeline/lower-ns-to-go "tmulti" (quote tmulti)
        [(quote (defn choose ([x] (= x 1)) ([x y] (= x y))))]))`)
	s, ok := v.(vm.String)
	if !ok {
		t.Fatalf("expected rendered Go source string, got %T", v)
	}
	src := string(s)

	// Precondition: both arities lowered with typed bool returns.
	for _, want := range []string{"func Choose_1(", "func Choose_2("} {
		if !strings.Contains(src, want) {
			t.Fatalf("expected %s in the lowered output:\n%s", want, src)
		}
	}
	if !regexp.MustCompile(`func Choose_1\([^)]*\) bool`).MatchString(src) {
		t.Fatalf("expected Choose_1 to return a typed bool:\n%s", src)
	}

	// The fix: one combined adapter registered under the bare name, with each
	// typed arm boxed independently.
	if !regexp.MustCompile(`"choose":\s*__gogen_wrap`).MatchString(src) {
		t.Fatalf("multi-arity typed-return fn is NOT registered (#554):\n%s", src)
	}
	for _, want := range []string{"vm.Boolean(Choose_1(ec, args[0]))", "vm.Boolean(Choose_2(ec, args[0], args[1]))"} {
		if !strings.Contains(src, want) {
			t.Fatalf("expected each arm boxed — missing %q:\n%s", want, src)
		}
	}
}
