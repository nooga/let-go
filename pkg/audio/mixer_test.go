package audio

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"io"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/nooga/let-go/pkg/rt"
)

// read mixes n frames and returns them as interleaved samples.
func read(m *Mixer, n int) []int16 {
	b := make([]byte, 4*n)
	m.Read(b)
	out := make([]int16, 2*n)
	for i := range out {
		out[i] = int16(binary.LittleEndian.Uint16(b[2*i:]))
	}
	return out
}

// constant is a stream source: every sample is v, forever.
type constant int16

func (c constant) Read(p []byte) (int, error) {
	for i := 0; i+1 < len(p); i += 2 {
		binary.LittleEndian.PutUint16(p[i:], uint16(c))
	}
	return len(p) / 2 * 2, nil
}

// A sample with a loop point plays its intro once, then wraps to the loop
// frame with no gap, sample-exact.
func TestSampleLoopsFromItsLoopFrame(t *testing.T) {
	m := NewMixer()
	pcm := make([]int16, 2*(edgeFrames+4))
	for i := range pcm {
		pcm[i] = int16(i / 2) // frame index, both channels
	}
	m.Play(rt.Sound{PCM: pcm, LoopFrom: edgeFrames, Gain: 1})
	read(m, edgeFrames) // past the fade in
	got := read(m, 10)
	want := []int16{220, 221, 222, 223, 220, 221, 222, 223, 220, 221}
	for i, w := range want {
		if got[2*i] != w {
			t.Fatalf("frame %d: got %d, want %d (all: %v)", i, got[2*i], w, left(got))
		}
	}
}

// A one-shot sample ends and leaves the mix.
func TestSampleEndsAndIsDropped(t *testing.T) {
	m := NewMixer()
	m.Play(rt.Sound{PCM: make([]int16, 2*300), LoopFrom: -1, Gain: 1})
	read(m, 400)
	if len(m.voices) != 0 {
		t.Errorf("%d voices still playing after the sample ended", len(m.voices))
	}
}

// A one-shot sample that ends on a loud frame fades to silence instead of
// cutting off: no frame steps far from the one before, and the last is near 0.
func TestSampleFadesAtItsEnd(t *testing.T) {
	m := NewMixer()
	pcm := make([]int16, 2*300)
	for i := range pcm {
		pcm[i] = 10000
	}
	m.Play(rt.Sound{PCM: pcm, LoopFrom: -1, Gain: 1})
	out := left(read(m, 400))
	prev, worst := 0, 0
	for _, x := range out {
		worst = max(worst, abs(int(x)-prev))
		prev = int(x)
	}
	if worst > 100 {
		t.Errorf("the sample stepped the mix by %d in one frame: a click", worst)
	}
	if last := out[299]; last > 100 {
		t.Errorf("the sample's last frame is %d, not near silence", last)
	}
}

// A stream that runs dry partway through a mix plays every frame it returned
// before it leaves the mix.
func TestStreamPlaysItsFinalShortBuffer(t *testing.T) {
	m := NewMixer()
	pcm := make([]byte, 4*300)
	for i := 0; i < len(pcm); i += 2 {
		binary.LittleEndian.PutUint16(pcm[i:], 1000)
	}
	m.Stream(bytes.NewReader(pcm))
	out := left(read(m, 400))
	if out[250] != 1000 || out[299] != 1000 {
		t.Errorf("frames 250 and 299 are %d and %d, want the stream's 1000", out[250], out[299])
	}
	if out[300] != 0 || len(m.voices) != 0 {
		t.Errorf("after the stream ran dry: frame 300 is %d with %d voices, want 0 and none", out[300], len(m.voices))
	}
}

// A stream and a sample mix by sum, and the stream's handle stops it with a
// fade rather than a cut.
func TestStreamMixesWithASampleAndStopsWithAFade(t *testing.T) {
	m := NewMixer()
	h, _ := m.Stream(constant(1000))
	pcm := make([]int16, 2*2000)
	for i := range pcm {
		pcm[i] = 500
	}
	m.Play(rt.Sound{PCM: pcm, LoopFrom: -1, Gain: 1})
	read(m, edgeFrames+1)
	if got := read(m, 1); got[0] != 1500 || got[1] != 1500 {
		t.Fatalf("stream + sample = %v, want 1500 on both channels", got)
	}
	m.Stop(h)
	prev, worst := 1500, 0
	for _, x := range left(read(m, edgeFrames+10)) {
		worst = max(worst, abs(int(x)-prev))
		prev = int(x)
	}
	if prev != 500 {
		t.Errorf("after the stop fade the mix is %d, want the sample's 500", prev)
	}
	if worst > 10 {
		t.Errorf("stopping stepped the mix by %d in one frame: a click", worst)
	}
}

