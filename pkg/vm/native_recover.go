//go:build !(tinygo && lg_panic_trap)

/*
 * Copyright (c) 2026 let-go contributors; see CONTRIBUTORS.
 * SPDX-License-Identifier: MIT
 */

package vm

// recoverNativePanics makes a native call turn a Go panic into a let-go
// error. It is off only in native_recover_trap.go.
const recoverNativePanics = true
