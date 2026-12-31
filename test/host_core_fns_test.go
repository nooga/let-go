/*
 * Copyright (c) 2021-2026 Marcin Gasperowicz <xnooga@gmail.com>
 * SPDX-License-Identifier: MIT
 */

package test

import (
	"strings"
	"testing"

	"github.com/nooga/let-go/pkg/compiler"
	"github.com/nooga/let-go/pkg/rt"
	"github.com/nooga/let-go/pkg/vm"
	"github.com/stretchr/testify/assert"
)

// evalCoreCompat compiles+evaluates an expression against the core NS (mirrors
// evalMedley; kept self-contained in package test to avoid a pkg/compiler ->
// pkg/rt import cycle).
func evalCoreCompat(expr string) (vm.Value, error) {
	ctx := compiler.NewCompiler(vm.NewConsts(), rt.NS(rt.NameCoreNS))
	_, out, err := ctx.CompileMultiple(strings.NewReader(expr))
	if err != nil {
		return vm.NIL, err
	}
	return out, nil
}

func TestCoreCompatFns(t *testing.T) {
	t.Run("indexed?", func(t *testing.T) {
		v, err := evalCoreCompat(`[(indexed? [1])
			(indexed? (vec (range 40)))
			(indexed? (first {:a 1}))
			(indexed? (seq [1 2]))
			(indexed? (seq (vec (range 40))))
			(indexed? '(1 2))
			(indexed? {:a 1})
			(indexed? (sorted-map :a 1))
			(indexed? #{1 2})
			(indexed? (sorted-set 1 2))
			(indexed? (range 5))
			(indexed? "s")
			(indexed? nil)]`)
		assert.NoError(t, err)
		assert.Equal(t, "[true true true false false false false false false false false false false]", v.String())
	})
	t.Run("counted?", func(t *testing.T) {
		v, err := evalCoreCompat(`[(counted? [1 2])
			(counted? (vec (range 40)))
			(counted? (seq [1 2]))
			(counted? (seq (vec (range 40))))
			(counted? '(1 2))
			(counted? '())
			(counted? {:a 1})
			(counted? (sorted-map :a 1))
			(counted? #{1 2})
			(counted? (sorted-set 1 2))
			(counted? (first {:a 1}))
			(counted? (range 5))
			(counted? (range))
			(counted? (lazy-seq [1 2]))
			(counted? (cons 1 [2]))
			(counted? "s")
			(counted? nil)]`)
		assert.NoError(t, err)
		assert.Equal(t, "[true true true true true true true true true true true true false false false false false]", v.String())
	})
	t.Run("class aliases type", func(t *testing.T) {
		v, err := evalCoreCompat(`(= (class 1) (type 1))`)
		assert.NoError(t, err)
		assert.Equal(t, vm.TRUE, v)
	})
	t.Run("uri? is always false", func(t *testing.T) {
		v, err := evalCoreCompat(`(uri? "x")`)
		assert.NoError(t, err)
		assert.Equal(t, vm.FALSE, v)
	})
	t.Run("monitor-enter/exit no-op", func(t *testing.T) {
		v, err := evalCoreCompat(`[(monitor-enter :x) (monitor-exit :x)]`)
		assert.NoError(t, err)
		assert.Equal(t, "[nil nil]", v.String())
	})
}
