/*
 * Copyright (c) 2026 let-go contributors; see CONTRIBUTORS.
 * SPDX-License-Identifier: MIT
 */

package e2e

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// TestLgCompileCommandTypedParamOverride pins #1183's second cause: in an
// lg compile binary, a lowered fn with typed params reached as a value (here
// through a map) runs its Go code, not its bytecode, and an argument its typed
// signature rejects still gets the bytecode's result. Before the fix a typed
// fn registered no override at all, so the values below were bytecode fns.
// twice, with an integer param, stays on bytecode on purpose, and its overflow
// still throws as on the VM.
//
// It also pins the first cause: a fn captured while its namespace loads (the
// table def in tpo.kern) is the var's native fn, identical? to it as on the
// VM, and a captured typed fn still falls back for an argument it rejects.
// A set! of an overridden fn later in its namespace's load (shout) takes
// effect for the rest of the load and stays on the var after it, as on the
// VM. The call after the load goes through the var: a lowered caller calls a
// lowered fn directly, whatever the var holds.
func TestLgCompileCommandTypedParamOverride(t *testing.T) {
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
	if err := os.MkdirAll(filepath.Join(fix, "tpo"), 0755); err != nil {
		t.Fatal(err)
	}
	kern := filepath.Join(fix, "tpo", "kern.lg")
	if err := os.WriteFile(kern, []byte(`(ns tpo.kern)
(defn sumd [^doubles a]
  (loop [i 0 acc 0.0] (if (< i (alength a)) (recur (inc i) (+ acc (aget a i))) acc)))
(defn half [^double x] (* x 0.5))
(defn twice [^long n] (* 2 n))
(defn greet [^String s] (str "hi " s))
(defn pick [^doubles a i] (aget a i))
(defn mix5 [^double a ^double b ^double c ^double d ^double e] (+ a b c d e))
(def table {:sumd sumd :half half :greet greet})
(defn shout [^String s] (str "hi " s))
(set! shout (fn [s] (str "replacement " s)))
(def observed (shout "load"))
`), 0644); err != nil {
		t.Fatal(err)
	}
	app := filepath.Join(fix, "tpo", "app.lg")
	if err := os.WriteFile(app, []byte(`(ns tpo.app (:require [tpo.kern :as k]))
(defn- show [label f & args]
  (println label (try (pr-str (apply f args))
                      (catch Exception e (str "ERR " (ex-message e))))))
(defn -main [& _]
  (let [fs {:sumd k/sumd :half k/half :twice k/twice :greet k/greet :pick k/pick
            :mix5 k/mix5}]
    (println "native" (every? (fn [f] (clojure.string/includes? (str f) "native-fn"))
                              (vals (dissoc fs :twice))))
    (show "sumd" (:sumd fs) (double-array [1.5 2.5]))
    (show "sumd" (:sumd fs) (long-array [1 2 3]))
    (show "sumd" (:sumd fs) [1.0 2.0])
    (show "half" (:half fs) 3.0)
    (show "half" (:half fs) 3)
    (show "twice" (:twice fs) 4)
    (show "twice" (:twice fs) 2.5)
    (show "twice" (:twice fs) 4611686018427387904)
    (show "greet" (:greet fs) "x")
    (show "greet" (:greet fs) 7)
    (show "pick" (:pick fs) (double-array [1.0 2.0]) 1)
    (show "pick" (:pick fs) (double-array [1.0 2.0]) 5)
    (show "mix5" (:mix5 fs) 1.0 2.0 3.0 4.0 5.0)
    (show "mix5" (:mix5 fs) 1 2.0 3.0 4.0 5.0)
    (println "captured" (identical? (:sumd k/table) k/sumd) (identical? (:half k/table) k/half)
             (identical? (:greet k/table) k/greet)
             (every? (fn [f] (clojure.string/includes? (str f) "native-fn")) (vals k/table)))
    (show "captured-sumd" (:sumd k/table) (long-array [1 2 3]))
    (show "captured-greet" (:greet k/table) 7)
    (println "set!" k/observed (#'k/shout "x"))))
`), 0644); err != nil {
		t.Fatal(err)
	}
	env := []string{
		"LG_SOURCE_PATHS=" + fix + string(os.PathListSeparator) + filepath.Join(root, "pkg", "rt", "core"),
		"LETGO_SRC=" + root,
	}
	exe := filepath.Join(t.TempDir(), "tpo.native")
	if out, err := runCmd(ctx, t, bin, fix,
		[]string{"compile", "-o", exe, "-work", t.TempDir(), kern, app}, env...); err != nil {
		t.Fatalf("lg compile: %v\n%s", err, out)
	}
	stdout, stderr, exit, err := runNativeEntryBinary(ctx, exe)
	if err != nil || exit != 0 {
		t.Fatalf("run: err=%v exit=%d stdout=%q stderr=%q", err, exit, stdout, stderr)
	}
	// Every line after the first is what the VM prints for the same calls: a
	// long array, a vector, an int, a double and a number where the typed
	// params want doubles, a double, a long and a string all go to the
	// bytecode fn and behave as they do there.
	want := "native true\n" +
		"sumd 4.0\n" +
		"sumd 6.0\n" +
		"sumd ERR alength expects array, got let-go.lang.ArrayVector\n" +
		"half 1.5\n" +
		"half 1.5\n" +
		"twice 8\n" +
		"twice 5.0\n" +
		"twice ERR ExecutionError: integer overflow\n" +
		"greet \"hi x\"\n" +
		"greet \"hi 7\"\n" +
		"pick 2.0\n" +
		"pick ERR array index 5 out of bounds for length 2\n" +
		"mix5 15.0\n" +
		"mix5 15.0\n" +
		"captured true true true true\n" +
		"captured-sumd 6.0\n" +
		"captured-greet \"hi 7\"\n" +
		"set! replacement load replacement x\n"
	if string(stdout) != want {
		t.Fatalf("stdout:\n%s\nwant:\n%s\nstderr=%q", stdout, want, stderr)
	}
}
