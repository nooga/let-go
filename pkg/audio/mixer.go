/*
 * Copyright (c) 2026 Matt Parrett
 * SPDX-License-Identifier: MIT
 */

// Package audio is a sound backend for the audio namespace (let-go #255): a
// mixer that implements rt.Audio, and, built with -tags audio_oto, an oto
// device it plays through, bound at the *audio* root when the package is
// imported. Without the tag the package is the mixer alone, which renders
// headlessly for tests and offline mixing.
package audio

import (
	"encoding/binary"
	"fmt"
	"io"
	"math"
	"sync"
	"time"

	"github.com/nooga/let-go/pkg/rt"
)

// edgeFrames is the fade a sound starts and stops with, about 5 ms, so a tone
// or a stop never clicks.
const edgeFrames = 220

// Mixer sums every playing sound into one stream of interleaved stereo signed
// 16-bit little-endian frames at rt.AudioRate, read through Read. It is safe
// for one reader and any number of goroutines calling the rt.Audio methods.
type Mixer struct {
	mu     sync.Mutex
	voices []*voice
	last   rt.AudioHandle
	mix    []float64
}

// NewMixer returns a mixer with nothing playing; Read yields silence.
func NewMixer() *Mixer { return &Mixer{} }

type voice struct {
	h rt.AudioHandle

	// one of: pcm (a sample), tone (left > 0), or src (a stream)
	pcm      []int16
	pos      int
	loopFrom int
	tone     rt.Tone
	phase    float64
	left     int
	src      io.Reader
	sbuf     []byte

	gain, target, step float64
	stopping, done     bool

	// held is set by Pause and cleared by Resume. env is the pause envelope
	// in frames, edgeFrames when fully audible: it counts down while held
	// and up after, and the voice stands still once it reaches 0. It is
	// separate from gain so a pause leaves a Gain fade, or a sound's own
	// end fade, to carry on after it resumes. stopped marks a Stop, which
	// ends a held voice instead of leaving it held forever.
	held, stopped bool
	env           int
	// heldSeq counts Pause and Resume calls, so a stream's source can order
	// the notifications the mixer sends after releasing its lock.
	heldSeq uint64

	// edge is a tone's attack and release length: edgeFrames, or half the
	// tone when it is shorter, so a short tone still rises and falls.
	edge int
}

func (m *Mixer) add(v *voice, gain float64, edge int) rt.AudioHandle {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.last++
	v.h = m.last
	v.target = gain
	v.step = math.Abs(gain) / float64(edge)
	v.env = edgeFrames
	m.voices = append(m.voices, v)
	return v.h
}

// Play starts a sample or a tone. It refuses a sound it cannot render: PCM
// that is not whole stereo frames, a loop frame past the end, or a gain or
// frequency that is not finite, or a tone shorter than one frame.
func (m *Mixer) Play(s rt.Sound) (rt.AudioHandle, error) {
	if err := check(s); err != nil {
		return 0, err
	}
	v := &voice{pcm: s.PCM, loopFrom: s.LoopFrom, edge: edgeFrames}
	if s.Tone.Freq > 0 {
		v.pcm, v.tone = nil, s.Tone
		v.left = toneFrames(s.Tone)
		v.edge = max(1, min(edgeFrames, v.left/2))
	}
	return m.add(v, s.Gain, v.edge), nil
}

func toneFrames(t rt.Tone) int { return int(t.Dur.Seconds() * rt.AudioRate) }

func check(s rt.Sound) error {
	switch {
	case !finite(s.Gain):
		return fmt.Errorf("audio: gain %v is not finite", s.Gain)
	case s.Tone.Freq > 0:
		if math.IsInf(s.Tone.Freq, 1) {
			return fmt.Errorf("audio: tone frequency is not finite")
		}
		// A tone with no frame would fall through to the empty-PCM path.
		if toneFrames(s.Tone) < 1 {
			return fmt.Errorf("audio: a tone of %v is shorter than one frame", s.Tone.Dur)
		}
	case len(s.PCM)%2 != 0:
		return fmt.Errorf("audio: %d PCM samples is not a whole number of stereo frames", len(s.PCM))
	case s.LoopFrom >= len(s.PCM)/2:
		return fmt.Errorf("audio: loop frame %d is past the last frame", s.LoopFrom)
	}
	return nil
}

