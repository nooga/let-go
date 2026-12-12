/*
 * Copyright (c) 2026 let-go contributors
 * SPDX-License-Identifier: MIT
 */

package cli

import (
	"errors"
	"os"
	"path/filepath"
	runtimeDebug "runtime/debug"
	"slices"
	"strings"
	"testing"

	"github.com/nooga/let-go/pkg/gomod"
)

func TestResolveGoRootUsesActiveToolchain(t *testing.T) {
	called := false
	got, err := resolveGoRoot("", func() ([]byte, error) {
		called = true
		return []byte("/active/go\n"), nil
	})
	if err != nil {
		t.Fatalf("resolveGoRoot: %v", err)
	}
	if !called {
		t.Fatal("resolveGoRoot did not query the active Go toolchain")
	}
	if got != "/active/go" {
		t.Errorf("resolveGoRoot = %q, want %q", got, "/active/go")
	}
}

func TestResolveGoRootHonorsEnvironment(t *testing.T) {
	got, err := resolveGoRoot("/configured/go", func() ([]byte, error) {
		return nil, errors.New("query should not run")
	})
	if err != nil {
		t.Fatalf("resolveGoRoot: %v", err)
	}
	if got != "/configured/go" {
		t.Errorf("resolveGoRoot = %q, want %q", got, "/configured/go")
	}
}

func TestReadGoWasmExecJSLayouts(t *testing.T) {
	for _, rel := range []string{
		filepath.Join("lib", "wasm", "wasm_exec.js"),
		filepath.Join("misc", "wasm", "wasm_exec.js"),
	} {
		t.Run(rel, func(t *testing.T) {
			root := t.TempDir()
			path := filepath.Join(root, rel)
			if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
				t.Fatal(err)
			}
			const want = "// active toolchain wasm_exec.js\n"
			if err := os.WriteFile(path, []byte(want), 0644); err != nil {
				t.Fatal(err)
			}
			got, err := readGoWasmExecJS(root)
			if err != nil {
				t.Fatalf("readGoWasmExecJS: %v", err)
			}
			if string(got) != want {
				t.Errorf("readGoWasmExecJS = %q, want %q", got, want)
			}
		})
	}
}

