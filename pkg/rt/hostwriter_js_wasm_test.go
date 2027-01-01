//go:build js && wasm

/*
 * Copyright (c) 2026 Matt Parrett
 * SPDX-License-Identifier: MIT
 */

package rt

import (
	"reflect"
	"strings"
	"syscall/js"
	"testing"
	"time"
)

// captureHostOutput installs an _lgOutput that records each call, after
// running onChunk on it.
func captureHostOutput(t *testing.T, onChunk func(string)) *[]string {
	t.Helper()
	got := &[]string{}
	fn := js.FuncOf(func(_ js.Value, args []js.Value) any {
		s := args[0].String()
		*got = append(*got, s)
		if onChunk != nil {
			onChunk(s)
		}
		return nil
	})
	js.Global().Set("_lgOutput", fn)
	t.Cleanup(func() {
		js.Global().Delete("_lgOutput")
		fn.Release()
	})
	return got
}

func wantChunks(t *testing.T, got *[]string, want ...string) {
	t.Helper()
	if !reflect.DeepEqual(*got, want) {
		t.Fatalf("chunks = %q, want %q", *got, want)
	}
}

func TestHostWriterSendsEachWriteUntilFirstFlush(t *testing.T) {
	got := captureHostOutput(t, nil)
	w := NewHostWriter()
	w.writeFrame("a")
	w.writeFrame("b")
	wantChunks(t, got, "a", "b")
	w.Flush()
	w.writeFrame("c")
	w.writeFrame("d")
	wantChunks(t, got, "a", "b")
	w.Flush()
	wantChunks(t, got, "a", "b", "cd")
}

func TestHostWriterWriteSendsHeldFrameFirst(t *testing.T) {
	got := captureHostOutput(t, nil)
	w := NewHostWriter()
	w.Flush()
	w.writeFrame("a")
	w.Write([]byte("b\n"))
	w.Write([]byte("c"))
	wantChunks(t, got, "ab\n", "c")
}

func TestHostWriterSendsUnflushedFrameOnceProgramYields(t *testing.T) {
	got := captureHostOutput(t, nil)
	w := NewHostWriter()
	w.Flush()
	// Twice: the second frame reuses the first one's timer.
	w.writeFrame("a")
	time.Sleep(5 * hostFrameMaxAge)
	wantChunks(t, got, "a")
	w.writeFrame("b")
	time.Sleep(5 * hostFrameMaxAge)
	wantChunks(t, got, "a", "b")
}

func TestHostWriterSendsOldFrameWithoutYielding(t *testing.T) {
	got := captureHostOutput(t, nil)
	w := NewHostWriter()
	w.Flush()
	w.writeFrame("a")
	for start := time.Now(); time.Since(start) < 2*hostFrameMaxAge; {
	}
	w.writeFrame("b")
	if s := strings.Join(*got, ""); s != "ab" {
		t.Fatalf("sent %q, want %q", s, "ab")
	}
}

func TestHostWriterSendsLargeFrameInParts(t *testing.T) {
	got := captureHostOutput(t, nil)
	w := NewHostWriter()
	w.Flush()
	w.writeFrame(strings.Repeat("x", hostFrameMaxBytes))
	if len(*got) != 1 || len((*got)[0]) != hostFrameMaxBytes {
		t.Fatalf("got %d chunks, want the full buffer sent once", len(*got))
	}
}

// An onOutput handler may call into the runtime (LetGoHost.eval) and print.
func TestHostWriterHandlerMayWrite(t *testing.T) {
	w := NewHostWriter()
	got := captureHostOutput(t, func(s string) {
		if s == "a" {
			w.Write([]byte("b"))
		}
	})
	w.Write([]byte("a"))
	wantChunks(t, got, "a", "b")
}

func TestHostWriterSurvivesThrowingHandler(t *testing.T) {
	js.Global().Set("_lgOutput", js.Global().Get("Function").New("throw new Error('boom')"))
	w := NewHostWriter()
	w.Flush()
	// On the timer's goroutine the panic must not end the program.
	w.writeFrame("lost")
	time.Sleep(5 * hostFrameMaxAge)
	// On the program's own goroutine it still reaches the caller.
	func() {
		defer func() {
			if recover() == nil {
				t.Error("Write hid the handler's error")
			}
		}()
		w.Write([]byte("lost"))
	}()
	got := captureHostOutput(t, nil)
	w.Write([]byte("a"))
	wantChunks(t, got, "a")
}
