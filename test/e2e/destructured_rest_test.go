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

// Variadic functions have no override wrapper. Call the emitted Go function
// directly so bytecode fallback cannot mask a missing or incorrect binding.
func TestLowerDestructuredRest(t *testing.T) {
	dir := t.TempDir()
	const emit = `(require 'ir.passes.pipeline)
(def forms '[(defn optional-value [x & [a b]] (or b a x))])
(eval (first forms))
(spit "probe.go" (:source (ir.passes.pipeline/lower-ns-to-go-result "main" 'user forms)))
[(optional-value 1) (optional-value 1 2) (optional-value 1 2 3)]`
	want, err := runCmd(t.Context(), t, buildLG(t), dir, []string{"-e", emit})
	if err != nil {
		t.Fatalf("lower: %v\n%s", err, want)
	}

	const driver = `package main
import (
	"fmt"
	"github.com/nooga/let-go/pkg/vm"
)
func main() {
	ec := vm.NewExecContext()
	options := []vm.Value{vm.Int(2), vm.Int(3)}
	var results []vm.Value
	for i := 0; i <= len(options); i++ {
		v, err := OptionalValue(ec, vm.Int(1), options[:i]...)
		if err != nil { panic(err) }
		results = append(results, v)
	}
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