// The version handed to gomod.Generate must describe let-go, not the binary.
// For a custom lg the ldflags-stamped version is the HOST module's, and using
// it would pin the generated WASM module to a let-go release that does not
// exist.
func TestLetgoVersionFrom(t *testing.T) {
	dep := func(path, ver string) *runtimeDebug.Module {
		return &runtimeDebug.Module{Path: path, Version: ver}
	}
	tests := []struct {
		name    string
		info    *runtimeDebug.BuildInfo
		stamped string
		want    string
	}{
		{
			name:    "no build info falls back to the stamped version",
			info:    nil,
			stamped: "1.2.3",
			want:    "1.2.3",
		},
		{
			name:    "stock lg: let-go is the main module, stamp wins",
			info:    &runtimeDebug.BuildInfo{Main: runtimeDebug.Module{Path: gomod.ModulePath, Version: "v1.2.3"}},
			stamped: "1.2.3",
			want:    "1.2.3",
		},
		{
			name: "custom lg: let-go's own dep version wins over the host stamp",
			info: &runtimeDebug.BuildInfo{
				Main: runtimeDebug.Module{Path: "example.com/custom", Version: "v9.9.9"},
				Deps: []*runtimeDebug.Module{dep("example.com/other", "v1.0.0"), dep(gomod.ModulePath, "v1.2.3")},
			},
			stamped: "9.9.9",
			want:    "1.2.3",
		},
		{
			name: "custom lg with a pseudo-version dep",
			info: &runtimeDebug.BuildInfo{
				Main: runtimeDebug.Module{Path: "example.com/custom"},
				Deps: []*runtimeDebug.Module{dep(gomod.ModulePath, "v0.0.0-20260101000000-abcdef123456")},
			},
			stamped: "dev",
			want:    "0.0.0-20260101000000-abcdef123456",
		},
		{
			name: "empty dep version leaves no usable version",
			info: &runtimeDebug.BuildInfo{
				Main: runtimeDebug.Module{Path: "example.com/custom", Version: "v9.9.9"},
				Deps: []*runtimeDebug.Module{dep(gomod.ModulePath, "")},
			},
			stamped: "9.9.9",
			want:    "dev",
		},
		{
			// The documented local-replace setup: `require ... v0.0.0` plus a
			// directory replace. The require's placeholder names a release
			// that does not exist; the replacement (no version) must win and
			// send the build down the local-source path.
			name: "directory replace overrides the v0.0.0 require placeholder",
			info: &runtimeDebug.BuildInfo{
				Main: runtimeDebug.Module{Path: "example.com/custom", Version: "v9.9.9"},
				Deps: []*runtimeDebug.Module{{
					Path: gomod.ModulePath, Version: "v0.0.0",
					Replace: &runtimeDebug.Module{Path: gomod.ModulePath},
				}},
			},
			stamped: "9.9.9",
			want:    "dev",
		},
		{
			name: "versioned replace pins to the replacement's version",
			info: &runtimeDebug.BuildInfo{
				Main: runtimeDebug.Module{Path: "example.com/custom"},
				Deps: []*runtimeDebug.Module{{
					Path: gomod.ModulePath, Version: "v0.0.0",
					Replace: &runtimeDebug.Module{Path: gomod.ModulePath, Version: "v1.2.4"},
				}},
			},
			stamped: "dev",
			want:    "1.2.4",
		},
		{
			name: "let-go absent from deps does not leak the host version",
			info: &runtimeDebug.BuildInfo{
				Main: runtimeDebug.Module{Path: "example.com/custom", Version: "v9.9.9"},
				Deps: []*runtimeDebug.Module{dep("example.com/other", "v1.0.0")},
			},
			stamped: "9.9.9",
			want:    "dev",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := letgoVersionFrom(tt.info, tt.stamped); got != tt.want {
				t.Errorf("letgoVersionFrom() = %q, want %q", got, tt.want)
			}
		})
	}
}

// What rt exposes as let-go.version/let-go.commit must describe the runtime,
// not the host CLI. A custom binary calling cli.Main("host-v9", ...) may not
// leak "host-v9" into System/getProperty feature checks.
func TestRuntimeMetadataFrom(t *testing.T) {
	tests := []struct {
		name                string
		info                *runtimeDebug.BuildInfo
		hostVer, hostCommit string
		wantVer, wantCommit string
	}{
		{
			name:    "no build info falls back to the host stamp",
			info:    nil,
			hostVer: "1.2.3", hostCommit: "abc",
			wantVer: "1.2.3", wantCommit: "abc",
		},
		{
			name:    "stock lg: let-go is the main module, host stamp IS the runtime",
			info:    &runtimeDebug.BuildInfo{Main: runtimeDebug.Module{Path: gomod.ModulePath}},
			hostVer: "1.2.3", hostCommit: "abc",
			wantVer: "1.2.3", wantCommit: "abc",
		},
		{
			name: "custom host metadata does not overwrite the runtime identity",
			info: &runtimeDebug.BuildInfo{
				Main: runtimeDebug.Module{Path: "example.com/custom", Version: "v9.0.0"},
				Deps: []*runtimeDebug.Module{{Path: gomod.ModulePath, Version: "v1.2.3"}},
			},
			hostVer: "host-v9", hostCommit: "hostcommit000",
			wantVer: "1.2.3", wantCommit: "none",
		},
		{
			name: "pseudo-version dep yields its revision as the commit",
			info: &runtimeDebug.BuildInfo{
				Main: runtimeDebug.Module{Path: "example.com/custom"},
				Deps: []*runtimeDebug.Module{{Path: gomod.ModulePath, Version: "v0.0.0-20260101000000-abcdef123456"}},
			},
			hostVer: "host-v9", hostCommit: "hostcommit000",
			wantVer: "0.0.0-20260101000000-abcdef123456", wantCommit: "abcdef123456",
		},
		{
			name: "directory replace resolves to dev/none, not the host stamp",
			info: &runtimeDebug.BuildInfo{
				Main: runtimeDebug.Module{Path: "example.com/custom"},
				Deps: []*runtimeDebug.Module{{
					Path: gomod.ModulePath, Version: "v0.0.0",
					Replace: &runtimeDebug.Module{Path: gomod.ModulePath},
				}},
			},
			hostVer: "host-v9", hostCommit: "hostcommit000",
			wantVer: "dev", wantCommit: "none",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ver, com := runtimeMetadataFrom(tt.info, tt.hostVer, tt.hostCommit)
			if ver != tt.wantVer || com != tt.wantCommit {
				t.Errorf("runtimeMetadataFrom() = (%q, %q), want (%q, %q)",
					ver, com, tt.wantVer, tt.wantCommit)
			}
		})
	}
}

