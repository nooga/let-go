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
      "sink"   (do (term/write "a") (term/write "boom"))
      "sink-throw" (do (term/write "boom") (throw (ex-info "after" {})))
      "exit"   (do (term/write "a") (term/write "b") (os/exit 0))
      "sleep"  (do (term/write "a") (term/write "b") (sleep 200) (println "c"))
      "prompt" (do (term/write "name") (term/write "? ") (term/write (term/read-key)) (term/flush))
      "poll"   (do (term/write "a") (term/write "b") (term/key-pending?) (term/write "c") (term/flush))
      "emit"   (do (term/write "a") (term/write "b") (js/emit "drawn" {}) (term/write "c") (term/flush)))))
(when-not *compiling-aot* (-main))
`

// The driver stands in for lg-host-core.js. It logs, in order, the calls the
// program makes to the JS host, and prints the log as JSON on stdout. A chunk
// containing "boom" makes _lgOutput throw, as a failing onOutput handler does.
// For a -w-host-eval build, which never returns, it then calls the installed
// _lgEval and stops.
const wasmOutputDriver = `const fs = require("fs");
require(process.argv[2]);
const scenario = process.argv[4];
const log = [];
const print = () => fs.writeSync(1, "\n" + JSON.stringify(log));
globalThis._lgOutput = (s) => {
  if (s.includes("boom")) throw new Error("sink failed");
  log.push(s);
};
globalThis._lgEmit = (name) => log.push("<emit " + name + ">");
globalThis._lgUrlSearch = "?s=" + scenario;
const sab = new SharedArrayBuffer(200);
globalThis._lgKeyInt32 = new Int32Array(sab);
globalThis._lgKeyUint8 = new Uint8Array(sab);
// The program's own first flush is one call; the second comes from read-key,
// just before it waits. Typing there cannot race the program's startup.
let flushes = 0;
globalThis._lgFlush = () => {
  if (scenario !== "prompt" || ++flushes !== 2) return;
  log.push("<key>");
  _lgKeyUint8[64] = 1;
  _lgKeyUint8[72] = "k".charCodeAt(0);
  Atomics.store(_lgKeyInt32, 1, 1);
};
globalThis._lgRuntimeReady = () => {
  log.push("<ready>");
  setTimeout(() => {
    log.push("<eval " + _lgEval('(do (term/write "c") (term/write "d") 1)') + ">");
    log.push("<eval " + (_lgEval('(term/write "boom")').includes("sink failed") ? "error" : "ok") + ">");
    print();
    process.exit(0);
  }, 50);
};
const go = new Go();
go.exit = (code) => { if (code !== 0) log.push("<exit " + code + ">"); };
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

	run := func(t *testing.T, web, scenario string) (log []string, printed string) {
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
		if err := json.Unmarshal([]byte(out[strings.LastIndex(out, "\n")+1:]), &log); err != nil {
			t.Fatalf("driver log: %v\nstdout: %s\nstderr: %s", err, &stdout, &stderr)
		}
		return log, out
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
			if got, _ := run(t, web, scenario); !splitsOf(got, want) {
				t.Errorf("got %q, want %q", got, want)
			}
		})
	}
	// A handler that fails on output sent after the program's last form is
	// reported like any other error, and does not end the runtime with a panic.
	for scenario, want := range map[string][]string{
		"sink":       {"sink failed"},
		"sink-throw": {"sink failed", "after"},
	} {
		t.Run(scenario, func(t *testing.T) {
			got, printed := run(t, web, scenario)
			if len(got) != 0 || strings.Contains(printed, "goroutine ") {
				t.Errorf("log %q, printed:\n%s", got, printed)
			}
			for _, w := range want {
				if !strings.Contains(printed, w) {
					t.Errorf("%q was not reported:\n%s", w, printed)
				}
			}
		})
	}
	t.Run("host-eval", func(t *testing.T) {
		web := filepath.Join(dir, "web-eval")
		if out, err := runCmd(ctx, t, bin, dir, []string{"-w", web, "-w-wasm", "external", "-w-host-eval", app}, "LETGO_SRC="+root); err != nil {
			t.Fatalf("lg -w -w-host-eval: %v\n%s", err, out)
		}
		got, _ := run(t, web, "return")
		want := []string{"ab", "<ready>", "cd", "<eval 1>", "<eval error>"}
		if !splitsOf(got, want) {
			t.Errorf("got %q, want %q", got, want)
		}
	})
	t.Run("frame", func(t *testing.T) {
		got, _ := run(t, web, "frame")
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