// A tone lasts its duration and ends at silence.
func TestToneLastsItsDuration(t *testing.T) {
	m := NewMixer()
	m.Play(rt.Sound{LoopFrom: -1, Gain: 1, Tone: rt.Tone{Freq: 441, Dur: 50 * time.Millisecond, Wave: "square"}})
	frames := rt.AudioRate / 20
	out := read(m, frames)
	if len(m.voices) != 0 {
		t.Fatalf("the tone is still playing after %d frames", frames)
	}
	if out[2*(frames/2)] == 0 {
		t.Error("the tone is silent in the middle")
	}
	if last := out[2*(frames-1)]; abs(int(last)) > 200 {
		t.Errorf("the tone ends at %d, not near silence", last)
	}
}

// Gain moves to its target over the fade, not at once.
func TestGainFades(t *testing.T) {
	m := NewMixer()
	h, _ := m.Stream(constant(1000))
	read(m, edgeFrames)
	m.Gain(h, 0, 100*time.Millisecond)
	mid := read(m, rt.AudioRate/20)[2*(rt.AudioRate/20-1)]
	if mid < 400 || mid > 600 {
		t.Errorf("halfway through a 100 ms fade the level is %d, want about 500", mid)
	}
}

// A Gain call during a tone's end fade does not undo it: the tone still ends
// at silence instead of cutting off at the new level.
func TestToneEndFadeOutlastsAGain(t *testing.T) {
	m := NewMixer()
	h, _ := m.Play(rt.Sound{LoopFrom: -1, Gain: 1, Tone: rt.Tone{Freq: 441, Dur: 50 * time.Millisecond, Wave: "square"}})
	frames := rt.AudioRate / 20
	read(m, frames-edgeFrames/2) // into the end fade
	m.Gain(h, 1, 0)
	out := read(m, edgeFrames)
	if last := out[2*(edgeFrames/2-1)]; abs(int(last)) > 200 {
		t.Errorf("the tone ends at %d after a Gain in its end fade, not near silence", last)
	}
}

// Play refuses a sound it cannot render rather than panicking in the mix.
func TestPlayRefusesWhatItCannotRender(t *testing.T) {
	m := NewMixer()
	for name, s := range map[string]rt.Sound{
		"odd PCM":           {PCM: make([]int16, 3), LoopFrom: -1, Gain: 1},
		"empty loop":        {LoopFrom: 0, Gain: 1},
		"loop past the end": {PCM: make([]int16, 4), LoopFrom: 2, Gain: 1},
		"NaN gain":          {PCM: make([]int16, 4), LoopFrom: -1, Gain: math.NaN()},
		"infinite gain":     {PCM: make([]int16, 4), LoopFrom: -1, Gain: math.Inf(1)},
		"infinite tone":     {LoopFrom: -1, Gain: 1, Tone: rt.Tone{Freq: math.Inf(1), Dur: time.Second}},
		// LoopFrom 0 is the Go zero value; an empty tone used to reach the
		// looping PCM path and index an empty slice.
		"zero-length tone": {Gain: 1, Tone: rt.Tone{Freq: 440}},
		"negative tone":    {Gain: 1, Tone: rt.Tone{Freq: 440, Dur: -time.Second}},
		"sub-frame tone":   {Gain: 1, Tone: rt.Tone{Freq: 440, Dur: time.Nanosecond}},
	} {
		if _, err := m.Play(s); err == nil {
			t.Errorf("%s: Play accepted it", name)
		}
	}
	if len(m.voices) != 0 {
		t.Errorf("%d refused sounds were added to the mix", len(m.voices))
	}
}

// Gain ignores a level that is not finite, so the mix never turns NaN.
func TestGainIgnoresNaN(t *testing.T) {
	m := NewMixer()
	h, _ := m.Stream(constant(1000))
	read(m, edgeFrames)
	m.Gain(h, math.NaN(), 0)
	if got := read(m, 10)[18]; got != 1000 {
		t.Errorf("after Gain(NaN) the level is %d, want 1000", got)
	}
}

// A negative gain, which Play and Gain accept, still fades to silence on a
// stop and leaves the mix.
func TestStopSilencesANegativeGain(t *testing.T) {
	pcm := make([]int16, 2*100)
	for i := range pcm {
		pcm[i] = 1000
	}
	for name, start := range map[string]func(m *Mixer) rt.AudioHandle{
		"loop": func(m *Mixer) rt.AudioHandle {
			h, _ := m.Play(rt.Sound{PCM: pcm, Gain: -1})
			return h
		},
		"stream faded through zero": func(m *Mixer) rt.AudioHandle {
			h, _ := m.Stream(constant(1000))
			read(m, edgeFrames)
			m.Gain(h, -1, 0)
			return h
		},
	} {
		m := NewMixer()
		h := start(m)
		read(m, 2*edgeFrames)
		m.Stop(h)
		out := left(read(m, edgeFrames+10))
		if last := out[len(out)-1]; last != 0 {
			t.Errorf("%s: after the stop fade the level is %d, want 0", name, last)
		}
		if len(m.voices) != 0 {
			t.Errorf("%s: the stopped voice is still in the mix", name)
		}
	}
}

