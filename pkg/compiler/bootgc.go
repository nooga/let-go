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
//
// That only holds before the first collection. Once one has run, as in a host
// that allocated before booting let-go, GOGC multiplies the live heap and a
// raised value would put the next collection many times further out, so a
// non-zero cycle count returns prev.
func firstGCPercent(prev int, heapBytes, cycles uint64) int {
	if prev <= 0 || cycles > 0 {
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

// firstStepRetries bounds how many collections the restore waits through when
// it finds GOGC changed under it.
const firstStepRetries = 3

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
		heapBytes, cycles := heapObjectsAndCycles()
		first := firstGCPercent(prev, heapBytes, cycles)
		debug.SetGCPercent(first)
		if first != prev {
			restoreAfterCollection(first, prev, firstStepRetries)
		}
	}
}

// restoreAfterCollection puts GOGC back to prev once a collection has run. A
// finalizer runs after the collection that finds its object unreachable, which
// is the next one, and from then on Go sizes the heap from what is live.
func restoreAfterCollection(first, prev, retries int) {
	runtime.SetFinalizer(new(gcSentinel), func(*gcSentinel) {
		// GOGC is read, not swapped: a swap would race a host that saves and
		// restores the value around its own work.
		if gogcPercent() == first {
			debug.SetGCPercent(prev)
			return
		}
		// The host holds another value. It may be a temporary one that it
		// swaps back to the raised value, so look again after the next few
		// collections; a host that set its own value for good keeps it.
		if retries > 0 {
			restoreAfterCollection(first, prev, retries-1)
		}
	})
}

func heapObjectsAndCycles() (heapBytes, cycles uint64) {
	s := []metrics.Sample{
		{Name: "/memory/classes/heap/objects:bytes"},
		{Name: "/gc/cycles/total:gc-cycles"},
	}
	metrics.Read(s)
	return sampleUint64(s[0]), sampleUint64(s[1])
}

// gogcPercent reads the current GOGC value without changing it. It returns -1
// when the runtime does not report one.
func gogcPercent() int {
	s := []metrics.Sample{{Name: "/gc/gogc:percent"}}
	metrics.Read(s)
	if s[0].Value.Kind() != metrics.KindUint64 {
		return -1
	}
	return int(s[0].Value.Uint64())
}

func sampleUint64(s metrics.Sample) uint64 {
	if s.Value.Kind() != metrics.KindUint64 {
		return 0
	}
	return s.Value.Uint64()
}