// A custom host built against a `replace` must carry the whole directive into
// the generated WASM module. Reducing it to a version pins the wrong module
// for a fork; reducing it to a path loses the version. And a relative
// directory path is unrecoverable from a built binary — build info records
// it verbatim and carries no module root — so it is an error, not a guess.
func TestLetgoReplacementFrom(t *testing.T) {
	withReplace := func(replacePath, replaceVer string) *runtimeDebug.BuildInfo {
		return &runtimeDebug.BuildInfo{
			Main: runtimeDebug.Module{Path: "example.com/custom"},
			Deps: []*runtimeDebug.Module{{
				Path: gomod.ModulePath, Version: "v0.0.0",
				Replace: &runtimeDebug.Module{Path: replacePath, Version: replaceVer},
			}},
		}
	}
	tests := []struct {
		name    string
		info    *runtimeDebug.BuildInfo
		want    *gomod.Replacement
		wantErr string
	}{
		{name: "no build info", info: nil, want: nil},
		{
			name: "no replace",
			info: &runtimeDebug.BuildInfo{
				Main: runtimeDebug.Module{Path: "example.com/custom"},
				Deps: []*runtimeDebug.Module{{Path: gomod.ModulePath, Version: "v1.2.3"}},
			},
			want: nil,
		},
		{
			// Go writes "(devel)" as the version of a directory replacement.
			name: "absolute directory replace with (devel)",
			info: withReplace("/src/let-go", "(devel)"),
			want: &gomod.Replacement{Path: "/src/let-go"},
		},
		{
			name: "absolute directory replace with an empty version",
			info: withReplace("/src/let-go", ""),
			want: &gomod.Replacement{Path: "/src/let-go"},
		},
		{
			name:    "relative directory replace is an error",
			info:    withReplace("../let-go", "(devel)"),
			wantErr: "relative",
		},
		{
			name: "fork replace keeps its module path and version",
			info: withReplace("example.com/fork", "v1.2.3"),
			want: &gomod.Replacement{Path: "example.com/fork", Version: "v1.2.3"},
		},
		{
			name: "same-path pin is carried verbatim too",
			info: withReplace(gomod.ModulePath, "v1.2.4"),
			want: &gomod.Replacement{Path: gomod.ModulePath, Version: "v1.2.4"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := letgoReplacementFrom(tt.info)
			if tt.wantErr != "" {
				if err == nil {
					t.Fatalf("letgoReplacementFrom() = %+v, want an error mentioning %q", got, tt.wantErr)
				}
				for _, want := range []string{tt.wantErr, "LETGO_SRC"} {
					if !strings.Contains(err.Error(), want) {
						t.Errorf("error %q should mention %q", err, want)
					}
				}
				return
			}
			if err != nil {
				t.Fatalf("letgoReplacementFrom() error: %v", err)
			}
			if (got == nil) != (tt.want == nil) || (got != nil && *got != *tt.want) {
				t.Errorf("letgoReplacementFrom() = %+v, want %+v", got, tt.want)
			}
		})
	}
}