// A tone too short for a full edgeFrames attack and release fits both into
// its duration, so it is still audible, lasts its length, and ends at silence.
func TestShortTonesFitTheirEnvelope(t *testing.T) {
	for _, n := range []int{100, 219, 220, 221, 224, 440, 441} {
		m := NewMixer()
		tone := rt.Tone{Freq: 441, Dur: framesDur(n), Wave: "square"}
		if got := toneFrames(tone); got != n {
			t.Fatalf("framesDur(%d) is %d frames", n, got)
		}
		m.Play(rt.Sound{LoopFrom: -1, Gain: 1, Tone: tone})
		out := left(read(m, n))
		peak := 0
		for _, x := range out {
			peak = max(peak, abs(int(x)))
		}
		if peak < 16383/2 {
			t.Errorf("%d frames: the tone peaks at %d, want at least half its level", n, peak)
		}
		if last := out[n-1]; abs(int(last)) > 200 {
			t.Errorf("%d frames: the tone ends at %d, not near silence", n, last)
		}
		if len(m.voices) != 0 {
			t.Errorf("%d frames: the tone is still playing after its duration", n)
		}
	}
}

// framesDur is a duration that toneFrames counts as exactly n frames.
func framesDur(n int) time.Duration {
	return time.Duration(math.Ceil(float64(n)*float64(time.Second)/rt.AudioRate)) + 1
}

// left is the left channel of interleaved samples.
func left(s []int16) []int16 {
	out := make([]int16, len(s)/2)
	for i := range out {
		out[i] = s[2*i]
	}
	return out
}

func abs(x int) int {
	if x < 0 {
		return -x
	}
	return x
}

// closeTracker is a stream source that is an io.Closer but not an
// rt.StreamNotify: the mixer must leave closing it to its owner.
type closeTracker struct {
	constant
	closed bool
}

func (c *closeTracker) Close() error { c.closed = true; return nil }

func TestStreamLeavesAPlainCloserOpen(t *testing.T) {
	m := NewMixer()
	src := &closeTracker{constant: 100}
	h, _ := m.Stream(src)
	m.Stop(h)
	for range 4 {
		read(m, edgeFrames)
	}
	if src.closed {
		t.Error("the mixer closed a source that didn't ask for lifecycle calls")
	}
}

// notifier records lifecycle calls, and calls back into the mixer from each
// one, which deadlocks if the mixer notifies while holding its lock.
type notifier struct {
	constant
	m     *Mixer
	calls []string
}

func (n *notifier) StreamHeld(held bool, _ uint64) {
	n.m.Enabled()
	n.m.Source(0)
	n.calls = append(n.calls, map[bool]string{true: "held", false: "resumed"}[held])
}

func (n *notifier) StreamEnded() {
	n.m.Source(0)
	n.calls = append(n.calls, "ended")
}

func TestStreamNotifyOutsideTheLock(t *testing.T) {
	m := NewMixer()
	src := &notifier{constant: 100, m: m}
	h, _ := m.Stream(src)
	done := make(chan struct{})
	go func() {
		m.Pause(h)
		m.Resume(h)
		m.Stop(h)
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("a source calling back into the mixer from a notification deadlocked")
	}
	if got := strings.Join(src.calls, " "); got != "held resumed ended" {
		t.Errorf("calls = %q, want %q", got, "held resumed ended")
	}
}

// A stream that ends by itself (its source hits EOF) is notified once, from
// Read, with the mixer's lock released.
func TestStreamNotifyOnEOF(t *testing.T) {
	m := NewMixer()
	src := &eofNotifier{m: m}
	m.Stream(src)
	done := make(chan struct{})
	go func() {
		for range 4 {
			read(m, 64)
		}
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("notifying from Read deadlocked")
	}
	if src.ended != 1 {
		t.Errorf("StreamEnded called %d times, want 1", src.ended)
	}
}

type eofNotifier struct {
	m     *Mixer
	ended int
}

func (e *eofNotifier) Read([]byte) (int, error) { return 0, io.EOF }
func (e *eofNotifier) StreamHeld(bool, uint64)  {}
func (e *eofNotifier) StreamEnded()             { e.m.Source(0); e.ended++ }

// seqRecorder records the seq of each StreamHeld call.
type seqRecorder struct {
	constant
	seqs []uint64
}

func (s *seqRecorder) StreamHeld(_ bool, seq uint64) { s.seqs = append(s.seqs, seq) }
func (s *seqRecorder) StreamEnded()                  {}

// Pause and Resume number their notifications in the order they changed the
// voice, which is what lets a source drop one that arrives late.
func TestStreamHeldSeqFollowsCallOrder(t *testing.T) {
	m := NewMixer()
	src := &seqRecorder{constant: 100}
	h, _ := m.Stream(src)
	m.Pause(h)
	m.Resume(h)
	m.Pause(h)
	if got := fmt.Sprint(src.seqs); got != "[1 2 3]" {
		t.Errorf("seqs = %s, want [1 2 3]", got)
	}
}
