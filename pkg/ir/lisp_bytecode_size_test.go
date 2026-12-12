/*
 * Copyright (c) 2026 Norman Nunley, Jr <nnunley@gmail.com>
 * Part of the let-go project; see CONTRIBUTORS for full list of authors.
 * SPDX-License-Identifier: MIT
 */

package ir_test

import (
	"fmt"
	"testing"

	"github.com/nooga/let-go/pkg/vm"
)

func TestBytecodeFallthroughSize(t *testing.T) {
	ensureLoader()
	for _, tc := range []struct {
		name, form, calls, want string
	}{
		{"choice", `(defn choice [x] (if x 1 2))`, `[(f true) (f false) (f nil)]`, `[44 [1 2 2]]`},
		{"loop", `(defn loop-sum [n] (loop [i 0 acc 0] (if (< i n) (recur (inc i) (+ acc i)) acc)))`, `[(f 0) (f 1) (f 10) (f 1000)]`, `[112 [0 0 45 499500]]`},
		// (* i i) and (inc i) are each used once: emitted as operand trees,
		// the recur's args land on top in order with nothing to drop.
		{"loop-tree", `(defn sum-squares [n] (loop [i 0 acc 0] (if (< i n) (recur (inc i) (+ acc (* i i))) acc)))`, `[(f 0) (f 3) (f 10)]`, `[124 [0 5 285]]`},
		// b is used twice in (+ b b) so it emits in place above (inc a); (+ b b)
		// must also emit in place so (inc a) and (+ b b) are consumed without
		// re-duplicating (inc a) above b.
		{"in-place-sibling", `(defn simple-let [a] (+ (inc a) (let [b (dec a)] (+ b b))))`, `[(f 1) (f 4) (f 10)]`, `[44 [2 11 29]]`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Lower directly so compiler fallback cannot hide a lowering failure.
			// Each code word is int32; the byte count excludes constants and debug data.
			got := runLispExpr(t, fmt.Sprintf(`
			  (let [ir-fn (-> (quote %s) ir.build/build-fn ir.passes.pipeline/optimize-fn)
			        chunk (ir.lower/lower ir-fn)
			        f (chunk->fn 1 false chunk)]
			    (pr-str [(* 4 (ir/chunk-length chunk)) %s]))`, tc.form, tc.calls))
			if s, ok := got.(vm.String); !ok || string(s) != tc.want {
				t.Fatalf("[bytecode bytes, results] = %v, want %s", got, tc.want)
			}
		})
	}
}

func TestBytecodeSinkPreservesCalleeEvaluationOrder(t *testing.T) {
	ensureLoader()
	// A callee var load precedes the call's argument evaluation; an effectful
	// statement inside an argument that rebinds the callee var must not cause
	// the callee load to sink past the effect.
	got := runLispExpr(t, `
	  (do
	    (def sink-order-target (fn [x] (+ 100 x)))
	    (defn sink-order-mutate! [] (def sink-order-target (fn [x] (+ 900 x))))
	    (let [ir-fn (-> (quote (defn sink-order-caller [x]
	                             (inc (sink-order-target (do (sink-order-mutate!) x)))))
	                    ir.build/build-fn
	                    ir.passes.pipeline/optimize-fn)
	          chunk (ir.lower/lower ir-fn)
	          f (chunk->fn 1 false chunk)]
	      (f 42)))`)
	if got != vm.MakeInt(143) {
		t.Fatalf("callee var loaded after argument effect: got %v, want 143", got)
	}
}