// LETGO_SRC is the explicit override and must win BEFORE build info is
// consulted: it is the only way out for a host whose replace is relative, so
// an error from the unrecoverable replacement may not pre-empt it.
func TestWasmLetgoSource(t *testing.T) {
	replaced := func(path, ver string) *runtimeDebug.BuildInfo {
		return &runtimeDebug.BuildInfo{
			Main: runtimeDebug.Module{Path: "example.com/custom"},
			Deps: []*runtimeDebug.Module{{
				Path: gomod.ModulePath, Version: "v0.0.0",
				Replace: &runtimeDebug.Module{Path: path, Version: ver},
			}},
		}
	}
	t.Run("no override, relative replace: the error surfaces", func(t *testing.T) {
		if _, err := wasmLetgoSource("", replaced("../let-go", "(devel)")); err == nil {
			t.Error("expected the relative-replace error")
		}
	})
	t.Run("override set, relative replace: override wins, no error", func(t *testing.T) {
		rep, err := wasmLetgoSource("/src/let-go", replaced("../let-go", "(devel)"))
		if err != nil || rep != nil {
			t.Errorf("wasmLetgoSource() = (%+v, %v), want (nil, nil)", rep, err)
		}
	})
	t.Run("override set, fork replace: override still wins", func(t *testing.T) {
		rep, err := wasmLetgoSource("/src/let-go", replaced("example.com/fork", "v1.2.3"))
		if err != nil || rep != nil {
			t.Errorf("wasmLetgoSource() = (%+v, %v), want (nil, nil)", rep, err)
		}
	})
	t.Run("no override, absolute replace: the replacement is used", func(t *testing.T) {
		rep, err := wasmLetgoSource("", replaced("/src/let-go", "(devel)"))
		if err != nil || rep == nil || rep.Path != "/src/let-go" || rep.Version != "" {
			t.Errorf("wasmLetgoSource() = (%+v, %v), want the directory replacement", rep, err)
		}
	})
}

// TestTinyGoBuildArgs pins the tinygo argv, and in particular that
// LG_WASM_BUILD_TAGS reaches it. The tinygo arm assembled its own argv and
// dropped the tags, so `LETGO_USE_TINYGO=1 LG_WASM_BUILD_TAGS=gogen_ir`
// produced a bundle byte-identical to the tags-free build: an AOT request that
// silently returned a bytecode build.
func TestTinyGoBuildArgs(t *testing.T) {
	const wasmPath = "/tmp/out/app.wasm"
	tests := []struct {
		name       string
		panicMode  string
		gc         string
		buildTags  string
		unwindNone bool
		want       []string
	}{
		{
			name: "a trap build carries the trap tag and no -gc",
			want: []string{"build", "-target=wasm", "-no-debug", "-opt=z", "-panic=trap",
				"-stack-size=1MB", "-tags", "lg_panic_trap", "-o", wasmPath, "."},
		},
		{
			name:      "a print build can recover, so it carries no trap tag",
			panicMode: "print",
			want: []string{"build", "-target=wasm", "-no-debug", "-opt=z", "-panic=print",
				"-stack-size=1MB", "-o", wasmPath, "."},
		},
		{
			name:      "build tags are forwarded",
			buildTags: "gogen_ir",
			want: []string{"build", "-target=wasm", "-no-debug", "-opt=z", "-panic=trap",
				"-stack-size=1MB", "-tags", "gogen_ir,lg_panic_trap", "-o", wasmPath, "."},
		},
		{
			name:      "several tags pass through as one comma-joined value",
			buildTags: "gogen_ir,lg_profile",
			want: []string{"build", "-target=wasm", "-no-debug", "-opt=z", "-panic=trap",
				"-stack-size=1MB", "-tags", "gogen_ir,lg_profile,lg_panic_trap", "-o", wasmPath, "."},
		},
		{
			name:      "a trap tag the caller already asked for is not repeated",
			buildTags: "lg_panic_trap gogen_ir",
			want: []string{"build", "-target=wasm", "-no-debug", "-opt=z", "-panic=trap",
				"-stack-size=1MB", "-tags", "lg_panic_trap gogen_ir", "-o", wasmPath, "."},
		},
		{
			// tinygo splits a -tags value that contains a space on spaces
			// only, so a comma here would glue the trap tag to lg_profile.
			name:      "the trap tag joins a space-separated list with a space",
			buildTags: "gogen_ir lg_profile",
			want: []string{"build", "-target=wasm", "-no-debug", "-opt=z", "-panic=trap",
				"-stack-size=1MB", "-tags", "gogen_ir lg_profile lg_panic_trap", "-o", wasmPath, "."},
		},
		{
			name:      "a print build forwards the caller's tags unchanged",
			panicMode: "print",
			buildTags: "gogen_ir",
			want: []string{"build", "-target=wasm", "-no-debug", "-opt=z", "-panic=print",
				"-stack-size=1MB", "-tags", "gogen_ir", "-o", wasmPath, "."},
		},
		{
			name:      "-gc and -tags coexist",
			gc:        "precise",
			buildTags: "gogen_ir",
			want: []string{"build", "-target=wasm", "-no-debug", "-opt=z", "-panic=trap",
				"-stack-size=1MB", "-gc=precise", "-tags", "gogen_ir,lg_panic_trap", "-o", wasmPath, "."},
		},
		{
			name:       "-panic-unwind=none follows -panic",
			unwindNone: true,
			want: []string{"build", "-target=wasm", "-no-debug", "-opt=z", "-panic=trap",
				"-panic-unwind=none", "-stack-size=1MB", "-tags", "lg_panic_trap", "-o", wasmPath, "."},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			panicMode := tt.panicMode
			if panicMode == "" {
				panicMode = "trap"
			}
			got := tinyGoBuildArgs(wasmPath, "z", panicMode, "1MB", tt.gc, tt.buildTags, tt.unwindNone)
			if !slices.Equal(got, tt.want) {
				t.Errorf("tinyGoBuildArgs() =\n  %q\nwant\n  %q", got, tt.want)
			}
		})
	}
}

