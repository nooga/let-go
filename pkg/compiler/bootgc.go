//go:build !tinygo

/*
 * Copyright (c) 2026 let-go contributors; see CONTRIBUTORS.
 * SPDX-License-Identifier: MIT
 */

package compiler

import (
	"os"
	"runtime"
	"runtime/debug"
	"runtime/metrics"
)

// goHeapMinimum is the heap size at which Go starts its first collection when
// GOGC is 100 (runtime.defaultHeapMinimum). The runtime scales it by GOGC/100.
const goHeapMinimum = 4 << 20

// firstGCPercent returns the GOGC value to run under until the first
// collection, given the value to end up at and the heap boot left behind.
//
// Before any collection has run, Go's trigger is goHeapMinimum*GOGC/100 and
// ignores how much is live. Boot leaves about that much on the heap, so
// restoring prev directly starts a cycle at once when boot ended just over the
// line and none when it ended just under: the same program gains or loses a
// collection per start as boot allocation drifts. The value returned puts the
// first trigger where a collection that had just finished would put it, at
// heap*(1+prev/100).
func firstGCPercent(prev int, heapBytes uint64) int {
	if prev <= 0 {
		return prev
	}
	first := heapBytes * uint64(100+prev) / goHeapMinimum
	if first <= uint64(prev) {
		return prev
	}
	// A heap far past anything boot produces would only overflow int on a
	// 32-bit target; cap it well above any real first step.
	if first > 1<<20 {
		first = 1 << 20
	}
	return int(first)
}

type gcSentinel struct {
	// A pointer field keeps the sentinel out of the tiny allocator, whose
	// objects share a block and may never run a finalizer.
	_ *byte
}

// pauseBootGC stops the collector and returns the function that starts it
// again. Bundle decode is a short burst of allocation, and a collection in the
// middle of it adds latency to every process start.
func pauseBootGC() (resume func()) {
	prev := debug.SetGCPercent(-1)
	return func() {
		// An explicit GOGC is the user's choice of trigger; leave it alone.
		if prev <= 0 || os.Getenv("GOGC") != "" {
			debug.SetGCPercent(prev)
			return
		}
		first := firstGCPercent(prev, heapObjectBytes())
		debug.SetGCPercent(first)
		if first == prev {
			return
		}
		// The raised value is for the first cycle only. A finalizer runs after
		// the collection that finds its object unreachable, which is the first
		// one, and from then on Go sizes the heap from what is live.
		runtime.SetFinalizer(new(gcSentinel), func(*gcSentinel) {
			// A host that set its own value in the meantime keeps it.
			if cur := debug.SetGCPercent(prev); cur != first {
				debug.SetGCPercent(cur)
			}
		})
	}
}

func heapObjectBytes() uint64 {
	s := []metrics.Sample{{Name: "/memory/classes/heap/objects:bytes"}}
	metrics.Read(s)
	if s[0].Value.Kind() != metrics.KindUint64 {
		return 0
	}
	return s[0].Value.Uint64()
}
