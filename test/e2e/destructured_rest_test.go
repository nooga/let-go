/*
 * Copyright (c) 2026 let-go contributors; see CONTRIBUTORS.
 * SPDX-License-Identifier: MIT
 */

package e2e

import (
	"os"
	"path/filepath"
	"testing"
)

// Variadic functions have no override wrapper. Call the emitted Go functions
// directly so bytecode fallback cannot mask a missing or incorrect binding.
func TestLowerDestructuredRest(t *testing.T) {
	dir := t.TempDir()
	const emit = `(require 'ir.passes.pipeline)
(def forms '[(defn optional-value [x & [a b]] (or b a x))
             (defn nested-value [x & [[a b]]] [x a b])
             (defn by-key [x & {:keys [option other]}] [x option other])])
(run! eval forms)
(spit "probe.go" (:source (ir.passes.pipeline/lower-ns-to-go-result "main" 'user forms)))
[(optional-value 1) (optional-value 1 2) (optional-value 1 2 3)
 (nested-value 1) (nested-value 1 [2]) (nested-value 1 [2 3])
 (by-key 1) (by-key 1 :option 2) (by-key 1 :other 3 :option 2)]`
	want, err := runCmd(t.Context(), t, buildLG(t), dir, []string{"-e", emit})
	if err != nil {
		t.Fatalf("lower: %v\n%s", err, want)
	}

	const driver = `package main
import (
	"fmt"
	"github.com/nooga/let-go/pkg/rt"
	"github.com/nooga/let-go/pkg/vm"
)
func main() {
	ec, err := rt.BootCore()
	if err != nil { panic(err) }
	var results []vm.Value
	add := func(v vm.Value, err error) {
		if err != nil { panic(err) }
		results = append(results, v)
	}
	one, two, three := vm.Int(1), vm.Int(2), vm.Int(3)
	add(OptionalValue(ec, one))
	add(OptionalValue(ec, one, two))
	add(OptionalValue(ec, one, two, three))
	add(NestedValue(ec, one))
	add(NestedValue(ec, one, vm.NewArrayVector([]vm.Value{two})))
	add(NestedValue(ec, one, vm.NewArrayVector([]vm.Value{two, three})))
	option, other := vm.Keyword("option"), vm.Keyword("other")
	add(ByKey(ec, one))
	add(ByKey(ec, one, option, two))
	add(ByKey(ec, one, other, three, option, two))
	fmt.Println(results)
}`
	main := filepath.Join(dir, "main.go")
	if err := os.WriteFile(main, []byte(driver), 0o644); err != nil {
		t.Fatal(err)
	}
	got, err := runCmd(t.Context(), t, "go", repoRoot(t), []string{"run", filepath.Join(dir, "probe.go"), main})
	if err != nil || got != want {
		t.Fatalf("generated Go: %v\n%s\nVM:\n%s", err, got, want)
	}
}
