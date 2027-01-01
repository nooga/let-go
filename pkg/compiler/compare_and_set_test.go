/*
 * Copyright (c) 2026 Norman Nunley, Jr <nnunley@gmail.com>
 * SPDX-License-Identifier: MIT
 */

package compiler

import (
	"fmt"
	"strings"
	"testing"

	"github.com/nooga/let-go/pkg/rt"
	"github.com/nooga/let-go/pkg/vm"
)

func runCAS(t *testing.T, src string) vm.Value {
	t.Helper()
	cp := vm.NewConsts()
	ns := rt.NS(rt.NameCoreNS)
	ctx := NewCompiler(cp, ns)
	ch, _, err := ctx.CompileMultiple(strings.NewReader(src))
	if err != nil {
		t.Fatalf("compile: %v", err)
	}
	v, err := vm.NewFrame(ch, nil).Run()
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	return v
}

// compare-and-set! sets the atom to new only when the current value is
// identical to old, returning a boolean (Clojure identity semantics).
func TestCompareAndSet(t *testing.T) {
	// match → set, true
	if v := runCAS(t, `(let [a (atom 1)] [(compare-and-set! a 1 2) (deref a)])`); v.String() != "[true 2]" {
		t.Fatalf("match: want [true 2], got %v", v)
	}
	// mismatch → no set, false
	if v := runCAS(t, `(let [a (atom 1)] [(compare-and-set! a 99 2) (deref a)])`); v.String() != "[false 1]" {
		t.Fatalf("mismatch: want [false 1], got %v", v)
	}
	// nil old value (malli tie-the-knot pattern): first wins, second fails
	if v := runCAS(t, `(let [a (atom nil)]
                          [(compare-and-set! a nil 5) (deref a)
                           (compare-and-set! a nil 9) (deref a)])`); v.String() != "[true 5 false 5]" {
		t.Fatalf("nil-old: want [true 5 false 5], got %v", v)
	}
}

func TestCompareAndSetCollections(t *testing.T) {
	for _, makeValue := range []string{
		"(vector 1 2)",
		"(reduce conj [] (range 40))",
		"(hash-map :a 1)",
		"(hash-set 1 2)",
	} {
		t.Run(makeValue, func(t *testing.T) {
			v := runCAS(t, fmt.Sprintf(`(let [make-value (fn [] %s)
                                            snapshot (make-value)
                                            a (atom snapshot)]
                                        [(compare-and-set! a (make-value) :wrong)
                                         (compare-and-set! a snapshot :ok)
                                         @a])`, makeValue))
			if v.String() != "[false true :ok]" {
				t.Fatalf("want [false true :ok], got %v", v)
			}
		})
	}
}

func TestSwapValsRetry(t *testing.T) {
	v := runCAS(t, `(let [a (atom 0) once (atom true)]
                     (swap-vals! a (fn [x]
                                     (when (compare-and-set! once true false)
                                       (reset! a 10))
                                     (inc x))))`)
	if v.String() != "[10 11]" {
		t.Fatalf("want [10 11], got %v", v)
	}
}

func TestSwapValsConcurrentPairs(t *testing.T) {
	// Pause the first update until a second one has committed.
	v := runCAS(t, `(let [a (atom 0) started (promise) resume (promise)
                         f (future (swap-vals! a (fn [x]
                                                  (when (zero? x)
                                                    (deliver started true)
                                                    (deref resume 2000 nil))
                                                  (inc x))))]
                     (when (deref started 2000 nil)
                       (let [pair (swap-vals! a inc)]
                         (deliver resume true)
                         [pair (deref f 2000 nil)])))`)
	if v.String() != "[[0 1] [1 2]]" {
		t.Fatalf("want [[0 1] [1 2]], got %v", v)
	}
}

func TestResetValsAfterValidation(t *testing.T) {
	v := runCAS(t, `(let [ref (atom nil)
                         a (atom 0 :validator (fn [x]
                                                (when (= x 11) (reset! @ref 10))
                                                true))]
                     (reset! ref a)
                     (reset-vals! a 11))`)
	if v.String() != "[10 11]" {
		t.Fatalf("want [10 11], got %v", v)
	}
}