func finite(x float64) bool { return !math.IsNaN(x) && !math.IsInf(x, 0) }

// Stream mixes src until it errors or the handle is stopped.
func (m *Mixer) Stream(src io.Reader) (rt.AudioHandle, error) {
	return m.add(&voice{src: src}, 1, edgeFrames), nil
}

// Stop fades the sound out over edgeFrames and drops it.
func (m *Mixer) Stop(h rt.AudioHandle) {
	m.mu.Lock()
	v := m.find(h)
	if v != nil {
		v.stopped = true
		v.release(edgeFrames)
	}
	m.mu.Unlock()
	if v != nil {
		notifyEnded(v.src)
	}
}

// Pause fades the sound out over edgeFrames, then holds it where it is: a
// sample keeps its frame, a tone its remaining length, a stream is not read,
// and a Gain fade waits. Pausing a paused sound does nothing.
func (m *Mixer) Pause(h rt.AudioHandle) {
	m.mu.Lock()
	v := m.find(h)
	ok := v != nil && !v.stopped
	var seq uint64
	if ok {
		v.held = true
		v.heldSeq++
		seq = v.heldSeq
	}
	m.mu.Unlock()
	if ok {
		notifyHeld(v.src, true, seq)
	}
}

// Resume fades a paused sound back in over edgeFrames and carries on from
// where it was held. Resuming a sound that isn't paused does nothing.
func (m *Mixer) Resume(h rt.AudioHandle) {
	m.mu.Lock()
	v := m.find(h)
	ok := v != nil && !v.stopped
	var seq uint64
	if ok {
		v.held = false
		v.heldSeq++
		seq = v.heldSeq
	}
	m.mu.Unlock()
	if ok {
		notifyHeld(v.src, false, seq)
	}
}

// Source returns the reader a live stream is mixing, or nil when h isn't
// one. It implements rt.AudioSources, which audio/feed! reaches a stream
// through.
func (m *Mixer) Source(h rt.AudioHandle) io.Reader {
	m.mu.Lock()
	defer m.mu.Unlock()
	if v := m.find(h); v != nil && !v.stopped {
		return v.src
	}
	return nil
}

// notifyHeld and notifyEnded tell a stream's source about its stream, if it
// asks to know (rt.StreamNotify). Callers hold no mixer lock, so a source may
// call back into the mixer.
func notifyHeld(src io.Reader, held bool, seq uint64) {
	if n, ok := src.(rt.StreamNotify); ok {
		n.StreamHeld(held, seq)
	}
}

func notifyEnded(src io.Reader) {
	if n, ok := src.(rt.StreamNotify); ok {
		n.StreamEnded()
	}
}

// release fades the voice to silence over frames and marks it stopping, so a
// Gain call cannot undo the fade. The step is a magnitude because render
// moves gain toward target by it; a negative gain's signed step would move
// away from silence and the voice would never end.
func (v *voice) release(frames int) {
	v.stopping = true
	v.target, v.step = 0, max(math.Abs(v.gain), math.Abs(v.target))/float64(frames)
}

// Gain moves the sound's level to g over fade, or over edgeFrames when fade
// is shorter, so a level change never clicks. A g that is not finite is
// ignored. A fade on a paused sound waits for it to resume.
func (m *Mixer) Gain(h rt.AudioHandle, g float64, fade time.Duration) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if v := m.find(h); v != nil && !v.stopping && finite(g) {
		frames := max(edgeFrames, fade.Seconds()*rt.AudioRate)
		v.target, v.step = g, math.Abs(g-v.gain)/frames
	}
}

// Enabled is false for a bare mixer: nothing hears it.
func (m *Mixer) Enabled() bool { return false }

func (m *Mixer) find(h rt.AudioHandle) *voice {
	for _, v := range m.voices {
		if v.h == h {
			return v
		}
	}
	return nil
}

