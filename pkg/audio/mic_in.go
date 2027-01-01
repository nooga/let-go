//go:build audio_oto && !js

/*
 * Copyright (c) 2026 Matt Parrett
 * SPDX-License-Identifier: MIT
 */

package audio

import (
	"sync"

	mic "github.com/mparrett/go-mic"
	"github.com/nooga/let-go/pkg/rt"
)

// The native capture backend, linked by the same audio_oto tag as output:
// go-mic captures without cgo, in shared mode, from the default input device
// at its own rate. go-mic has macOS and Linux backends; elsewhere, Windows
// included, audio/listen throws mic.ErrUnsupported.
type micIn struct {
	mu      sync.Mutex
	started bool
	err     error
	s       *mic.Stream
	scratch []float32
}

func init() { rt.SetAudioInputRoot(&micIn{}) }

// Listen opens the default input device, or does nothing if it is open and
// healthy. After a failure, in Open or in a stream that opened (a lost
// device), it closes what is left and opens again.
func (in *micIn) Listen() error {
	in.mu.Lock()
	defer in.mu.Unlock()
	if in.started && in.err == nil && in.s != nil && in.s.Err() == nil {
		return nil
	}
	if in.s != nil {
		in.s.Close()
	}
	in.started = true
	in.s, in.err = mic.Open(mic.Config{})
	return in.err
}

func (in *micIn) stream() *mic.Stream {
	in.mu.Lock()
	defer in.mu.Unlock()
	return in.s
}

func (in *micIn) Read(dst []float64) int {
	s := in.stream()
	if s == nil {
		return 0
	}
	in.mu.Lock()
	defer in.mu.Unlock()
	if cap(in.scratch) < len(dst) {
		in.scratch = make([]float32, len(dst))
	}
	buf := in.scratch[:len(dst)]
	n := s.Read(buf)
	for i, v := range buf[:n] {
		dst[i] = float64(v)
	}
	return n
}

func (in *micIn) Rate() int {
	if s := in.stream(); s != nil {
		return s.Rate()
	}
	return 0
}

// Err reports why capture isn't running: Open's failure, or go-mic's report
// of one after it opened.
func (in *micIn) Err() error {
	in.mu.Lock()
	defer in.mu.Unlock()
	if in.err != nil {
		return in.err
	}
	if in.s != nil {
		return in.s.Err()
	}
	return nil
}

// Close releases the device; Listen opens it again.
func (in *micIn) Close() error {
	in.mu.Lock()
	defer in.mu.Unlock()
	var err error
	if in.s != nil {
		err = in.s.Close()
	}
	in.s, in.err, in.started = nil, nil, false
	return err
}

// Listening, as in the browser, waits for frames, not only an open stream.
func (in *micIn) Listening() bool {
	s := in.stream()
	return s != nil && s.Frames() > 0
}