// TestTinyGoPanicUnwindValues pins how the -panic-unwind values are read from
// tinygo's build help. The fixtures are the lines each release prints: 0.42
// has no flag, 0.43 offers no "none", 0.44 does. -panic's own value list sits
// nearby and must not be mistaken for it.
func TestTinyGoPanicUnwindValues(t *testing.T) {
	const panicLine = "  -panic string\n    \tpanic strategy (print, trap) (default \"print\")\n"
	tests := []struct {
		name string
		help string
		want []string
	}{
		{"0.42 has no flag", panicLine + "  -port string\n", nil},
		{"0.43 lists no none", panicLine +
			"  -panic-unwind string\n    \tpanic unwind strategy (auto, explicit)\n", []string{"auto", "explicit"}},
		{"0.44 lists none", panicLine +
			"  -panic-unwind string\n    \tpanic unwind strategy (auto, explicit, none)\n", []string{"auto", "explicit", "none"}},
		{"no tinygo on PATH", "", nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := tinyGoPanicUnwindValues(tt.help); !slices.Equal(got, tt.want) {
				t.Errorf("tinyGoPanicUnwindValues() = %q, want %q", got, tt.want)
			}
		})
	}
}

// TestTinyGoUnwindDecision pins which builds get -panic-unwind=none and which
// get the 0.43 warning: only trap mode qualifies, and only a tinygo whose help
// lists "none" gets the flag.
func TestTinyGoUnwindDecision(t *testing.T) {
	const (
		help042 = "  -panic string\n    \tpanic strategy (print, trap) (default \"print\")\n"
		help043 = help042 + "  -panic-unwind string\n    \tpanic unwind strategy (auto, explicit)\n"
		help044 = help042 + "  -panic-unwind string\n    \tpanic unwind strategy (auto, explicit, none)\n"
	)
	tests := []struct {
		name, panicMode, help string
		unwindNone, warn      bool
	}{
		{"0.42 trap", "trap", help042, false, false},
		{"0.43 trap warns", "trap", help043, false, true},
		{"0.44 trap gets none", "trap", help044, true, false},
		{"0.44 print keeps unwinding", "print", help044, false, false},
		{"0.43 print keeps unwinding", "print", help043, false, false},
		{"no tinygo help", "trap", "", false, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			unwindNone, warn := tinyGoUnwindDecision(tt.panicMode, tt.help)
			if unwindNone != tt.unwindNone || warn != tt.warn {
				t.Errorf("tinyGoUnwindDecision(%q, help) = (%v, %v), want (%v, %v)",
					tt.panicMode, unwindNone, warn, tt.unwindNone, tt.warn)
			}
		})
	}
}