// Read mixes the next len(p)/4 frames.
func (m *Mixer) Read(p []byte) (int, error) {
	n := len(p) / 4
	if n == 0 {
		return 0, io.ErrShortBuffer
	}
	m.mu.Lock()
	var ended []io.Reader
	defer func() {
		m.mu.Unlock()
		for _, src := range ended {
			notifyEnded(src)
		}
	}()
	if cap(m.mix) < 2*n {
		m.mix = make([]float64, 2*n)
	}
	mix := m.mix[:2*n]
	clear(mix)
	live := m.voices[:0]
	for _, v := range m.voices {
		v.render(mix)
		if !v.done {
			live = append(live, v)
		} else if v.src != nil {
			// The stream's source learns it is done with however it ended,
			// so a writer feeding it doesn't wait on a ring nothing drains.
			ended = append(ended, v.src)
		}
	}
	clear(m.voices[len(live):])
	m.voices = live
	for i, x := range mix {
		binary.LittleEndian.PutUint16(p[2*i:], uint16(int16(max(-32768, min(32767, x)))))
	}
	return 4 * n, nil
}

// render adds the voice's next frames into mix, interleaved stereo.
func (v *voice) render(mix []float64) {
	frames := len(mix) / 2
	if v.held {
		if v.env == 0 {
			// Held silent: a Stop has nothing left to fade.
			v.done = v.stopped
			return
		}
		// Render only to the end of the pause fade, so a stream is not read
		// past the frame it resumes from.
		frames = min(frames, v.env)
	}
	if v.src != nil && cap(v.sbuf) < 4*frames {
		v.sbuf = make([]byte, 4*frames)
	}
	// A short read still carries frames; the voice ends after mixing them.
	ended := false
	if v.src != nil {
		got, err := io.ReadFull(v.src, v.sbuf[:4*frames])
		ended = err != nil
		frames = got / 4
	}
	for i := 0; i < frames; i++ {
		var l, r float64
		switch {
		case v.src != nil:
			l = float64(int16(binary.LittleEndian.Uint16(v.sbuf[4*i:])))
			r = float64(int16(binary.LittleEndian.Uint16(v.sbuf[4*i+2:])))
		case v.left > 0:
			l = 0.5 * 32767 * wave(v.tone.Wave, v.phase)
			r = l
			v.phase += v.tone.Freq / rt.AudioRate
			v.phase -= math.Floor(v.phase)
			v.left--
			if v.left == v.edge {
				v.release(v.edge)
			}
			if v.left == 0 {
				v.done = true
			}
		default:
			if v.pos >= len(v.pcm) {
				if v.loopFrom < 0 {
					v.done = true
					return
				}
				v.pos = 2 * v.loopFrom
			}
			// A one-shot fades over its last edgeFrames, or its second half
			// if shorter, so a sample ending on a loud frame does not click.
			// A loop has no end to fade.
			if rem := (len(v.pcm) - v.pos) / 2; v.loopFrom < 0 && !v.stopping && rem == min(edgeFrames, len(v.pcm)/4) {
				v.release(rem)
			}
			l, r = float64(v.pcm[v.pos]), float64(v.pcm[v.pos+1])
			v.pos += 2
		}
		if v.gain != v.target {
			if v.gain < v.target {
				v.gain = min(v.target, v.gain+v.step)
			} else {
				v.gain = max(v.target, v.gain-v.step)
			}
		}
		g := v.gain
		if v.held {
			v.env--
		} else if v.env < edgeFrames {
			v.env++
		}
		if v.env < edgeFrames {
			g *= float64(v.env) / edgeFrames
		}
		mix[2*i] += l * g
		mix[2*i+1] += r * g
		if v.stopping && v.gain == 0 {
			v.done = true
		}
		if v.done {
			return
		}
	}
	if ended {
		v.done = true
	}
}

func wave(name string, phase float64) float64 {
	switch name {
	case "square":
		if phase < 0.5 {
			return 1
		}
		return -1
	case "saw":
		return 2*phase - 1
	case "triangle":
		return 1 - 4*math.Abs(phase-0.5)
	}
	return math.Sin(2 * math.Pi * phase)
}

var _ rt.Audio = (*Mixer)(nil)
