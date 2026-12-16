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
// context's sample rate, 0 until it runs; state follows web.go's page states.
const (
	inCap      = 1 << 17 // frames: about 2.7 s at 48 kHz
	inWritten  = 0
	inRate     = 1
	inState    = 2
	inOverruns = 3
)

type webIn struct {
	mu      sync.Mutex
	started bool
	err     error

	ctrl    js.Value // Int32Array over the control block
	data    js.Value // Uint8Array over the sample ring
	atomics js.Value
	read    int32  // frames consumed, in written's numbering
	raw     []byte // scratch for one copy out of the ring
}

func init() { rt.SetAudioInputRoot(&webIn{}) }

func (in *webIn) Listen() error {
	in.mu.Lock()
	defer in.mu.Unlock()
	if in.started {
		return in.err
	}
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
	// The page opens asynchronously (permission prompt, worklet load) and
	// reports failure through the state cell, as output does.
	open.Invoke(map[string]any{"cap": inCap, "data": samples, "ctrl": ctrl})
	return nil
}

func (in *webIn) load(i int) int32 {
	return int32(in.atomics.Call("load", in.ctrl, i).Int())
}

func (in *webIn) Rate() int {
	if !in.ready() {
		return 0
	}
	return int(in.load(inRate))
}

// Listening needs frames, not only a running context: a microphone's context
// runs seconds before its stream delivers (measured in Chromium, 2026-12-16).
func (in *webIn) Listening() bool {
	return in.ready() && in.load(inState) == pageRunning && in.load(inWritten) != 0
}

func (in *webIn) ready() bool {
	in.mu.Lock()
	defer in.mu.Unlock()
	return in.started && in.err == nil
}

func (in *webIn) Read(dst []float64) int {
	if !in.ready() || len(dst) == 0 {
		return 0
	}
	w := in.load(inWritten)
	behind := w - in.read // wraps correctly in int32
	if behind <= 0 {
		return 0
	}
	if behind > inCap {
		// Lapped: the oldest frames are gone. Keep the newest the ring holds.
		in.read = w - inCap
		behind = inCap
		in.atomics.Call("add", in.ctrl, inOverruns, 1)
	}
	n := min(int(behind), len(dst))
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
	for i := range n {
		dst[i] = float64(math.Float32frombits(binary.LittleEndian.Uint32(raw[i*4:])))
	}
	in.read += int32(n)
	return n
}
