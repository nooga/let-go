//go:build js && wasm

/*
 * Copyright (c) 2026 Matt Parrett
 * SPDX-License-Identifier: MIT
 *
 * HostWriter routes runtime output to the WASM bundle's JS host directly, via
 * a global _lgOutput(string) callback, instead of writing to os.Stdout/Stderr
 * and relying on the bundle's JS-side fs.writeSync shim to intercept fd 1/2.
 * Installed as the root binding of the *out* / *err* vars (see
 * NewWriterHandle), it makes (println ...) and the error sites reach
 * LetGoHost.onOutput as the Go-side dual of api.WithStdout.
 *
 * Same hidden contract shape as js/emit's _lgEmit: a global function
 *   _lgOutput(s string)
 * defined per mode by the bundle bootstrap (worker version postMessages to the
 * main thread; main-thread version calls LetGoHost._output directly). Resolved
 * per send, so boot order doesn't matter; if the bundle hasn't wired it
 * (running outside the official host), the output is dropped rather than
 * erroring — fire-and-forget, like emit.
 *
 * Every _lgOutput call crosses from Go to JS, and in worker mode is a
 * postMessage too, so a screen drawn cell by cell made hundreds of them per
 * frame. term/* writes are therefore held and sent together. Two rules keep
 * that from hiding output a program expects on screen:
 *
 *   - Only term/* writes are held. print, println and *err* go through Write,
 *     which sends at once, after anything held, so the order is kept.
 *   - Holding starts at the program's first flush. A program that draws and
 *     never flushes has nothing to mark its frames with, and is sent write by
 *     write.
 *
 * Held output is sent by a flush, by any Write, before the program reads or
 * polls for a key, before js/emit and surface/present, on exit, and in any
 * case once it is hostFrameMaxAge old.
 */

package rt

import (
	"fmt"
	"os"
	"sync"
	"syscall/js"
	"time"

	"github.com/nooga/let-go/pkg/vm"
)

const (
	// hostFrameMaxAge bounds how long term/* output waits for a flush: about
	// one frame at 60 Hz. The timer that enforces it needs the program to
	// yield, so writeFrame checks the age as well.
	hostFrameMaxAge = 16 * time.Millisecond

	// hostFrameMaxBytes bounds the memory one frame can hold.
	hostFrameMaxBytes = 64 << 10
)

// HostWriter is an io.Writer that forwards bytes to the JS _lgOutput global.
// The zero value is ready to use.
type HostWriter struct {
	mu      sync.Mutex
	buf     []byte
	since   time.Time // when buf stopped being empty
	timer   *time.Timer
	framed  bool // the program has flushed, so term/* writes are held
	sending bool // a goroutine is in _lgOutput and will send what is added to buf
}

// NewHostWriter returns a HostWriter. Pass it to NewWriterHandle to build an
// IOHandle suitable for the *out* / *err* vars.
func NewHostWriter() *HostWriter { return &HostWriter{} }

// Write sends p, after any held term/* output.
func (w *HostWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	w.buf = append(w.buf, p...)
	w.sendLocked()
	return len(p), nil
}

// writeFrame adds term/* output to the current frame. The frame is sent now if
// the program has never flushed, or if it is too old or too large to hold.
func (w *HostWriter) writeFrame(s string) {
	w.mu.Lock()
	if len(w.buf) == 0 {
		w.since = time.Now()
	}
	w.buf = append(w.buf, s...)
	if !w.framed || len(w.buf) >= hostFrameMaxBytes || time.Since(w.since) >= hostFrameMaxAge {
		w.sendLocked()
		return
	}
	if w.timer == nil {
		w.timer = time.AfterFunc(hostFrameMaxAge, w.sendLate)
	} else if len(w.buf) == len(s) {
		w.timer.Reset(hostFrameMaxAge)
	}
	w.mu.Unlock()
}

// Flush ends the current frame and sends it. IOHandle.Sync calls it for
// term/flush and clojure.core/flush.
func (w *HostWriter) Flush() error {
	w.mu.Lock()
	w.framed = true
	w.sendLocked()
	return nil
}

// send sends held output without counting as a flush by the program.
func (w *HostWriter) send() {
	w.mu.Lock()
	w.sendLocked()
}

// sendLate is send on the timer's goroutine, where a panic from a throwing
// onOutput handler has no guest code to land in and would end the program.
func (w *HostWriter) sendLate() {
	defer func() {
		if r := recover(); r != nil {
			fmt.Fprintf(os.Stderr, "output handler: %v\n", r)
		}
	}()
	w.send()
}

// sendLocked sends buf to _lgOutput. It is entered with mu held and returns
// with it released: an onOutput handler may call back into the runtime and
// print, which would deadlock if mu were held across the call. Output added
// while a send is in progress is sent by the goroutine already sending, so
// chunks cannot overtake each other.
func (w *HostWriter) sendLocked() {
	if w.sending {
		w.mu.Unlock()
		return
	}
	w.sending = true
	defer func() {
		// Also reached when _lgOutput throws.
		w.sending = false
		w.mu.Unlock()
	}()
	if w.timer != nil {
		w.timer.Stop()
	}
	for len(w.buf) > 0 {
		s := string(w.buf)
		w.buf = w.buf[:0]
		w.invoke(s)
	}
}

// invoke calls _lgOutput with mu released, and holds it again on return.
func (w *HostWriter) invoke(s string) {
	w.mu.Unlock()
	defer w.mu.Lock()
	out := js.Global().Get("_lgOutput")
	if out.IsUndefined() {
		return
	}
	out.Invoke(s)
}

// flushHostOutput sends the term/* output the installed host writer is
// holding. Anything the JS host can observe after a draw (an event, a surface
// frame, a wait for input, the end of the program) calls it first. It panics if
// the onOutput handler throws; called from a native, that becomes the guest's
// error, as it does for a write.
func flushHostOutput() {
	if registeredHostStdout == nil {
		return
	}
	if w, ok := registeredHostStdout.writer.(*HostWriter); ok {
		w.send()
	}
}

// FlushHostOutput is flushHostOutput for the generated main, which runs outside
// the VM: there a throwing onOutput handler would be a Go panic that ends the
// runtime, so it is returned as an error.
func FlushHostOutput() (err error) {
	defer vm.RecoverPanic(&err)
	flushHostOutput()
	return nil
}

// writeTerm is WriteToOut for term/* output: the same *out* binding, held as
// part of a frame when that binding is the JS host.
func writeTerm(ec *vm.ExecContext, s string) error {
	if h := resolveIOHandleVar(ec, "*out*"); h != nil {
		if w, ok := h.writer.(*HostWriter); ok {
			w.writeFrame(s)
			return nil
		}
	}
	return WriteToOut(ec, s)
}
