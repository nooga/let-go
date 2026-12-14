//go:build !tinygo

/*
 * Copyright (c) 2026 let-go contributors; see CONTRIBUTORS.
 * SPDX-License-Identifier: MIT
 */

package compiler

import (
	"runtime"
	"runtime/debug"
	"testing"
	"time"
)

func TestFirstGCPercent(t *testing.T) {
	const mb = 1 << 20
	cases := []struct {
		name string
		prev int
		heap uint64
		want int
	}{
		{"collector off stays off", -1, 5 * mb, -1},
		{"a heap under half the minimum keeps prev", 100, 1 * mb, 100},
		{"a heap at half the minimum keeps prev", 100, 2 * mb, 100},
		{"a heap just under the minimum still moves the trigger to twice the heap", 100, 3 * mb, 150},
		{"a heap just over the minimum moves the trigger to twice the heap", 100, 5 * mb, 250},
		{"prev scales the step", 200, 4 * mb, 300},
		{"an absurd heap is capped", 100, 1 << 50, 1 << 20},
	}
	for _, c := range cases {
		if got := firstGCPercent(c.prev, c.heap); got != c.want {
			t.Errorf("%s: firstGCPercent(%d, %d) = %d, want %d", c.name, c.prev, c.heap, got, c.want)
		}
	}
}

// The raised value must not outlive the first collection.
func TestPauseBootGCRestoresAfterFirstCollection(t *testing.T) {
	t.Setenv("GOGC", "")
	orig := debug.SetGCPercent(100)
	defer debug.SetGCPercent(orig)

	resume := pauseBootGC()
	ballast := make([]byte, 6<<20)
	resume()
	runtime.KeepAlive(ballast)

	raised := debug.SetGCPercent(100)
	debug.SetGCPercent(raised)
	if raised <= 100 {
		t.Fatalf("after resume with a %d MiB heap GOGC = %d, want a first step above 100", len(ballast)>>20, raised)
	}

	deadline := time.Now().Add(5 * time.Second)
	for {
		runtime.GC()
		cur := debug.SetGCPercent(100)
		debug.SetGCPercent(cur)
		if cur == 100 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("GOGC still %d after collections, want 100", cur)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestPauseBootGCLeavesExplicitGOGCAlone(t *testing.T) {
	t.Setenv("GOGC", "50")
	orig := debug.SetGCPercent(50)
	defer debug.SetGCPercent(orig)

	resume := pauseBootGC()
	ballast := make([]byte, 6<<20)
	resume()
	runtime.KeepAlive(ballast)

	if cur := debug.SetGCPercent(50); cur != 50 {
		t.Fatalf("GOGC = %d after resume, want the explicit 50", cur)
	}
}