// TestTinyGoBuildEnv pins how a caller-module build holds tinygo to the
// caller's go.mod: tinygo has no -mod flag, so -mod=readonly goes last in
// GOFLAGS, where it overrides a user's -mod=mod without dropping their other
// flags.
func TestTinyGoBuildEnv(t *testing.T) {
	tests := []struct {
		name         string
		environ      []string
		callerModule bool
		want         []string
	}{
		{
			name:    "no caller module: environment unchanged",
			environ: []string{"HOME=/h", "GOFLAGS=-mod=mod"},
			want:    []string{"HOME=/h", "GOFLAGS=-mod=mod"},
		},
		{
			name:         "caller module, no GOFLAGS",
			environ:      []string{"HOME=/h"},
			callerModule: true,
			want:         []string{"HOME=/h", "GOFLAGS=-mod=readonly"},
		},
		{
			name:         "caller module: the user's GOFLAGS are kept and -mod=readonly goes last",
			environ:      []string{"GOFLAGS=-mod=mod -trimpath", "HOME=/h"},
			callerModule: true,
			want:         []string{"HOME=/h", "GOFLAGS=-mod=mod -trimpath -mod=readonly"},
		},
		{
			name:         "caller module, empty GOFLAGS",
			environ:      []string{"GOFLAGS=", "HOME=/h"},
			callerModule: true,
			want:         []string{"HOME=/h", "GOFLAGS=-mod=readonly"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := tinyGoBuildEnv(tt.environ, tt.callerModule)
			if !slices.Equal(got, tt.want) {
				t.Errorf("tinyGoBuildEnv() =\n  %q\nwant\n  %q", got, tt.want)
			}
		})
	}
}

// preparedWasmBuild clears the hand-off variables once it reads them, so the
// go build lg -w runs never sees them, and accepts only a directory holding
// what lg compile writes there: go.mod, or the marker in a caller's module.
func TestPreparedWasmBuildClearsTheHandOff(t *testing.T) {
	dir := t.TempDir()
	t.Setenv(preparedDirEnv, dir)
	t.Setenv(preparedModuleEnv, "")
	if _, err := preparedWasmBuild("", "app/-main"); err == nil || !strings.Contains(err.Error(), "has no go.mod") {
		t.Fatalf("unprepared dir: got %v, want a no go.mod error", err)
	}
	if os.Getenv(preparedDirEnv) != "" || os.Getenv(preparedModuleEnv) != "" {
		t.Fatal("the hand-off variables are still set after an error")
	}

	if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module m\n"), 0644); err != nil {
		t.Fatal(err)
	}
	t.Setenv(preparedDirEnv, dir)
	p, err := preparedWasmBuild("", "app/-main")
	if err != nil || p == nil || p.dir != dir || p.callerModule {
		t.Fatalf("prepared dir: got %+v, %v", p, err)
	}
	if os.Getenv(preparedDirEnv) != "" {
		t.Fatal("the hand-off variable is still set after a prepared build")
	}

	t.Setenv(preparedDirEnv, dir)
	t.Setenv(preparedModuleEnv, "1")
	if _, err := preparedWasmBuild("", "app/-main"); err == nil || !strings.Contains(err.Error(), generatedMarker) {
		t.Fatalf("caller module without the marker: got %v", err)
	}
}
