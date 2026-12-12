//go:build tinygo && lg_panic_trap

/*
 * Copyright (c) 2026 let-go contributors; see CONTRIBUTORS.
 * SPDX-License-Identifier: MIT
 */

package vm

// recoverNativePanics is off in a TinyGo build made with -panic=trap. A
// panic there is a wasm trap and recover never runs, so the deferred
// RecoverPanic(&err) in the native call paths can do nothing, but it still
// makes TinyGo heap-allocate err on every call.
//
// TinyGo sets no build tag for its panic mode, so `lg -w` passes
// lg_panic_trap itself whenever it passes -panic=trap (pkg/cli/wasm.go).
const recoverNativePanics = false
