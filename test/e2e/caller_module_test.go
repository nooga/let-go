/*
 * Copyright (c) 2026 let-go contributors; see CONTRIBUTORS.
 * SPDX-License-Identifier: MIT
 */

package e2e

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestCallerModule drives -w-module and `lg compile -module`: both
// commands build inside a Go module the caller prepared, write only the
// directory let-go owns there, and leave the caller's go.mod and go.sum as
// they were. The module reaches let-go through a directory replace, and the
// builds run with GOPROXY=off and GOFLAGS=-mod=mod: the first proves nothing
// was fetched, the second that -mod=readonly still wins over the environment.
func TestCallerModule(t *testing.T) {
	if testing.Short() {
		t.Skip("builds lg, a native Go binary, and a wasm module")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	root := repoRoot(t)
	// -buildvcs=false for the reason TestLgCompileCommand gives.
	bin := filepath.Join(t.TempDir(), "lg")
	if out, err := runCmd(ctx, t, "go", root, []string{"build", "-buildvcs=false", "-o", bin, "."}); err != nil {
		t.Fatalf("build lg: %v\n%s", err, out)
	}

	fix := t.TempDir()
	lib := filepath.Join(fix, "libx", "core.lg")
	if err := os.MkdirAll(filepath.Dir(lib), 0755); err != nil {
		t.Fatal(err)
	}
	writeFile(t, lib, `(ns libx.core)
(defn helper [a] (+ a 41))
`)
	app := filepath.Join(fix, "app.lg")
	writeFile(t, app, `(ns app (:require [libx.core :as lib]))
(defn -main [] (println (lib/helper 1)))
(when-not *compiling-aot* (-main))
`)
	env := []string{
		"LG_SOURCE_PATHS=" + fix + string(os.PathListSeparator) + filepath.Join(root, "pkg", "rt", "core"),
		"GOPROXY=off",
		"GOFLAGS=-mod=mod",
	}

	// newModule requires let-go through a directory replace. A complete one
	// also carries let-go's own requires, as gomod's dev-build module does; an
	// incomplete one is what -mod=mod would quietly rewrite offline.
	letgoMod, err := os.ReadFile(filepath.Join(root, "go.mod"))
	if err != nil {
		t.Fatal(err)
	}
	newModule := func(t *testing.T, complete bool) string {
		t.Helper()
		dir := t.TempDir()
		goMod := "module example.com/host\n\ngo 1.26\n"
		if complete {
			goMod = strings.Replace(string(letgoMod), "module github.com/nooga/let-go", "module example.com/host", 1)
		}
		goMod += "\nrequire github.com/nooga/let-go v0.0.0\n\nreplace github.com/nooga/let-go => " + root + "\n"
		writeFile(t, filepath.Join(dir, "go.mod"), goMod)
		copyFile(t, filepath.Join(root, "go.sum"), filepath.Join(dir, "go.sum"))
		return dir
	}
	readModFiles := func(t *testing.T, dir string) [2][]byte {
		t.Helper()
		var got [2][]byte
		for i, f := range []string{"go.mod", "go.sum"} {
			b, err := os.ReadFile(filepath.Join(dir, f))
			if err != nil {
				t.Fatal(err)
			}
			got[i] = b
		}
		return got
	}

	t.Run("lg compile builds in the module and imports under its path", func(t *testing.T) {
		mod := newModule(t, true)
		before := readModFiles(t, mod)
		exe := filepath.Join(t.TempDir(), "app.native")
		// Twice: the second build replaces the first's generated directory.
		for range 2 {
			if out, err := runCmd(ctx, t, bin, fix,
				[]string{"compile", "-o", exe, "-module", mod, lib, app}, env...); err != nil {
				t.Fatalf("lg compile -module: %v\n%s", err, out)
			}
		}
		stdout, stderr, exit, err := runNativeEntryBinary(ctx, exe)
		if err != nil || exit != 0 {
			t.Fatalf("run: err=%v exit=%d stdout=%q stderr=%q", err, exit, stdout, stderr)
		}
		if want := []byte("42\n"); !bytes.Equal(stdout, want) {
			t.Fatalf("stdout %q, want %q; stderr=%q", stdout, want, stderr)
		}
		if after := readModFiles(t, mod); !bytes.Equal(before[0], after[0]) || !bytes.Equal(before[1], after[1]) {
			t.Error("lg compile -module changed the caller's go.mod or go.sum")
		}
		gen := filepath.Join(mod, "lgprogram")
		if _, err := os.Stat(filepath.Join(gen, ".lg-generated")); err != nil {
			t.Errorf("generated directory has no marker: %v", err)
		}
		// The frame imports the lowered app package by the module's path,
		// not the hardcoded lgprogram module name.
		mainGo, err := os.ReadFile(filepath.Join(gen, "main.go"))
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Contains(mainGo, []byte(`"example.com/host/lgprogram/`)) {
			t.Errorf("main.go does not import under example.com/host/lgprogram:\n%s", mainGo)
		}
		entries, _ := os.ReadDir(mod)
		for _, e := range entries {
			switch e.Name() {
			case "go.mod", "go.sum", "lgprogram":
			default:
				t.Errorf("lg compile -module wrote %s outside lgprogram", e.Name())
			}
		}
	})

	// Only app.lg is named, so libx.core, which app requires, runs from
	// bytecode even though its file is under the program's directory; only
	// -whole-program lowers it.
	t.Run("lg compile lowers only the named file by default", func(t *testing.T) {
		mod := newModule(t, true)
		exe := filepath.Join(t.TempDir(), "app.native")
		out, err := runCmd(ctx, t, bin, fix, []string{"compile", "-o", exe, "-module", mod, app}, env...)
		if err != nil {
			t.Fatalf("lg compile: %v\n%s", err, out)
		}
		if strings.Contains(out, "also lowering") {
			t.Errorf("a default build lowered a required namespace:\n%s", out)
		}
		if _, err := os.Stat(filepath.Join(mod, "lgprogram", "libx", "core", "core.go")); err == nil {
			t.Errorf("libx.core was lowered without -whole-program")
		}
		stdout, stderr, exit, err := runNativeEntryBinary(ctx, exe)
		if err != nil || exit != 0 || string(stdout) != "42\n" {
			t.Fatalf("run: err=%v exit=%d stdout=%q stderr=%q", err, exit, stdout, stderr)
		}
	})

	t.Run("lg compile -whole-program lowers the namespaces the program requires", func(t *testing.T) {
		mod := newModule(t, true)
		exe := filepath.Join(t.TempDir(), "app.native")
		out, err := runCmd(ctx, t, bin, fix, []string{"compile", "-whole-program", "-o", exe, "-module", mod, app}, env...)
		if err != nil {
			t.Fatalf("lg compile: %v\n%s", err, out)
		}
		if !strings.Contains(out, "also lowering 1 required program namespace: libx.core") {
			t.Errorf("build output does not name the required namespace it lowered:\n%s", out)
		}
		if _, err := os.Stat(filepath.Join(mod, "lgprogram", "libx", "core", "core.go")); err != nil {
			t.Errorf("libx.core was not lowered: %v", err)
		}
		stdout, stderr, exit, err := runNativeEntryBinary(ctx, exe)
		if err != nil || exit != 0 || string(stdout) != "42\n" {
			t.Fatalf("run: err=%v exit=%d stdout=%q stderr=%q", err, exit, stdout, stderr)
		}
	})

	// A main at the project root whose own namespaces live under src/, with
	// deps.edn {:paths ["src"]} and no LG_SOURCE_PATHS (#1130). The search
	// path is . and src, and app.lg sits on .; src is still the project's, so
	// -whole-program lowers lib.x.
	t.Run("lg compile -whole-program lowers a root-level main's src/ namespaces", func(t *testing.T) {
		proj := t.TempDir()
		writeFile(t, filepath.Join(proj, "deps.edn"), `{:paths ["src"]}`+"\n")
		if err := os.MkdirAll(filepath.Join(proj, "src", "lib"), 0755); err != nil {
			t.Fatal(err)
		}
		writeFile(t, filepath.Join(proj, "src", "lib", "x.lg"), `(ns lib.x)
(defn helper [a] (+ a 41))
`)
		writeFile(t, filepath.Join(proj, "app.lg"), `(ns app (:require [lib.x :as x]))
(defn -main [] (println (x/helper 1)))
`)
		mod := newModule(t, true)
		exe := filepath.Join(t.TempDir(), "app.native")
		out, err := runCmd(ctx, t, bin, proj,
			[]string{"compile", "-whole-program", "-o", exe, "-module", mod, "app.lg"},
			"GOPROXY=off", "GOFLAGS=-mod=mod")
		if err != nil {
			t.Fatalf("lg compile: %v\n%s", err, out)
		}
		if !strings.Contains(out, "also lowering 1 required program namespace: lib.x") || strings.Contains(out, "left on the VM") {
			t.Errorf("build did not lower lib.x as part of the program:\n%s", out)
		}
		stdout, stderr, exit, err := runNativeEntryBinary(ctx, exe)
		if err != nil || exit != 0 || string(stdout) != "42\n" {
			t.Fatalf("run: err=%v exit=%d stdout=%q stderr=%q", err, exit, stdout, stderr)
		}
	})

	t.Run("-w builds in the module", func(t *testing.T) {
		mod := newModule(t, true)
		before := readModFiles(t, mod)
		outDir := filepath.Join(t.TempDir(), "web")
		script := filepath.Join(fix, "web.lg")
		writeFile(t, script, "(println \"hi\")\n")
		if out, err := runCmd(ctx, t, bin, fix,
			[]string{"-w", outDir, "-w-shell", "none", "-w-module", mod, script}, env...); err != nil {
			t.Fatalf("lg -w -w-module: %v\n%s", err, out)
		}
		if _, err := os.Stat(filepath.Join(outDir, "index.html")); err != nil {
			t.Errorf("no wasm output: %v", err)
		}
		for _, f := range []string{"main.go", "program.lgb", ".lg-generated"} {
			if _, err := os.Stat(filepath.Join(mod, "lgprogram", f)); err != nil {
				t.Errorf("lgprogram is missing %s: %v", f, err)
			}
		}
		if after := readModFiles(t, mod); !bytes.Equal(before[0], after[0]) || !bytes.Equal(before[1], after[1]) {
			t.Error("-w-module changed the caller's go.mod or go.sum")
		}
	})

	t.Run("an unmarked lgprogram is refused", func(t *testing.T) {
		mod := newModule(t, true)
		own := filepath.Join(mod, "lgprogram", "main.go")
		if err := os.Mkdir(filepath.Dir(own), 0755); err != nil {
			t.Fatal(err)
		}
		writeFile(t, own, "package main\n\nfunc main() {}\n")
		for _, args := range [][]string{
			{"compile", "-o", filepath.Join(t.TempDir(), "x"), "-module", mod, lib, app},
			{"-w", filepath.Join(t.TempDir(), "web"), "-w-module", mod, app},
		} {
			out, err := runCmd(ctx, t, bin, fix, args, env...)
			if err == nil || !strings.Contains(out, ".lg-generated") {
				t.Errorf("lg %v: err=%v, want a refusal naming the marker\n%s", args[0], err, out)
			}
		}
		if b, err := os.ReadFile(own); err != nil || !bytes.Contains(b, []byte("func main")) {
			t.Fatalf("the caller's lgprogram/main.go was touched: %v", err)
		}
	})

	t.Run("missing requires are reported, not added", func(t *testing.T) {
		for _, cmd := range []string{"compile", "-w"} {
			mod := newModule(t, false)
			before := readModFiles(t, mod)
			args := []string{"compile", "-o", filepath.Join(t.TempDir(), "x"), "-module", mod, lib, app}
			if cmd == "-w" {
				args = []string{"-w", filepath.Join(t.TempDir(), "web"), "-w-module", mod, app}
			}
			out, err := runCmd(ctx, t, bin, fix, args, env...)
			if ee, ok := err.(*exec.ExitError); !ok || ee.ExitCode() != 1 {
				t.Errorf("lg %s on an untidy module: err=%v, want exit 1\n%s", cmd, err, out)
				continue
			}
			if !strings.Contains(out, "-mod=readonly") {
				t.Errorf("lg %s: error does not say the build was read-only:\n%s", cmd, out)
			}
			if after := readModFiles(t, mod); !bytes.Equal(before[0], after[0]) || !bytes.Equal(before[1], after[1]) {
				t.Errorf("lg %s: a failed build changed the caller's go.mod or go.sum", cmd)
			}
		}
	})

	// runWasm runs a -w build's main.wasm under node with Go's wasm_exec.js,
	// skipping the test when node is missing. The generated main writes *out*
	// through the _lgOutput JS global, so the driver defines it.
	runWasm := func(t *testing.T, outDir string) (stdout, stderr string, err error) {
		t.Helper()
		node, err := exec.LookPath("node")
		if err != nil {
			t.Skip("node not on PATH; cannot run the wasm build")
		}
		goroot, err := runCmd(ctx, t, "go", root, []string{"env", "GOROOT"})
		if err != nil {
			t.Fatalf("go env GOROOT: %v", err)
		}
		driver := filepath.Join(t.TempDir(), "run.js")
		writeFile(t, driver, `const fs = require("fs");
require(process.argv[2]);
globalThis._lgOutput = (s) => process.stdout.write(s);
const go = new Go();
WebAssembly.instantiate(fs.readFileSync(process.argv[3]), go.importObject)
  .then((r) => go.run(r.instance))
  .catch((e) => { console.error(e); process.exit(1); });
`)
		cmd := exec.CommandContext(ctx, node, driver,
			filepath.Join(strings.TrimSpace(goroot), "lib", "wasm", "wasm_exec.js"),
			filepath.Join(outDir, "main.wasm"))
		var wout, werr bytes.Buffer
		cmd.Stdout, cmd.Stderr = &wout, &werr
		err = cmd.Run()
		return wout.String(), werr.String(), err
	}

	// -import: the module holds a generated interop package for hash/crc32,
	// which registers the crc32 namespace from init(). The lg that compiles the
	// program does not have it, so the program requires it when -main runs; the
	// namespace resolves only if -import linked the package into the build.
	impApp := filepath.Join(fix, "imp.lg")
	writeFile(t, impApp, `(ns imp)
(defn -main []
  (require 'crc32)
  (println ((resolve 'crc32/ChecksumIEEE) (.getBytes "hello"))))
(when-not *compiling-aot* (-main))
`)
	const crcHello = "907060870\n"
	newInteropModule := func(t *testing.T) string {
		t.Helper()
		mod := newModule(t, true)
		if out, err := runCmd(ctx, t, "go", root, []string{"run", "./cmd/lginterop",
			"-packages", "hash/crc32", "-out-pkg", "interop", "-out", filepath.Join(mod, "interop")}); err != nil {
			t.Fatalf("lginterop: %v\n%s", err, out)
		}
		return mod
	}

	t.Run("-import links the package into lg compile and -w builds", func(t *testing.T) {
		mod := newInteropModule(t)
		before := readModFiles(t, mod)

		exe := filepath.Join(t.TempDir(), "imp.native")
		if out, err := runCmd(ctx, t, bin, fix, []string{"compile", "-o", exe, "-module", mod,
			"-import", "example.com/host/interop", impApp}, env...); err != nil {
			t.Fatalf("lg compile -import: %v\n%s", err, out)
		}
		stdout, stderr, exit, err := runNativeEntryBinary(ctx, exe)
		if err != nil || exit != 0 || string(stdout) != crcHello {
			t.Fatalf("native: err=%v exit=%d stdout=%q, want %q; stderr=%q", err, exit, stdout, crcHello, stderr)
		}

		// Without -import the same program must fail, or the check above
		// proves nothing about -import.
		if out, err := runCmd(ctx, t, bin, fix, []string{"compile", "-o", exe, "-module", mod, impApp}, env...); err != nil {
			t.Fatalf("lg compile without -import: %v\n%s", err, out)
		}
		if stdout, _, exit, _ := runNativeEntryBinary(ctx, exe); exit == 0 || string(stdout) == crcHello {
			t.Fatalf("without -import the program still resolved crc32: exit=%d stdout=%q", exit, stdout)
		}

		outDir := filepath.Join(t.TempDir(), "web")
		if out, err := runCmd(ctx, t, bin, fix, []string{"-w", outDir, "-w-shell", "none", "-w-wasm", "external",
			"-w-module", mod, "-import", "example.com/host/interop", impApp}, env...); err != nil {
			t.Fatalf("lg -w -import: %v\n%s", err, out)
		}
		if after := readModFiles(t, mod); !bytes.Equal(before[0], after[0]) || !bytes.Equal(before[1], after[1]) {
			t.Error("-import changed the caller's go.mod or go.sum")
		}
		if wout, werr, err := runWasm(t, outDir); err != nil || wout != crcHello {
			t.Fatalf("wasm: err=%v stdout=%q, want %q; stderr=%q", err, wout, crcHello, werr)
		}
	})

	// -entry-frame-entry with -w: the module holds a package whose init()
	// registers a Go override for ovr/greet, as a package lowered by lg compile
	// does. A plain -w bundle replays the program, and its top-level (-main)
	// runs before anything installs the override, so it prints the bytecode
	// greet; that run is what makes the second check mean something. The
	// entry-frame bundle installs the override first and invokes -main itself,
	// once.
	t.Run("-w -entry-frame-entry installs linked Go overrides before the entry", func(t *testing.T) {
		mod := newModule(t, true)
		if err := os.MkdirAll(filepath.Join(mod, "override"), 0755); err != nil {
			t.Fatal(err)
		}
		writeFile(t, filepath.Join(mod, "override", "override.go"), `package override

import (
	"fmt"

	"github.com/nooga/let-go/pkg/rt"
	"github.com/nooga/let-go/pkg/vm"
)

func init() {
	rt.RegisterGoOverrides("ovr", map[string]vm.Value{
		"greet": vm.NewCtxNativeFn("greet", func(*vm.ExecContext, []vm.Value) (vm.Value, error) {
			return vm.String("go"), nil
		}),
	})
	// A lowered [argv] entry is built like this, and reports itself variadic.
	rt.RegisterGoOverrides("ovrargv", map[string]vm.Value{
		"-main": vm.NewTypedCtxNativeFn("-main", func(_ *vm.ExecContext, argv vm.Value) (vm.Value, error) {
			fmt.Println("go", argv)
			return vm.NIL, nil
		}),
	})
}
`)
		ovrApp := filepath.Join(fix, "ovr.lg")
		writeFile(t, ovrApp, `(ns ovr)
(defn greet [] "vm")
(defn -main [] (println (greet)))
(when-not *compiling-aot* (-main))
`)
		build := func(t *testing.T, extra ...string) string {
			t.Helper()
			outDir := filepath.Join(t.TempDir(), "web")
			args := append([]string{"-w", outDir, "-w-shell", "none", "-w-wasm", "external",
				"-w-module", mod, "-import", "example.com/host/override"}, extra...)
			if out, err := runCmd(ctx, t, bin, fix, append(args, ovrApp), env...); err != nil {
				t.Fatalf("lg %v: %v\n%s", args, err, out)
			}
			return outDir
		}
		if wout, werr, err := runWasm(t, build(t)); err != nil || wout != "vm\n" {
			t.Fatalf("plain -w: err=%v stdout=%q, want %q; stderr=%q", err, wout, "vm\n", werr)
		}
		if wout, werr, err := runWasm(t, build(t, "-entry-frame-entry", "ovr/-main")); err != nil || wout != "go\n" {
			t.Fatalf("-w -entry-frame-entry: err=%v stdout=%q, want %q; stderr=%q", err, wout, "go\n", werr)
		}
		// The lowered entry itself takes [argv], and gets the empty vector.
		ovrApp = filepath.Join(fix, "ovrargv.lg")
		writeFile(t, ovrApp, `(ns ovrargv)
(defn -main [argv] (println "vm" argv))
(when-not *compiling-aot* (-main []))
`)
		if wout, werr, err := runWasm(t, build(t, "-entry-frame-entry", "ovrargv/-main")); err != nil || wout != "go []\n" {
			t.Fatalf("lowered [argv] entry: err=%v stdout=%q, want %q; stderr=%q", err, wout, "go []\n", werr)
		}
	})

	// A page has no command line. An entry frame passes an [argv] entry an
	// empty vector, as a native build run with no arguments does, and a
	// [& args] entry no arguments.
	t.Run("-w -entry-frame-entry calls [argv] and [& args] entries", func(t *testing.T) {
		mod := newModule(t, true)
		for _, c := range []struct{ ns, src, want string }{
			{"argv", "(defn -main [argv] (println (vector? argv) (count argv)))", "true 0\n"},
			{"rest", "(defn -main [& args] (println (nil? args)))", "true\n"},
		} {
			src := filepath.Join(fix, c.ns+".lg")
			writeFile(t, src, "(ns "+c.ns+")\n"+c.src+"\n(when-not *compiling-aot* (-main []))\n")
			outDir := filepath.Join(t.TempDir(), "web")
			if out, err := runCmd(ctx, t, bin, fix, []string{"-w", outDir, "-w-shell", "none", "-w-wasm", "external",
				"-w-module", mod, "-entry-frame-entry", c.ns + "/-main", src}, env...); err != nil {
				t.Fatalf("lg -w %s: %v\n%s", c.ns, err, out)
			}
			if wout, werr, err := runWasm(t, outDir); err != nil || wout != c.want {
				t.Errorf("%s entry: err=%v stdout=%q, want %q; stderr=%q", c.ns, err, wout, c.want, werr)
			}
		}
	})

	// lg compile -w lowers the program into the module's generated directory
	// and links it into the page through the entry frame. Only app.lg is
	// named; with -whole-program, libx.core is found through app's require
	// because its file is under the program's directory, and the build says so.
	webArgs := func(outDir, mod string, extra ...string) []string {
		return append([]string{"compile", "-w", outDir, "-w-shell", "none", "-w-wasm", "external", "-module", mod}, extra...)
	}
	t.Run("lg compile -w -whole-program lowers the whole program into the bundle", func(t *testing.T) {
		mod := newModule(t, true)
		outDir := filepath.Join(t.TempDir(), "web")
		out, err := runCmd(ctx, t, bin, fix, webArgs(outDir, mod, "-whole-program", app), env...)
		if err != nil {
			t.Fatalf("lg compile -w: %v\n%s", err, out)
		}
		if !strings.Contains(out, "also lowering 1 required program namespace: libx.core") {
			t.Errorf("build output does not name the required namespace it lowered:\n%s", out)
		}
		gen := filepath.Join(mod, "lgprogram")
		imports, err := os.ReadFile(filepath.Join(gen, "lowered_imports.go"))
		if err != nil {
			t.Fatal(err)
		}
		for _, pkg := range []string{`"example.com/host/lgprogram/app"`, `"example.com/host/lgprogram/libx/core"`} {
			if !bytes.Contains(imports, []byte(pkg)) {
				t.Errorf("lowered_imports.go does not import %s:\n%s", pkg, imports)
			}
		}
		mainGo, err := os.ReadFile(filepath.Join(gen, "main.go"))
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Contains(mainGo, []byte(`rt.InvokeProgramEntry(vm.NewExecContext(), "app", "-main", `)) {
			t.Errorf("main.go has no entry frame for app/-main:\n%s", mainGo)
		}
		if wout, werr, err := runWasm(t, outDir); err != nil || wout != "42\n" {
			t.Fatalf("wasm: err=%v stdout=%q, want %q; stderr=%q", err, wout, "42\n", werr)
		}
	})

	// As for a native build, only the named file lowers by default: libx.core
	// stays on the VM, and the program still runs.
	t.Run("lg compile -w lowers only the named file by default", func(t *testing.T) {
		mod := newModule(t, true)
		outDir := filepath.Join(t.TempDir(), "web")
		out, err := runCmd(ctx, t, bin, fix, webArgs(outDir, mod, app), env...)
		if err != nil {
			t.Fatalf("lg compile -w: %v\n%s", err, out)
		}
		if strings.Contains(out, "also lowering") {
			t.Errorf("a default build lowered a required namespace:\n%s", out)
		}
		imports, err := os.ReadFile(filepath.Join(mod, "lgprogram", "lowered_imports.go"))
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Contains(imports, []byte(`"example.com/host/lgprogram/app"`)) || bytes.Contains(imports, []byte("libx")) {
			t.Errorf("lowered_imports.go should import app and not libx.core:\n%s", imports)
		}
		if wout, werr, err := runWasm(t, outDir); err != nil || wout != "42\n" {
			t.Fatalf("wasm: err=%v stdout=%q, want %q; stderr=%q", err, wout, "42\n", werr)
		}
	})

	// The 42 above prints whether the lowered code or the VM ran. Here they
	// differ: lowered functions call each other directly, so a lowered ask
	// does not see with-redefs on who and prints "go"; on the VM it prints
	// "vm". Plain lg -w is the control.
	t.Run("lg compile -w runs the lowered code, not the VM", func(t *testing.T) {
		mod := newModule(t, true)
		src := filepath.Join(fix, "redef.lg")
		writeFile(t, src, `(ns redef)
(defn who [] "go")
(defn ask [] (who))
(defn -main [] (println (with-redefs [who (fn [] "vm")] (ask))))
(when-not *compiling-aot* (-main))
`)
		for _, c := range []struct {
			args func(outDir string) []string
			want string
		}{
			{func(outDir string) []string {
				return []string{"-w", outDir, "-w-shell", "none", "-w-wasm", "external", "-w-module", mod, src}
			}, "vm\n"},
			{func(outDir string) []string { return webArgs(outDir, mod, src) }, "go\n"},
		} {
			outDir := filepath.Join(t.TempDir(), "web")
			args := c.args(outDir)
			if out, err := runCmd(ctx, t, bin, fix, args, env...); err != nil {
				t.Fatalf("lg %v: %v\n%s", args, err, out)
			}
			if wout, werr, err := runWasm(t, outDir); err != nil || wout != c.want {
				t.Errorf("lg %v: err=%v stdout=%q, want %q; stderr=%q", args, err, wout, c.want, werr)
			}
		}
	})

	t.Run("lg compile -w flag errors", func(t *testing.T) {
		for _, c := range []struct {
			args []string
			env  []string
			want string
		}{
			{[]string{"compile", "-w-audio", app}, nil, "need -w"},
			{[]string{"compile", "-w", t.TempDir(), "-o", "x", app}, nil, "drop -o"},
			// The step lg compile -w hands to lg -w is not an lg -w option.
			{[]string{"-w", t.TempDir(), app}, []string{"LG_WASM_PREPARED_DIR=" + t.TempDir()}, "also passes -entry-frame-entry"},
			{[]string{"-w", t.TempDir(), "-entry-frame-entry", "app/-main", "-w-module", t.TempDir(), app},
				[]string{"LG_WASM_PREPARED_DIR=" + t.TempDir()}, "takes -module instead of -w-module"},
		} {
			cmd := exec.CommandContext(ctx, bin, c.args...)
			cmd.Env = append(os.Environ(), c.env...)
			out, err := cmd.CombinedOutput()
			if ee, ok := err.(*exec.ExitError); !ok || ee.ExitCode() != 2 || !strings.Contains(string(out), c.want) {
				t.Errorf("lg %v: err=%v out=%q, want exit 2 and %q", c.args, err, out, c.want)
			}
		}
	})

	// gogen_ir is the other way of linking lowered code into a bundle; the
	// lg -w that lg compile -w runs refuses it, and the build fails.
	t.Run("lg compile -w refuses LG_WASM_BUILD_TAGS=gogen_ir", func(t *testing.T) {
		mod := newModule(t, true)
		out, err := runCmd(ctx, t, bin, fix, webArgs(t.TempDir(), mod, app), append(env, "LG_WASM_BUILD_TAGS=gogen_ir")...)
		if err == nil || !strings.Contains(out, "does not combine with LG_WASM_BUILD_TAGS=gogen_ir") {
			t.Errorf("err=%v, want a failed build naming gogen_ir:\n%s", err, out)
		}
	})

	// A package can ship an lg layer as well as natives: lglib embeds
	// greet.lg and registers it from init() with rt.RegisterEmbeddedSource
	// (#1063). Linked by -import, the namespace resolves in the built program
	// with no source path, natively and in wasm.
	embApp := filepath.Join(fix, "emb.lg")
	writeFile(t, embApp, `(ns emb)
(defn -main []
  (require 'lglib.greet)
  (println ((resolve 'lglib.greet/greet) "registered")))
(when-not *compiling-aot* (-main))
`)
	const embHello = "hello, registered\n"

	t.Run("-import links a package's registered lg namespace", func(t *testing.T) {
		mod := newModule(t, true)
		pkg := filepath.Join(mod, "lglib")
		if err := os.MkdirAll(pkg, 0755); err != nil {
			t.Fatal(err)
		}
		writeFile(t, filepath.Join(pkg, "greet.lg"), `(ns lglib.greet)
(defn greet [who] (str "hello, " who))
`)
		writeFile(t, filepath.Join(pkg, "lglib.go"), `package lglib

import (
	_ "embed"

	"github.com/nooga/let-go/pkg/rt"
)

//go:embed greet.lg
var greetSrc string

func init() { rt.RegisterEmbeddedSource("lglib.greet", greetSrc) }
`)

		exe := filepath.Join(t.TempDir(), "emb.native")
		if out, err := runCmd(ctx, t, bin, fix, []string{"compile", "-o", exe, "-module", mod,
			"-import", "example.com/host/lglib", embApp}, env...); err != nil {
			t.Fatalf("lg compile -import: %v\n%s", err, out)
		}
		stdout, stderr, exit, err := runNativeEntryBinary(ctx, exe)
		if err != nil || exit != 0 || string(stdout) != embHello {
			t.Fatalf("native: err=%v exit=%d stdout=%q, want %q; stderr=%q", err, exit, stdout, embHello, stderr)
		}

		// LG_SOURCE_PATHS doesn't reach lglib/, so without -import nothing
		// else can supply the namespace.
		if out, err := runCmd(ctx, t, bin, fix, []string{"compile", "-o", exe, "-module", mod, embApp}, env...); err != nil {
			t.Fatalf("lg compile without -import: %v\n%s", err, out)
		}
		if stdout, _, exit, _ := runNativeEntryBinary(ctx, exe); exit == 0 || string(stdout) == embHello {
			t.Fatalf("without -import the program still resolved lglib.greet: exit=%d stdout=%q", exit, stdout)
		}

		outDir := filepath.Join(t.TempDir(), "web")
		if out, err := runCmd(ctx, t, bin, fix, []string{"-w", outDir, "-w-shell", "none", "-w-wasm", "external",
			"-w-module", mod, "-import", "example.com/host/lglib", embApp}, env...); err != nil {
			t.Fatalf("lg -w -import: %v\n%s", err, out)
		}
		if wout, werr, err := runWasm(t, outDir); err != nil || wout != embHello {
			t.Fatalf("wasm: err=%v stdout=%q, want %q; stderr=%q", err, wout, embHello, werr)
		}
	})

	t.Run("-import of a package the module does not provide is reported", func(t *testing.T) {
		const missing = "example.com/nowhere/interop"
		for _, cmd := range []string{"compile", "-w"} {
			mod := newModule(t, true)
			before := readModFiles(t, mod)
			args := []string{"compile", "-o", filepath.Join(t.TempDir(), "x"), "-module", mod, "-import", missing, lib, app}
			if cmd == "-w" {
				args = []string{"-w", filepath.Join(t.TempDir(), "web"), "-w-module", mod, "-import", missing, app}
			}
			out, err := runCmd(ctx, t, bin, fix, args, env...)
			if ee, ok := err.(*exec.ExitError); !ok || ee.ExitCode() != 1 || !strings.Contains(out, missing) {
				t.Errorf("lg %s: err=%v, want exit 1 naming %s\n%s", cmd, err, missing, out)
			}
			if after := readModFiles(t, mod); !bytes.Equal(before[0], after[0]) || !bytes.Equal(before[1], after[1]) {
				t.Errorf("lg %s: a failed -import build changed the caller's go.mod or go.sum", cmd)
			}
		}
	})

	t.Run("-import requires a caller module", func(t *testing.T) {
		for _, args := range [][]string{
			{"compile", "-import", "example.com/x", app},
			{"-w", t.TempDir(), "-import", "example.com/x", app},
		} {
			cmd := exec.CommandContext(ctx, bin, args...)
			cmd.Dir = fix
			out, err := cmd.CombinedOutput()
			if ee, ok := err.(*exec.ExitError); !ok || ee.ExitCode() != 2 || !strings.Contains(string(out), "-import requires") {
				t.Errorf("lg %v: err=%v, want exit 2 naming -import\n%s", args[0], err, out)
			}
		}
	})

	t.Run("-work and -module are exclusive", func(t *testing.T) {
		cmd := exec.CommandContext(ctx, bin, "compile", "-work", t.TempDir(), "-module", t.TempDir(), app)
		cmd.Dir = fix
		out, err := cmd.CombinedOutput()
		if ee, ok := err.(*exec.ExitError); !ok || ee.ExitCode() != 2 {
			t.Errorf("err=%v, want exit 2\n%s", err, out)
		}
	})

	t.Run("-w-module requires -w", func(t *testing.T) {
		cmd := exec.CommandContext(ctx, bin, "-w-module", t.TempDir(), app)
		cmd.Dir = fix
		out, err := cmd.CombinedOutput()
		if ee, ok := err.(*exec.ExitError); !ok || ee.ExitCode() != 2 || !strings.Contains(string(out), "-w-module requires -w") {
			t.Errorf("err=%v, want exit 2 naming -w\n%s", err, out)
		}
	})
}
