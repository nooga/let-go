//go:build !tinygo || scheduler.threads

/*
 * Copyright (c) 2026 let-go contributors; see CONTRIBUTORS.
 * SPDX-License-Identifier: MIT
 */

package vm

// acquirePreparedCall gives a fixed-arity invoke helper its PreparedCall. It
// inlines and the record does not escape the helper, so the Go compiler keeps
// it on the stack.
//
// A TinyGo build with the threads scheduler takes this file too: it
// heap-allocates the record, but its goroutines run on real threads, which
// the unlocked pool in invoke_prepared_tinygo.go cannot serve.
func acquirePreparedCall() *PreparedCall { return new(PreparedCall) }

func releasePreparedCall(p *PreparedCall) { p.Release() }
