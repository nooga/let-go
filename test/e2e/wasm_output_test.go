/*
 * Copyright (c) 2026 let-go contributors; see CONTRIBUTORS.
 * SPDX-License-Identifier: MIT
 */

package e2e

import (
	"bytes"
	"context"
	"encoding/json"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// wasmOutputProgram runs the scenario named by ?s=. All but "never-flushed"
// flush once first, which is what makes the host writer hold term/* output.
// "frame" checks the batching; the others check order and what sends output
// that no flush follows.
const wasmOutputProgram = `(ns out)
(defn cells [n] (dotimes [i n] (term/move-cursor i 1) (term/set-fg 7) (term/write "x")))
(defn -main []
  (let [s (js/url-param "s")]
    (when-not (= s "never-flushed") (term/flush))
    (case s
      "never-flushed" (do (term/write "a") (term/write "b"))
      "frame"  (do (cells 50) (term/flush) (cells 50) (term/flush))
      "print"  (do (print "a") (println "b") (print "c"))
      "mixed"  (do (term/write "a") (println "b") (term/write "c")
                   (binding [*out* *err*] (println "d")) (term/write "e") (term/flush))
      "return" (do (term/write "a") (term/write "b"))
      "throw"  (do (term/write "a") (term/write "b") (throw (ex-info "boom" {})))
      "exit"   (do (term/write "a") (term/write "b") (os/exit 0))
      "sleep"  (do (term/write "a") (term/write "b") (sleep 200) (println "c"))
      "prompt" (do (term/write "name") (term/write "? ") (term/write (term/read-key)) (term/flush))
      "poll"   (do (term/write "a") (term/write "b") (term/key-pending?) (term/write "c") (term/flush))
      "emit"   (do (term/write "a") (term/write "b") (js/emit "drawn" {}) (term/write "c") (term/flush)))))
(when-not *compiling-aot* (-main))
`

// The driver stands in for lg-host-core.js. It logs, in order, each _lgOutput
// and _lgEmit call and the key it types 100 ms in, as JSON on stdout.
const wasmOutputDriver = `const fs = require("fs");
require(process.argv[2]);
const log = [];
const print = () => fs.writeSync(1, JSON.stringify(log));
globalThis._lgOutput = (s) => log.push(s);
globalThis._lgFlush = () => {};
globalThis._lgEmit = (name) => log.push("<emit " + name + ">");
globalThis._lgUrlSearch = "?s=" + process.argv[4];
const sab = new SharedArrayBuffer(200);
globalThis._lgKeyInt32 = new Int32Array(sab);
globalThis._lgKeyUint8 = new Uint8Array(sab);
if (process.argv[4] === "prompt") setTimeout(() => {
  log.push("<key>");
  _lgKeyUint8[64] = 1;
  _lgKeyUint8[72] = "k".charCodeAt(0);
  Atomics.store(_lgKeyInt32, 1, 1);
}, 100);
const go = new Go();
go.exit = () => {};
WebAssembly.instantiate(fs.readFileSync(process.argv[3]), go.importObject)
  .then((r) => go.run(r.instance)).then(print)
  .catch((e) => { console.error(e); process.exit(1); });
`

// TestWasmOutput runs a `lg -w` bundle's main.wasm under node and checks which
// calls its output reaches the JS host in, for programs that flush their
// frames and for output that never gets a flush.
func TestWasmOutput(t *testing.T) {
	if testing.Short() {
		t.Skip("builds lg and a wasm module")
	}
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not on PATH; cannot run the wasm build")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	root := repoRoot(t)
	dir := t.TempDir()
	bin := filepath.Join(dir, "lg")
	// -buildvcs=false for the reason TestLgCompileCommand gives.
	if out, err := runCmd(ctx, t, "go", root, []string{"build", "-buildvcs=false", "-o", bin, "."}); err != nil {
		t.Fatalf("build lg: %v\n%s", err, out)
	}
	app := filepath.Join(dir, "out.lg")
	writeFile(t, app, wasmOutputProgram)
	web := filepath.Join(dir, "web")
	if out, err := runCmd(ctx, t, bin, dir, []string{"-w", web, "-w-wasm", "external", app}, "LETGO_SRC="+root); err != nil {
		t.Fatalf("lg -w: %v\n%s", err, out)
	}
	goroot, err := runCmd(ctx, t, "go", root, []string{"env", "GOROOT"})
	if err != nil {
		t.Fatalf("go env GOROOT: %v", err)
	}
	driver := filepath.Join(dir, "run.js")
	writeFile(t, driver, wasmOutputDriver)

	run := func(t *testing.T, scenario string) []string {
		t.Helper()
		cmd := exec.CommandContext(ctx, node, driver,
			filepath.Join(strings.TrimSpace(goroot), "lib", "wasm", "wasm_exec.js"),
			filepath.Join(web, "main.wasm"), scenario)
		var stdout, stderr bytes.Buffer
		cmd.Stdout, cmd.Stderr = &stdout, &stderr
		if err := cmd.Run(); err != nil {
			t.Fatalf("node: %v\nstdout: %s\nstderr: %s", err, &stdout, &stderr)
		}
		// wasm_exec.js prints the program's stderr to stdout as well, before
		// the log, so the log is the last line.
		out := strings.TrimSpace(stdout.String())
		var log []string
		if err := json.Unmarshal([]byte(out[strings.LastIndex(out, "\n")+1:]), &log); err != nil {
			t.Fatalf("driver log: %v\nstdout: %s\nstderr: %s", err, &stdout, &stderr)
		}
		return log
	}

	for scenario, want := range map[string][]string{
		"never-flushed": {"a", "b"},
		"print":         {"a", "b\n", "c"},
		"mixed":         {"ab\n", "cd\n", "e"},
		"return":        {"ab"},
		"throw":         {"ab"},
		"exit":          {"ab"},
		"sleep":         {"ab", "c\n"},
		"prompt":        {"name? ", "<key>", "k"},
		"poll":          {"ab", "c"},
		"emit":          {"ab", "<emit drawn>", "c"},
	} {
		t.Run(scenario, func(t *testing.T) {
			if got := run(t, scenario); !splitsOf(got, want) {
				t.Errorf("got %q, want %q", got, want)
			}
		})
	}
	t.Run("frame", func(t *testing.T) {
		got := run(t, "frame")
		// 300 term/* calls. Two chunks, or a few more if the runner is so slow
		// that a frame outlives hostFrameMaxAge.
		n := len(got)
		t.Logf("300 term/* calls in two frames: %d host calls", n)
		if n < 2 || n > 20 {
			t.Errorf("two frames reached the host in %d calls", n)
		}
		if s := strings.Join(got, ""); strings.Count(s, "x") != 100 {
			t.Errorf("frames are incomplete: %q", s)
		}
	})
}

// splitsOf reports whether got is want with some of its strings cut into
// pieces. On a slow runner held output can pass the writer's age limit between
// two writes and go out early; what must not change is the order and the
// points where want ends a string.
func splitsOf(got, want []string) bool {
	for _, w := range want {
		for w != "" {
			if len(got) == 0 || got[0] == "" || !strings.HasPrefix(w, got[0]) {
				return false
			}
			w, got = w[len(got[0]):], got[1:]
		}
	}
	return len(got) == 0
}
