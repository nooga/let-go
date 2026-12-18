//go:build js && wasm

/*
 * Copyright (c) 2026 Matt Parrett
 * SPDX-License-Identifier: MIT
 */

package audio

import (
	"encoding/binary"
	"errors"
	"math"
	"sync"
	"syscall/js"

	"github.com/nooga/let-go/pkg/rt"
)

// The browser capture backend, the mirror of web.go: the page captures into a
// SharedArrayBuffer ring through an AudioWorklet, and audio/read! copies out
// of it. The page side (the AudioContext, getUserMedia or a source the shell
// supplies, the worklet, the gesture unlock) lives in lg-host-core.js behind
// _lgAudioInOpen. lg -w -w-audio links this file in.
//
// DRAFT: shared memory only. Without SharedArrayBuffer the samples would have
// to arrive as messages, which a worker running a render loop never yields to
// take, so this refuses instead of delivering nothing.
//
// Ring layout, which MUST stay in sync with lg-host-core.js: data is cap
// mono float32 frames; ctrl is an Int32Array of [written, rate, state,
// overruns]. written counts every frame the worklet has written, wrapping at
// 2^31, so the reader can tell how far behind it is; rate is the capture
// context's sample rate, 0 until it runs; state follows web.go's page states;
// overruns counts frames the reader lost.
const (
	inCap      = 1 << 17 // frames: about 2.7 s at 48 kHz
	inWritten  = 0
	inRate     = 1
	inState    = 2
	inOverruns = 3

	// The reader keeps this many frames clear of the writer: frames the
	// worklet may be writing but hasn't published (a 128-frame render
	// quantum) must never be in what Read copies. See Read.
	inSlack = 4096
	inKeep  = inCap - inSlack // the most frames Read can be behind
)

var errPageFailed = errors.New("audio: the page could not start capture (microphone refused, no device, or a host error in the console); audio/listen tries again")

type webIn struct {
	mu      sync.Mutex
	started bool
	err     error // why Listen could not start at all

	ctrl    js.Value // Int32Array over the control block
	data    js.Value // Uint8Array over the sample ring
	atomics js.Value
	read    int32  // frames consumed, in written's numbering
	raw     []byte // scratch for one copy out of the ring
}

func init() { rt.SetAudioInputRoot(&webIn{}) }

// afterCopy, when set, runs between Read's copy and its overwrite check: the
// tests stand in for the worklet writing while Read copies.
var afterCopy func()

// Listen starts capture, or does nothing if it is starting or running. After
// a failure, a synchronous one or the page's, it tries again from scratch:
// the user may since have granted the microphone.
func (in *webIn) Listen() error {
	in.mu.Lock()
	defer in.mu.Unlock()
	if in.started && in.err == nil && in.load(inState) != pageFailed {
		return nil
	}
	in.closeLocked()
	in.started = true
	g := js.Global()
	open := g.Get("_lgAudioInOpen")
	if open.Type() != js.TypeFunction {
		in.err = errors.New("audio: this page has no audio input host; build the bundle with lg -w -w-audio")
		return in.err
	}
	if !g.Get("crossOriginIsolated").Truthy() || g.Get("SharedArrayBuffer").IsUndefined() {
		in.err = errors.New("audio: input needs a cross-origin isolated page (SharedArrayBuffer)")
		return in.err
	}
	sab := g.Get("SharedArrayBuffer")
	samples, ctrl := sab.New(inCap*4), sab.New(16)
	in.ctrl = g.Get("Int32Array").New(ctrl)
	in.data = g.Get("Uint8Array").New(samples)
	in.atomics = g.Get("Atomics")
	in.read = 0
	// The page opens asynchronously (permission prompt, worklet load) and
	// reports failure through the state cell, as output does; Err reads it.
	open.Invoke(map[string]any{"cap": inCap, "data": samples, "ctrl": ctrl})
	return nil
}

// Close releases the microphone: the page stops its tracks and closes the
// capture context. Listen starts again afresh.
func (in *webIn) Close() error {
	in.mu.Lock()
	defer in.mu.Unlock()
	in.closeLocked()
	return nil
}

func (in *webIn) closeLocked() {
	if in.started && in.err == nil {
		if c := js.Global().Get("_lgAudioInClose"); c.Type() == js.TypeFunction {
			c.Invoke()
		}
	}
	in.started, in.err = false, nil
	in.ctrl, in.data = js.Undefined(), js.Undefined()
}

// Err reports why capture isn't running: Listen's own failure, or the page's
// (a refused permission, no device). Nil while starting or running, and while
// the context waits for a user gesture: that clears by itself, and callers
// treat Err as final until they listen again.
func (in *webIn) Err() error {
	in.mu.Lock()
	defer in.mu.Unlock()
	if in.err != nil {
		return in.err
	}
	if in.started && in.load(inState) == pageFailed {
		return errPageFailed
	}
	return nil
}

// load reads a control cell; callers hold mu and have started without error.
func (in *webIn) load(i int) int32 {
	if in.ctrl.IsUndefined() {
		return 0
	}
	return int32(in.atomics.Call("load", in.ctrl, i).Int())
}

func (in *webIn) Rate() int {
	in.mu.Lock()
	defer in.mu.Unlock()
	return int(in.load(inRate))
}

// Listening needs frames, not only a running context: a microphone's context
// runs seconds before its stream delivers (measured in Chromium, 2026-12-16).
func (in *webIn) Listening() bool {
	in.mu.Lock()
	defer in.mu.Unlock()
	return in.load(inState) == pageRunning && in.load(inWritten) != 0
}

func (in *webIn) Read(dst []float64) int {
	in.mu.Lock()
	defer in.mu.Unlock()
	if in.ctrl.IsUndefined() || len(dst) == 0 {
		return 0
	}
	w := in.load(inWritten)
	behind := w - in.read // wraps correctly in int32
	if behind <= 0 {
		return 0
	}
	if behind > inKeep {
		// Lapped, or about to be: keep the newest frames that are still
		// clear of the writer.
		in.lose(behind - inKeep)
		behind = inKeep
	}
	n := int(min(behind, int32(len(dst))))
	start := int(uint32(in.read) % inCap)
	if cap(in.raw) < n*4 {
		in.raw = make([]byte, n*4)
	}
	raw := in.raw[:n*4]
	// At most two copies: up to the end of the ring, then from its start.
	first := min(n, inCap-start)
	js.CopyBytesToGo(raw[:first*4], in.data.Call("subarray", start*4, (start+first)*4))
	if first < n {
		js.CopyBytesToGo(raw[first*4:], in.data.Call("subarray", 0, (n-first)*4))
	}
	if afterCopy != nil {
		afterCopy()
	}
	// The worklet kept writing during the copy. A frame came out intact only
	// if it was still inSlack frames clear of the writer when the copy ended;
	// drop any older ones rather than return a newer frame in their place.
	skip := 0
	if over := (in.load(inWritten) - inKeep) - in.read; over > 0 {
		skip = int(min(over, int32(n)))
		in.lose(int32(skip))
	}
	n -= skip
	for i := range n {
		dst[i] = float64(math.Float32frombits(binary.LittleEndian.Uint32(raw[(skip+i)*4:])))
	}
	in.read += int32(n)
	return n
}

// lose skips frames the reader can no longer trust, and counts them.
func (in *webIn) lose(frames int32) {
	in.read += frames
	in.atomics.Call("add", in.ctrl, inOverruns, int(frames))
}
