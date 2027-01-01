/*
 * Copyright (c) 2026 let-go contributors; see CONTRIBUTORS.
 * SPDX-License-Identifier: MIT
 */

package e2e

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestLgCompileFloatMultiplyAddMatchesVM pins #1182: x*y+acc in an lg compile
// binary rounds the product before the add, as the VM does. With x = y =
// 1+2^-52 and acc = -(1+2^-51) the two-rounding result is exactly 0.0, and a
// fused multiply-add gives 2^-104. Go fuses on arm64 (not on amd64 at the
// default GOAMD64), so only an arm64 host can fail this without the fix. The
// values come from the command line: literal arguments let Go fold the call
// at compile time and hide the fusion.
func TestLgCompileFloatMultiplyAddMatchesVM(t *testing.T) {
	if testing.Short() {
		t.Skip("builds lg and a native Go binary")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	root := repoRoot(t)
	bin := filepath.Join(t.TempDir(), "lg")
	if out, err := runCmd(ctx, t, "go", root, []string{"build", "-buildvcs=false", "-o", bin, "."}); err != nil {
		t.Fatalf("build lg: %v\n%s", err, out)
	}
	fix := t.TempDir()
	src := filepath.Join(fix, "fma.lg")
	if err := os.WriteFile(src, []byte(`(ns fma)
(defn madd ^double [^double x ^double y ^double acc] (+ (* x y) acc))
(defn -main [& args]
  (let [[x y acc] (map parse-double args)]
    (println (madd x y acc))))
`), 0644); err != nil {
		t.Fatal(err)
	}
	env := []string{
		"LG_SOURCE_PATHS=" + fix + string(os.PathListSeparator) + filepath.Join(root, "pkg", "rt", "core"),
		"LETGO_SRC=" + root,
	}
	exe := filepath.Join(t.TempDir(), "fma.native")
	if out, err := runCmd(ctx, t, bin, fix, []string{"compile", "-o", exe, "-work", t.TempDir(), src}, env...); err != nil {
		t.Fatalf("lg compile: %v\n%s", err, out)
	}
	args := []string{"1.0000000000000002", "1.0000000000000002", "-1.0000000000000004"}
	out, err := runCmd(ctx, t, exe, fix, args)
	if err != nil {
		t.Fatalf("run: %v\n%s", err, out)
	}
	if got := strings.TrimSpace(out); got != "0.0" {
		t.Fatalf("madd printed %q, want 0.0 (the VM's result; a fused multiply-add gives 4.930380657631324e-32)", got)
	}
}
