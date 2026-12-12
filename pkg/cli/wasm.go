/*
 * Copyright (c) 2021-2026 Marcin Gasperowicz <xnooga@gmail.com>
 * SPDX-License-Identifier: MIT
 */

package cli

import (
	"bytes"
	"compress/gzip"
	"encoding/base64"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	runtimeDebug "runtime/debug"
	"slices"
	"strings"

	"github.com/nooga/let-go/pkg/buildmeta"
	"github.com/nooga/let-go/pkg/bytecode"
	"github.com/nooga/let-go/pkg/compiler"
	"github.com/nooga/let-go/pkg/gomod"
	"github.com/nooga/let-go/pkg/resolver"
	"github.com/nooga/let-go/pkg/rt"
	wasmassets "github.com/nooga/let-go/pkg/rt/wasm"
	"github.com/nooga/let-go/pkg/vm"
)

// letgoModuleVersion reports which version of let-go the generated WASM module
// should require when the host has no `replace` for let-go. That is NOT the
// same as this binary's version once pkg/cli is importable: for a custom lg,
// the ldflags-stamped version describes the HOST module, and handing it to
// gomod.Generate would pin the WASM module to github.com/nooga/let-go@v<host-
// version> — a version that generally does not exist. Read let-go's own entry
// out of BuildInfo.Deps instead, and fall back to the stamped version only
// when let-go IS the main module, which is the stock lg binary.
//
// A host built through a `replace` does not go through here for -w at all:
// wasmLetgoSource carries the directive itself into the generated module.
func letgoModuleVersion() string {
	info, ok := runtimeDebug.ReadBuildInfo()
	if !ok {
		return version
	}
	return letgoVersionFrom(info, version)
}

func letgoVersionFrom(info *runtimeDebug.BuildInfo, stamped string) string {
	if info == nil || info.Main.Path == gomod.ModulePath {
		return stamped
	}
	v, _ := letgoDepMeta(info)
	return v
}

// wasmLetgoSource decides how the generated WASM module reaches let-go. A
// non-empty LETGO_SRC (letgoSrcEnv) wins outright and short-circuits BEFORE
// build info is consulted — it is the explicit override, and the only way
// out for a host whose replace is unrecoverable, so an error from that
// replacement may not pre-empt it. A nil result means the ordinary
// gomod.Generate path applies (which honors LETGO_SRC itself).
func wasmLetgoSource(letgoSrcEnv string, info *runtimeDebug.BuildInfo) (*gomod.Replacement, error) {
	if letgoSrcEnv != "" {
		return nil, nil
	}
	return letgoReplacementFrom(info)
}

// writeGoModule writes go.mod and go.sum for a generated module named
// moduleName into dir, requiring the let-go this binary runs. A host built
// through a `replace` for let-go has that directive reproduced verbatim;
// anything else (including LETGO_SRC set, which overrides what the binary
// remembers) takes the ordinary gomod.Generate path. -w and `lg compile` both
// build through it, so a generated module links the runtime that emitted it.
func writeGoModule(dir, moduleName string) error {
	info, _ := runtimeDebug.ReadBuildInfo()
	rep, err := wasmLetgoSource(os.Getenv("LETGO_SRC"), info)
	if err != nil {
		return err
	}
	var mod gomod.Files
	if rep == nil {
		mod, err = gomod.Generate(dir, moduleName, letgoModuleVersion())
	} else {
		mod, err = gomod.GenerateWithReplace(dir, moduleName, *rep)
	}
	if err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte(mod.Mod), 0644); err != nil {
		return err
	}
	if len(mod.Sum) > 0 {
		return os.WriteFile(filepath.Join(dir, "go.sum"), mod.Sum, 0644)
	}
	return nil
}

