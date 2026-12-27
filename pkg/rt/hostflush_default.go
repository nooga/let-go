//go:build !js || !wasm

/*
 * Copyright (c) 2026 Matt Parrett
 * SPDX-License-Identifier: MIT
 */

package rt

// flushHostOutput is a no-op here: only the WASM bundle's HostWriter holds
// output.
func flushHostOutput() {}
