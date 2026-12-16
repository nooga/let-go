//go:build tinygo

/*
 * Copyright (c) 2026 let-go contributors; see CONTRIBUTORS.
 * SPDX-License-Identifier: MIT
 */

package compiler

import "runtime/debug"

// pauseBootGC stops the collector for boot and returns the function that
// restores it. TinyGo's collector has no first-cycle trigger to step past.
func pauseBootGC() (resume func()) {
	prev := debug.SetGCPercent(-1)
	return func() { debug.SetGCPercent(prev) }
}