// letgoReplacementFrom reads the host's `replace` directive for let-go out of
// its build info, or nil when there is none. The directive is carried whole
// — a directory, or a module path with its version — because gomod cannot
// reconstruct either half on its own: the host's module root is not let-go's,
// and a fork's version is not a version of github.com/nooga/let-go.
//
// Go records a directory replacement with the path exactly as go.mod spells
// it and "(devel)" (or nothing) for the version. A relative path is therefore
// unrecoverable once the binary has moved: build info holds no module root to
// anchor it, and resolving against the working directory would honor
// whatever checkout the user happens to be standing in. Refuse it and name
// the override instead.
func letgoReplacementFrom(info *runtimeDebug.BuildInfo) (*gomod.Replacement, error) {
	if info == nil {
		return nil, nil
	}
	for _, dep := range info.Deps {
		if dep.Path != gomod.ModulePath || dep.Replace == nil || dep.Replace.Path == "" {
			continue
		}
		rep := gomod.Replacement{Path: dep.Replace.Path, Version: dep.Replace.Version}
		if rep.Version == "(devel)" {
			rep.Version = ""
		}
		if rep.IsDir() && !filepath.IsAbs(rep.Path) {
			return nil, fmt.Errorf("let-go replace path %q is relative and cannot be resolved from a built binary; set LETGO_SRC to the checkout or build the host with an absolute replace", rep.Path)
		}
		return &rep, nil
	}
	return nil, nil
}

// letgoDepMeta reads let-go's own module entry out of a dependent binary's
// build info: the version and commit of the runtime that is actually linked
// in, which rt exposes as let-go.version / let-go.commit. A replace directive
// substitutes another source for the required version — the require line
// then commonly holds the v0.0.0 placeholder from the documented local-replace
// setup, which names a release that does not exist — so the replacement's
// version is the one that counts. A directory replace reports no version at
// all and resolves to "dev"/"none".
func letgoDepMeta(info *runtimeDebug.BuildInfo) (version, commit string) {
	for _, dep := range info.Deps {
		if dep.Path != gomod.ModulePath {
			continue
		}
		if dep.Replace != nil {
			dep = dep.Replace
		}
		v := strings.TrimPrefix(dep.Version, "v")
		if v == "" || v == "(devel)" {
			return "dev", "none"
		}
		if rev := buildmeta.PseudoVersionRevision(dep.Version); rev != "" {
			return v, rev
		}
		return v, "none"
	}
	return "dev", "none"
}

// wasmModuleName is the module name of the throwaway Go module the WASM build
// scaffolds around its generated sources.
const wasmModuleName = "lg-wasm-app"

// tinyGoStackSizeRe matches a tinygo -stack-size value (a byte count or a
// K/M/G-suffixed size, e.g. 1MB, 64KB, 16384). Used only to warn on a typo in
// LETGO_TINYGO_STACK so it's attributed to the env var, not an opaque tinygo error.
var tinyGoStackSizeRe = regexp.MustCompile(`(?i)^\d+(\.\d+)?[kmg]?b?$`)

// tinyGoPanicUnwindHelpRe captures the value list `tinygo build -h` prints for
// -panic-unwind: "(auto, explicit)" in 0.43, "(auto, explicit, none)" from 0.44.
var tinyGoPanicUnwindHelpRe = regexp.MustCompile(`-panic-unwind string\s+[^\n(]*\(([^)]*)\)`)

// tinyGoPanicUnwindValues returns the -panic-unwind values listed in tinygo's
// build help, or nil when the flag is absent (0.42 and earlier). Reading the
// help instead of the version keeps a dev build from before "none" landed off
// a flag value it would reject.
func tinyGoPanicUnwindValues(help string) []string {
	m := tinyGoPanicUnwindHelpRe.FindStringSubmatch(help)
	if m == nil {
		return nil
	}
	var values []string
	for _, v := range strings.Split(m[1], ",") {
		values = append(values, strings.TrimSpace(v))
	}
	return values
}

// tinyGoUnwindDecision decides from the panic mode and tinygo's build help
// whether to pass -panic-unwind=none, and whether to warn that this tinygo
// keeps unwind frames it cannot drop (0.43). Only -panic=trap qualifies: under
// print, recover works and needs the unwinding.
func tinyGoUnwindDecision(panicMode, help string) (unwindNone, warn bool) {
	if panicMode != "trap" {
		return false, false
	}
	values := tinyGoPanicUnwindValues(help)
	if slices.Contains(values, "none") {
		return true, false
	}
	return false, values != nil
}

