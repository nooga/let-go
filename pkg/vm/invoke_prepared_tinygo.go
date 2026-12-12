//go:build tinygo && !scheduler.threads

/*
 * Copyright (c) 2026 let-go contributors; see CONTRIBUTORS.
 * SPDX-License-Identifier: MIT
 */

package vm

// TinyGo heap-allocates a PreparedCall declared in an invoke helper, once per
// call, where the Go compiler keeps it on the stack. The helpers reuse
// records through a pool instead.
//
// The pool has no lock, so this file is only for TinyGo's single-threaded
// schedulers (asyncify on wasm, tasks, none), where goroutines switch only
// at a park and never inside acquire or release. TinyGo's native builds
// default to scheduler.threads and take invoke_prepared.go.
var preparedCalls preparedCallPool

func acquirePreparedCall() *PreparedCall { return preparedCalls.acquire() }

func releasePreparedCall(p *PreparedCall) { preparedCalls.release(p) }
