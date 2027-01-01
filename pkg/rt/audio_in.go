/*
 * Copyright (c) 2026 Matt Parrett
 * SPDX-License-Identifier: MIT
 *
 * Audio input: the capture side of the audio namespace (let-go #255). DRAFT.
 *
 * Output is a sink under #255's determinism quarantine: nothing about
 * playback flows back into the guest. Input is a source, so it can't be: the
 * samples audio/read! returns are guest-visible by design. A deterministic
 * guest therefore leaves *audio-in* unbound (the no-op reads nothing), or an
 * embedder binds a recorded source through api.WithAudioInput.
 *
 * The seam is pull-shaped and never blocks: the host captures into a ring,
 * and the guest reads whatever arrived since its last read, typically once a
 * frame. A reader that falls behind by more than the ring loses the oldest
 * frames, since a live consumer wants recent audio, not every sample.
 *
 * Read delivers mono float frames at the host's capture rate, which Rate
 * reports once capture runs. The rate is not rt.AudioRate: browsers run a
 * microphone at the device's rate, and resampling belongs to the guest, which
 * knows what it analyses.
 */

package rt

import (
	"fmt"

	"github.com/nooga/let-go/pkg/vm"
)

// AudioInput is the host seam for audio/listen and audio/read!.
type AudioInput interface {
	// Listen starts capture if it isn't starting or running; after a
	// failure it tries again. A backend returns an error when this host
	// can't capture at all; with no backend linked (a default build) the
	// no-op returns nil and capture simply never starts. A source that opens later (a permission prompt, a user
	// gesture) is not an error here: Listening turns true once frames flow,
	// or Err reports why they never will.
	Listen() error
	// Read copies up to len(dst) mono frames, oldest first, that arrived
	// since the last Read, and returns how many. It never blocks.
	Read(dst []float64) int
	// Rate is the frame rate of what Read returns, 0 until capture runs.
	Rate() int
	// Listening reports that capture runs and frames are arriving.
	Listening() bool
	// Err reports why capture isn't running, such as a refused microphone;
	// nil while it starts or runs, and after Close.
	Err() error
	// Close stops capture and releases the device. Listen starts again.
	Close() error
}

type nopAudioInput struct{}

func (nopAudioInput) Listen() error      { return nil }
func (nopAudioInput) Read([]float64) int { return 0 }
func (nopAudioInput) Rate() int          { return 0 }
func (nopAudioInput) Listening() bool    { return false }
func (nopAudioInput) Err() error         { return nil }
func (nopAudioInput) Close() error       { return nil }

// SetAudioInputRoot binds in as the process-wide capture backend: the root of
// *audio-in*, which api.WithAudioInput and (binding [*audio-in* ...]) still
// override. A backend package calls it from init.
func SetAudioInputRoot(in AudioInput) {
	if v := LookupCoreVar("*audio-in*"); v != nil {
		v.SetRoot(vm.NewBoxed(in))
	}
}

// audioInputVia resolves the current *audio-in* binding, a no-op when unbound.
func audioInputVia(ec *vm.ExecContext) AudioInput {
	if v := LookupCoreVar("*audio-in*"); v != nil {
		if b, ok := ec.Deref(v).(*vm.Boxed); ok {
			if in, ok := b.Unbox().(AudioInput); ok {
				return in
			}
		}
	}
	return nopAudioInput{}
}

func installAudioInputFns(ns *vm.Namespace) {
	def := func(name string, fn func(AudioInput, []vm.Value) (vm.Value, error)) {
		ns.Def(name, vm.NewCtxNativeFn(name, func(ec *vm.ExecContext, vs []vm.Value) (vm.Value, error) {
			return fn(audioInputVia(ec), vs)
		}))
	}

	// (audio/listen) -> nil. Starts capture; throws if the linked backend cannot capture.
	def("listen", func(in AudioInput, vs []vm.Value) (vm.Value, error) {
		if len(vs) != 0 {
			return vm.NIL, fmt.Errorf("audio/listen expects no args, got %d", len(vs))
		}
		return vm.NIL, in.Listen()
	})

	// (audio/read! buf) -> frames copied into the double-array buf.
	def("read!", func(in AudioInput, vs []vm.Value) (vm.Value, error) {
		if len(vs) != 1 {
			return vm.NIL, fmt.Errorf("audio/read! expects 1 arg (a double-array), got %d", len(vs))
		}
		ta, ok := vs[0].(*vm.TypedArray)
		if !ok || ta.Kind() != vm.ArrayFloat {
			return vm.NIL, fmt.Errorf("audio/read! expects a double-array")
		}
		return vm.Int(in.Read(ta.Unbox().([]float64))), nil
	})

	// (audio/input-rate) -> frames per second of what read! returns, 0 until known.
	def("input-rate", func(in AudioInput, vs []vm.Value) (vm.Value, error) {
		return vm.Int(in.Rate()), nil
	})

	// (audio/unlisten) -> nil. Stops capture and releases the microphone.
	def("unlisten", func(in AudioInput, vs []vm.Value) (vm.Value, error) {
		return vm.NIL, in.Close()
	})

	// (audio/input-error) -> why capture isn't running, as a string, or nil.
	// A program waiting for its first frames tells a refused microphone from
	// a pending prompt with this.
	def("input-error", func(in AudioInput, vs []vm.Value) (vm.Value, error) {
		if err := in.Err(); err != nil {
			return vm.String(err.Error()), nil
		}
		return vm.NIL, nil
	})

	// (audio/listening?) -> whether frames are arriving.
	def("listening?", func(in AudioInput, vs []vm.Value) (vm.Value, error) {
		return vm.Boolean(in.Listening()), nil
	})
}