// The generated main.go template and its -w-host-eval splice live in
// pkg/rt/wasm (RenderMain), alongside the HTML/JS build assets.
//
// The HTML page and host JS live as embedded assets in pkg/rt/wasm.
// See pkg/rt/wasm.AssembleHTML for the assembly contract.

const coiServiceWorkerJS = `addEventListener('install', () => skipWaiting());
addEventListener('activate', e => e.waitUntil(clients.claim()));
addEventListener('fetch', e => {
  if (e.request.cache === 'only-if-cached' && e.request.mode !== 'same-origin') return;
  e.respondWith(fetch(e.request).then(r => {
    if (r.status === 0) return r;
    const h = new Headers(r.headers);
    // Pass server-set isolation headers through untouched. Overriding them
    // (the previous behavior) broke require-corp setups on dev servers
    // that already provide proper headers, by replacing them with the
    // credentialless variant Safari rejects — yielding pages that look
    // like they should be isolated but aren't.
    if (!h.has('Cross-Origin-Embedder-Policy')) {
      // require-corp is the broadest-compatible option: Safari, Firefox,
      // and Chrome all accept it; credentialless is Chrome-only.
      h.set('Cross-Origin-Embedder-Policy', 'require-corp');
    }
    if (!h.has('Cross-Origin-Opener-Policy')) {
      h.set('Cross-Origin-Opener-Policy', 'same-origin');
    }
    return new Response(r.body, {status: r.status, statusText: r.statusText, headers: h});
  }).catch(() => new Response(null, {status: 500})));
});
`

// The variables lg compile -w sets on the lg -w child it runs
// (wasmBuildSubprocess). They are that step's interface, not lg -w's: the
// child builds in the directory preparedDirEnv names, where the lowered
// packages already are, and preparedModuleEnv=1 says it is in a caller's
// module.
const (
	preparedDirEnv    = "LG_WASM_PREPARED_DIR"
	preparedModuleEnv = "LG_WASM_PREPARED_MODULE"
)

// wasmPrepared is a build directory lg compile -w prepared; buildWasm takes a
// nil one for a plain lg -w build.
type wasmPrepared struct {
	dir          string
	callerModule bool // dir is in a caller's module: build it read-only
}

// preparedWasmBuild reads the directory lg compile -w handed this lg -w, or
// returns nil when it handed none. That build always has an entry and its own
// module handling, and links lowered code a second way only by mistake.
func preparedWasmBuild(moduleDir, entry string) (*wasmPrepared, error) {
	dir := os.Getenv(preparedDirEnv)
	callerModule := os.Getenv(preparedModuleEnv) == "1"
	// Read once and cleared, so the go build this lg -w runs, and anything it
	// starts, never sees them.
	os.Unsetenv(preparedDirEnv)
	os.Unsetenv(preparedModuleEnv)
	if dir == "" {
		return nil, nil
	}
	switch {
	case entry == "":
		return nil, fmt.Errorf("%s is set by lg compile -w, which also passes -entry-frame-entry", preparedDirEnv)
	case moduleDir != "":
		return nil, fmt.Errorf("%s is set by lg compile -w, which takes -module instead of -w-module", preparedDirEnv)
	case wasmassets.HasBuildTag(strings.TrimSpace(os.Getenv("LG_WASM_BUILD_TAGS")), "gogen_ir"):
		return nil, fmt.Errorf("lg compile -w links the program's own lowered code; it does not combine with LG_WASM_BUILD_TAGS=gogen_ir")
	}
	// lg compile scaffolds go.mod into a directory of its own, and marks the
	// one it generates in a caller's module. A stray value names neither, and
	// fails here rather than as a confusing go build error later.
	want := "go.mod"
	if callerModule {
		want = generatedMarker
	}
	if _, err := os.Stat(filepath.Join(dir, want)); err != nil {
		return nil, fmt.Errorf("%s names %s, which has no %s, so lg compile -w did not prepare it", preparedDirEnv, dir, want)
	}
	return &wasmPrepared{dir: dir, callerModule: callerModule}, nil
}

