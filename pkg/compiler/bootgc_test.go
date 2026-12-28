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
		name   string
		prev   int
		heap   uint64
		cycles uint64
		want   int
	}{
		{"collector off stays off", -1, 5 * mb, 0, -1},
		{"a heap under half the minimum keeps prev", 100, 1 * mb, 0, 100},
		{"a heap at half the minimum keeps prev", 100, 2 * mb, 0, 100},
		{"a heap just under the minimum still moves the trigger to twice the heap", 100, 3 * mb, 0, 150},
		{"a heap just over the minimum moves the trigger to twice the heap", 100, 5 * mb, 0, 250},
		{"prev scales the step", 200, 4 * mb, 0, 300},
		{"an absurd heap is capped", 100, 1 << 50, 0, 1 << 20},
		{"a process that has collected keeps prev", 100, 5 * mb, 1, 100},
		{"a large host heap after a collection keeps prev", 100, 69 * mb, 7, 100},
	}
	for _, c := range cases {
		if got := firstGCPercent(c.prev, c.heap, c.cycles); got != c.want {
			t.Errorf("%s: firstGCPercent(%d, %d, %d) = %d, want %d", c.name, c.prev, c.heap, c.cycles, got, c.want)
		}
	}
}

// The raised value must not outlive the first collection.
func TestRestoreAfterCollection(t *testing.T) {
	orig := debug.SetGCPercent(100)
	defer debug.SetGCPercent(orig)

	debug.SetGCPercent(300)
	restoreAfterCollection(300, 100, firstStepRetries)
	waitForGOGC(t, 100)
}

// A host that swaps GOGC out and back around the first collection must not
// leave the raised value in place for good.
func TestRestoreAfterCollectionSurvivesAHostSwap(t *testing.T) {
	orig := debug.SetGCPercent(100)
	defer debug.SetGCPercent(orig)

	debug.SetGCPercent(300)
	restoreAfterCollection(300, 100, firstStepRetries)
	hostSaved := debug.SetGCPercent(50)
	runtime.GC()
	time.Sleep(20 * time.Millisecond)
	if got := gogcPercent(); got != 50 {
		t.Fatalf("GOGC = %d while the host holds 50", got)
	}
	debug.SetGCPercent(hostSaved)
	waitForGOGC(t, 100)
}

func TestRestoreAfterCollectionKeepsAHostValue(t *testing.T) {
	orig := debug.SetGCPercent(100)
	defer debug.SetGCPercent(orig)

	debug.SetGCPercent(300)
	restoreAfterCollection(300, 100, firstStepRetries)
	debug.SetGCPercent(50)
	for i := 0; i < firstStepRetries+3; i++ {
		runtime.GC()
		time.Sleep(10 * time.Millisecond)
	}
	if got := gogcPercent(); got != 50 {
		t.Fatalf("GOGC = %d, want the host's 50", got)
	}
}

func TestPauseBootGCAfterACollectionRestoresDirectly(t *testing.T) {
	t.Setenv("GOGC", "")
	orig := debug.SetGCPercent(100)
	defer debug.SetGCPercent(orig)
	runtime.GC()

	resume := pauseBootGC()
	ballast := make([]byte, 6<<20)
	resume()
	runtime.KeepAlive(ballast)

	if got := gogcPercent(); got != 100 {
		t.Fatalf("GOGC = %d after resume in a process that has collected, want 100", got)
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

	if got := gogcPercent(); got != 50 {
		t.Fatalf("GOGC = %d after resume, want the explicit 50", got)
	}
}

func waitForGOGC(t *testing.T, want int) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		runtime.GC()
		got := gogcPercent()
		if got == want {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("GOGC still %d after collections, want %d", got, want)
		}
		time.Sleep(5 * time.Millisecond)
	}
}