func buildWasm(ctx *compiler.Context, nsRes *resolver.NSResolver, src string, outDir string, shell bool, externalWasm bool, hostEval bool, audio bool, storeID string, customShellTemplate string, moduleDir string, imports []string, entryFrameEntry string, prepared *wasmPrepared) error {
	var entryNS, entryName string
	if entryFrameEntry != "" {
		slash := strings.LastIndexByte(entryFrameEntry, '/')
		entryNS, entryName = entryFrameEntry[:slash], entryFrameEntry[slash+1:]
	}

	// 1. Compile .lg → .lgb in memory
	ctx.SetSource(src)
	var chunk *vm.CodeChunk
	if err := rt.WithFile(src, func() error {
		f, err := os.Open(src)
		if err != nil {
			return err
		}
		var cerr error
		if entryFrameEntry == "" {
			chunk, _, cerr = ctx.CompileMultiple(f)
		} else {
			chunk, _, cerr = ctx.CompileMultipleForEntryFrame(f, entryNS, entryName)
		}
		f.Close()
		return cerr
	}); err != nil {
		return err
	}
	entryArgv := false
	if entryFrameEntry != "" {
		var err error
		if entryArgv, err = rt.ProgramEntryTakesArgv(entryNS, entryName); err != nil {
			return fmt.Errorf("-entry-frame-entry: %w", err)
		}
	}

	var lgbBuf bytes.Buffer
	if len(nsRes.LoadedChunks) > 0 {
		mainNS := ctx.CurrentNS().Name()
		nsChunks := make(map[string]*vm.CodeChunk, len(nsRes.LoadedChunks)+1)
		maps.Copy(nsChunks, nsRes.LoadedChunks)
		nsChunks[mainNS] = chunk
		nsOrder := append(nsRes.LoadOrder, mainNS)
		if err := bytecode.EncodeBundleOrdered(&lgbBuf, ctx.Consts(), nsChunks, nsOrder); err != nil {
			return fmt.Errorf("encoding lgb: %w", err)
		}
	} else {
		if err := bytecode.EncodeCompilation(&lgbBuf, ctx.Consts(), chunk); err != nil {
			return fmt.Errorf("encoding lgb: %w", err)
		}
	}

	// -strip splits source maps and local-variable tables out of the embedded
	// program before it is baked into the wasm binary. The companion is written
	// beside the bundle directory rather than inside it: everything in outDir is
	// served, and a debug sidecar is build output, not something to ship to every
	// visitor.
	var debugData []byte
	var debugPath string
	if stripDebug {
		stripped, companion, path, err := wasmassets.SplitProgramDebug(lgbBuf.Bytes(), outDir, debugOutput)
		if err != nil {
			return err
		}
		lgbBuf.Reset()
		lgbBuf.Write(stripped)
		debugData, debugPath = companion, path
	}

	// 2. Create temp build directory. With a caller-supplied module
	// the sources go into the directory let-go owns there instead, and the
	// temp directory holds only the build's cache and scratch.
	tmpDir, err := os.MkdirTemp("", "lg-wasm-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmpDir)
	if err := prepareWasmBuildDirs(tmpDir); err != nil {
		return err
	}
	goEnv := wasmBuildEnv(tmpDir)
	goTool := gomod.GoToolPath()
	buildTags := strings.TrimSpace(os.Getenv("LG_WASM_BUILD_TAGS"))
	useTinyGo := os.Getenv("LETGO_USE_TINYGO") == "1"
	srcDir := tmpDir
	callerModule := moduleDir != ""
	if moduleDir != "" {
		m, err := openCallerModule(moduleDir, imports)
		if err != nil {
			return err
		}
		srcDir = m.GenDir()
	}
	// lg compile -w wrote the lowered program and its go.mod, or chose a
	// caller's module, before running this build.
	if prepared != nil {
		srcDir = prepared.dir
		callerModule = prepared.callerModule
	}

	// 3. Write generated source files
	if err := os.WriteFile(filepath.Join(srcDir, "program.lgb"), lgbBuf.Bytes(), 0644); err != nil {
		return err
	}
	mainSrc := wasmassets.RenderMain(storeID, hostEval, audio)
	if entryFrameEntry != "" {
		mainSrc = wasmassets.RenderMainForEntryFrame(storeID, hostEval, audio, entryNS, entryName, entryArgv)
	}
	if err := os.WriteFile(filepath.Join(srcDir, "main.go"), []byte(mainSrc), 0644); err != nil {
		return err
	}
	if wasmassets.HasBuildTag(buildTags, "gogen_ir") {
		letgoDir, err := gomod.FindLetGoSourceDir()
		if err != nil {
			return fmt.Errorf("gogen_ir wasm build requires local let-go source for wireup: %w", err)
		}
		if err := wasmassets.WriteGogenIRWireup(srcDir, letgoDir); err != nil {
			return err
		}
	}

	// 4. Write go.mod, unless the caller supplied one or lg compile -w did.
	if moduleDir == "" && prepared == nil {
		if err := writeGoModule(tmpDir, wasmModuleName); err != nil {
			return err
		}
	}

	// 5. Build WASM binary to temp dir. We intentionally skip `go mod tidy`:
	// the generated app imports only runtime packages, while tidy also walks
	// test-only deps from the replaced local module and can spuriously pull
	// network-only packages that the wasm build itself does not need.
	wasmPath := filepath.Join(tmpDir, "app.wasm")
	var build *exec.Cmd
	if useTinyGo {
		fmt.Println("building wasm with tinygo...")
		// -stack-size: TinyGo's wasm target auto-sizes goroutine stacks and falls
		// back to a 64KB default it can't bound against let-go's unbounded
		// interpreter recursion (Frame.Run→Func.Invoke→Frame.Run). Deep recursion
		// overflows the stack into adjacent static memory (the reader's macros map),
		// which manifested as the "3-minute hang". Override via LETGO_TINYGO_STACK
		// for sweeping. See docs-xsofy/tiny-let-go-the-stack-overflow-hunt.md.
		stack := os.Getenv("LETGO_TINYGO_STACK")
		if stack != "" && !tinyGoStackSizeRe.MatchString(stack) {
			fmt.Fprintf(os.Stderr, "warning: LETGO_TINYGO_STACK=%q is not a valid size (e.g. 1MB, 64KB); passing to tinygo as-is\n", stack)
		}
		if stack == "" {
			stack = "1MB"
		}
		// -panic=trap keeps the bundle small (a panic becomes a bare wasm
		// unreachable). Override with LETGO_TINYGO_PANIC=print while debugging so
		// the panic message reaches the console instead of a silent trap.
		panicMode := os.Getenv("LETGO_TINYGO_PANIC")
		if panicMode != "" && panicMode != "trap" && panicMode != "print" {
			fmt.Fprintf(os.Stderr, "warning: LETGO_TINYGO_PANIC=%q is not trap|print; passing to tinygo as-is\n", panicMode)
		}
		if panicMode == "" {
			panicMode = "trap"
		}
		// -opt=z is the size-lean default; LETGO_TINYGO_OPT=2 trades bundle
		// size for speed (tinygo accepts 0|1|2|s|z).
		optLevel := os.Getenv("LETGO_TINYGO_OPT")
		switch optLevel {
		case "":
			optLevel = "z"
		case "0", "1", "2", "s", "z":
		default:
			fmt.Fprintf(os.Stderr, "warning: LETGO_TINYGO_OPT=%q is not a known tinygo -opt level (0|1|2|s|z); passing as-is\n", optLevel)
		}
		gc := os.Getenv("LETGO_TINYGO_GC")
		if gc != "" {
			switch gc {
			case "none", "leaking", "conservative", "precise":
			default:
				fmt.Fprintf(os.Stderr, "warning: LETGO_TINYGO_GC=%q is not a known tinygo gc (none|leaking|conservative|precise); passing as-is\n", gc)
			}
		}
		// TinyGo 0.43+ wraps calls in panic-unwind catchers so recover() works;
		// their frames overflow the browser's native wasm stack on deep
		// interpreter recursion. Under -panic=trap nothing recovers, so drop
		// them where tinygo offers "none" (0.44+). -panic=print keeps them.
		var unwindNone bool
		if panicMode == "trap" {
			// The error is ignored on purpose: a failed probe yields empty
			// help, which means no flag and no warning, i.e. the old argv.
			help, _ := exec.Command("tinygo", "build", "-h").CombinedOutput()
			var warn bool
			unwindNone, warn = tinyGoUnwindDecision(panicMode, string(help))
			if warn {
				fmt.Fprintln(os.Stderr, "warning: this tinygo adds panic-unwind frames it cannot turn off, which can overflow the browser's wasm stack on deep recursion; tinygo 0.42 or 0.44+ avoids them")
			}
		}
		build = exec.Command("tinygo", tinyGoBuildArgs(wasmPath, optLevel, panicMode, stack, gc, buildTags, unwindNone)...)
		build.Dir = srcDir
		build.Env = tinyGoBuildEnv(os.Environ(), callerModule)
	} else {
		fmt.Println("building wasm...")
		args := wasmassets.GoBuildArgs(wasmPath, buildTags)
		if callerModule {
			// Explicit, so GOFLAGS=-mod=mod cannot edit the caller's go.mod.
			args = append([]string{args[0], "-mod=readonly"}, args[1:]...)
		}
		build = exec.Command(goTool, args...)
		build.Dir = srcDir
		build.Env = append(goEnv, "GOOS=js", "GOARCH=wasm")
	}
	build.Stderr = os.Stderr
	if err := build.Run(); err != nil {
		return fmt.Errorf("wasm build: %w", err)
	}

	// 6. Read the WASM binary. Inline mode gzip+base64s it into the page;
	// external mode ships it as a separate file the loader fetches + streams.
	wasmData, err := os.ReadFile(wasmPath)
	if err != nil {
		return err
	}
	var wasmB64 string
	if !externalWasm {
		fmt.Println("compressing...")
		var gzBuf bytes.Buffer
		gz, _ := gzip.NewWriterLevel(&gzBuf, gzip.BestCompression)
		gz.Write(wasmData)
		gz.Close()
		wasmB64 = base64.StdEncoding.EncodeToString(gzBuf.Bytes())
	}

	// 7. Read wasm_exec.js
	wasmExecJS, err := readWasmExecJS()
	if err != nil {
		return err
	}

	// 8. Build the HTML. shell=false emits the core glue only (no xterm shell
	// / CDN tags). externalWasm=true emits the streaming loader and an empty
	// inline payload (the wasm ships as main.wasm, written below).
	var html string
	if customShellTemplate != "" {
		tmpl, err := os.ReadFile(customShellTemplate)
		if err != nil {
			return fmt.Errorf("read -w-shell template %q: %w", customShellTemplate, err)
		}
		html = wasmassets.AssembleHTMLWithTemplate(string(tmpl), string(wasmExecJS), wasmB64, externalWasm, hostEval)
	} else {
		html = wasmassets.AssembleHTML(string(wasmExecJS), wasmB64, shell, externalWasm, hostEval)
	}

	// 9. Write output
	if err := os.MkdirAll(outDir, 0755); err != nil {
		return err
	}
	outPath := filepath.Join(outDir, "index.html")
	if err := os.WriteFile(outPath, []byte(html), 0644); err != nil {
		return err
	}

	// External mode: emit the raw wasm as a separately-servable asset. The
	// loader fetches it (instantiateStreaming) instead of decoding an inline blob.
	if externalWasm {
		if err := os.WriteFile(filepath.Join(outDir, "main.wasm"), wasmData, 0644); err != nil {
			return err
		}
	}

	// 10. Write coi-serviceworker.js for cross-origin isolation on hosted servers
	if err := os.WriteFile(filepath.Join(outDir, "coi-serviceworker.js"), []byte(coiServiceWorkerJS), 0644); err != nil {
		return err
	}

	// The debug companion lands last, so a failed build leaves no sidecar
	// claiming to describe a bundle that was never written.
	if debugData != nil {
		if err := os.WriteFile(debugPath, debugData, 0644); err != nil {
			return fmt.Errorf("writing debug companion: %w", err)
		}
	}

	fi, _ := os.Stat(outPath)
	fmt.Printf("output: %s (%.1f MB)\n", outPath, float64(fi.Size())/(1024*1024))
	if debugData != nil {
		fmt.Printf("debug companion: %s (%d bytes)\n", debugPath, len(debugData))
	}
	return nil
}

func prepareWasmBuildDirs(tmpDir string) error {
	for _, dir := range []string{
		filepath.Join(tmpDir, ".gocache"),
		filepath.Join(tmpDir, ".gotmp"),
	} {
		if err := os.MkdirAll(dir, 0755); err != nil {
			return err
		}
	}
	return nil
}

func wasmBuildEnv(tmpDir string) []string {
	return append(os.Environ(),
		"GOCACHE="+filepath.Join(tmpDir, ".gocache"),
		"GOTMPDIR="+filepath.Join(tmpDir, ".gotmp"),
	)
}

// tinyGoBuildArgs assembles the tinygo argv, the counterpart of
// wasm.GoBuildArgs on the stock-Go arm. buildTags carries LG_WASM_BUILD_TAGS:
// tinygo spells build tags the same way `go build` does, and a request that
// reaches only one arm is worse than one that reaches neither — the gogen_ir
// wireup is written to the build dir regardless of toolchain, so an unforwarded
// tag yields an ordinary bytecode build that is indistinguishable from a
// successful AOT one. optLevel, panicMode, stack and gc arrive already
// defaulted and warned about by the caller; gc empty means "leave tinygo's".
// unwindNone adds -panic-unwind=none; the caller decides it from the panic
// mode and tinygo's build help, since tinygo before 0.44 rejects that value.
// A trap build also carries tinyGoPanicTrapTag.
func tinyGoBuildArgs(wasmPath, optLevel, panicMode, stack, gc, buildTags string, unwindNone bool) []string {
	args := []string{"build",
		"-target=wasm", "-no-debug", "-opt=" + optLevel, "-panic=" + panicMode}
	if unwindNone {
		args = append(args, "-panic-unwind=none")
	}
	args = append(args, "-stack-size="+stack)
	if gc != "" {
		args = append(args, "-gc="+gc)
	}
	if panicMode == "trap" {
		buildTags = joinBuildTags(buildTags, tinyGoPanicTrapTag)
	}
	if buildTags != "" {
		args = append(args, "-tags", buildTags)
	}
	return append(args, "-o", wasmPath, ".")
}

// tinyGoPanicTrapTag marks a tinygo build made with -panic=trap. tinygo sets
// no build tag for its panic mode, and pkg/vm drops the native call paths'
// recover defer under this tag (native_recover_trap.go): nothing recovers in
// such a build, and the defer costs an allocation per call.
const tinyGoPanicTrapTag = "lg_panic_trap"

// joinBuildTags adds tag to a -tags value unless it is there. It keeps the
// value's own separator: tinygo, like go build, splits a value that contains
// a space on spaces only, so a comma after a space-separated list would glue
// tag to the list's last entry and lose both.
func joinBuildTags(tags, tag string) string {
	if wasmassets.HasBuildTag(tags, tag) {
		return tags
	}
	if tags == "" {
		return tag
	}
	if strings.Contains(tags, " ") {
		return tags + " " + tag
	}
	return tags + "," + tag
}

// tinyGoBuildEnv is the environment for the tinygo arm. tinygo has no -mod
// flag, but it loads packages through `go list`, which reads GOFLAGS, so a
// caller-module build appends -mod=readonly there: the last -mod in GOFLAGS
// wins, so a user's GOFLAGS=-mod=mod cannot edit the caller's go.mod, and the
// rest of their GOFLAGS is kept.
func tinyGoBuildEnv(environ []string, callerModule bool) []string {
	if !callerModule {
		return environ
	}
	env := make([]string, 0, len(environ)+1)
	goflags := "-mod=readonly"
	for _, kv := range environ {
		if v, ok := strings.CutPrefix(kv, "GOFLAGS="); ok {
			if v = strings.TrimSpace(v); v != "" {
				goflags = v + " " + goflags
			}
			continue
		}
		env = append(env, kv)
	}
	return append(env, "GOFLAGS="+goflags)
}

// tinygoFdWriteRe matches TinyGo's WASI fd_write import in its wasm_exec.js.
// TinyGo routes os.Stdout through this (NOT through globalThis.fs), and it
// line-buffers into logLine, emitting to console.log only on LF — so under our
// browser host the terminal output never reaches xterm, and xsofy's newline-less
// ANSI would never flush at all. Non-greedy up to the first `return 0;` (the only
// one in the function) captures the whole body.
var tinygoFdWriteRe = regexp.MustCompile(`(?s)fd_write: function\(fd, iovs_ptr, iovs_len, nwritten_ptr\) \{.*?return 0;\s*\},`)

// patchTinyGoStdout rewrites TinyGo's fd_write so fd 1/2 feed the host terminal
// sink (globalThis.fs.writeSync accumulates into outputBuf; term/flush -> _lgFlush
// posts it to xterm), writing bytes immediately rather than line-buffering. This
// is the seam stock Go's wasm_exec.js already honors via globalThis.fs; TinyGo's
// WASI path bypassed it. See docs-xsofy/tiny-let-go-the-stack-overflow-hunt.md
// "Sequel (2026-07-05)".
func patchTinyGoStdout(data []byte) []byte {
	const replacement = `fd_write: function(fd, iovs_ptr, iovs_len, nwritten_ptr) {
						let nwritten = 0;
						if (fd == 1 || fd == 2) {
							for (let iovs_i = 0; iovs_i < iovs_len; iovs_i++) {
								let iov_ptr = iovs_ptr + iovs_i*8; // wasm32
								let ptr = mem().getUint32(iov_ptr + 0, true);
								let len = mem().getUint32(iov_ptr + 4, true);
								nwritten += len;
								if (globalThis.fs && globalThis.fs.writeSync) {
									globalThis.fs.writeSync(fd, new Uint8Array(mem().buffer, ptr, len));
								}
							}
						}
						mem().setUint32(nwritten_ptr, nwritten, true);
						return 0;
					},`
	if !tinygoFdWriteRe.Match(data) {
		fmt.Fprintln(os.Stderr, "warning: could not patch TinyGo fd_write for terminal output (wasm_exec.js layout changed?)")
		return data
	}
	return tinygoFdWriteRe.ReplaceAll(data, []byte(replacement))
}

func readWasmExecJS() ([]byte, error) {
	if os.Getenv("LETGO_USE_TINYGO") == "1" {
		out, err := exec.Command("tinygo", "env", "TINYGOROOT").Output()
		if err != nil {
			return nil, fmt.Errorf("cannot find TINYGOROOT: %w", err)
		}
		root := strings.TrimSpace(string(out))
		src := filepath.Join(root, "targets", "wasm_exec.js")
		data, err := os.ReadFile(src)
		if err != nil {
			return nil, fmt.Errorf("tinygo wasm_exec.js not found at %s: %w", src, err)
		}
		return patchTinyGoStdout(data), nil
	}
	goroot, err := resolveGoRoot(os.Getenv("GOROOT"), func() ([]byte, error) {
		return exec.Command(gomod.GoToolPath(), "env", "GOROOT").Output()
	})
	if err != nil {
		return nil, err
	}
	return readGoWasmExecJS(goroot)
}

// resolveGoRoot asks the same Go executable selected for the WASM build where
// its tree lives. GoToolPath still prefers the toolchain that built let-go when
// it exists, but can fall back to PATH after a cached binary outlives that
// toolchain; runtime.GOROOT would remain stuck on the vanished build-time path.
func resolveGoRoot(configured string, query func() ([]byte, error)) (string, error) {
	if configured != "" {
		return configured, nil
	}
	out, err := query()
	if err != nil {
		return "", fmt.Errorf("cannot find GOROOT: %w", err)
	}
	return strings.TrimSpace(string(out)), nil
}

func readGoWasmExecJS(goroot string) ([]byte, error) {
	candidates := []string{
		filepath.Join(goroot, "lib", "wasm", "wasm_exec.js"),
		filepath.Join(goroot, "misc", "wasm", "wasm_exec.js"),
	}
	for _, src := range candidates {
		data, err := os.ReadFile(src)
		if err == nil {
			return data, nil
		}
	}
	return nil, fmt.Errorf("wasm_exec.js not found in GOROOT (%s)", goroot)
}
