//go:build js && wasm

package audio

import (
	"syscall/js"
	"testing"
)

// fakeWorklet writes the ring the way the page's worklet does: frames, then
// the written counter.
type fakeWorklet struct {
	in      *webIn
	samples js.Value // Float32Array over the ring
	w       int32
}

func newTestInput() (*webIn, *fakeWorklet) {
	g := js.Global()
	data, ctrl := g.Get("SharedArrayBuffer").New(inCap*4), g.Get("SharedArrayBuffer").New(16)
	in := &webIn{started: true, ctrl: g.Get("Int32Array").New(ctrl), data: g.Get("Uint8Array").New(data), atomics: g.Get("Atomics")}
	return in, &fakeWorklet{in: in, samples: g.Get("Float32Array").New(data)}
}

// write appends n frames whose values are their own frame numbers.
func (f *fakeWorklet) write(n int) {
	for range n {
		f.samples.SetIndex(int(uint32(f.w)%inCap), float64(f.w))
		f.w++
	}
	f.in.atomics.Call("store", f.in.ctrl, inWritten, f.w)
}

func (in *webIn) overruns() int { return int(in.load(inOverruns)) }

// inOrder reports whether dst holds consecutive frame numbers from first.
func inOrder(dst []float64, first int) bool {
	for i, v := range dst {
		if int(v) != first+i {
			return false
		}
	}
	return true
}

func TestWebInReadsInOrderAcrossTheWrap(t *testing.T) {
	in, wk := newTestInput()
	dst := make([]float64, inCap)
	wk.write(inKeep)
	if n := in.Read(dst); n != inKeep || !inOrder(dst[:n], 0) {
		t.Fatalf("first read %d", n)
	}
	wk.write(inSlack + 100) // crosses the end of the ring
	if n := in.Read(dst); n != inSlack+100 || !inOrder(dst[:n], inKeep) {
		t.Fatalf("wrapped read %d, starts at %v", n, dst[0])
	}
	if in.overruns() != 0 {
		t.Fatalf("overruns %d, want 0", in.overruns())
	}
}

func TestWebInLappedReaderKeepsTheNewestClearOfTheWriter(t *testing.T) {
	in, wk := newTestInput()
	wk.write(inCap + 500)
	dst := make([]float64, inCap)
	n := in.Read(dst)
	if n != inKeep || !inOrder(dst[:n], inCap+500-inKeep) {
		t.Fatalf("read %d from %v, want the newest %d", n, dst[0], inKeep)
	}
	if in.overruns() != inCap+500-inKeep {
		t.Fatalf("overruns %d, want %d", in.overruns(), inCap+500-inKeep)
	}
}

// The worklet writing during Read's copy must not put newer frames in place
// of older ones: Read drops what may have been overwritten.
func TestWebInDropsFramesOverwrittenDuringTheCopy(t *testing.T) {
	in, wk := newTestInput()
	wk.write(inCap + 500) // lapped: Read starts at the oldest it keeps
	start := inCap + 500 - inKeep
	afterCopy = func() { wk.write(1000) } // overwrites the first 1000 slots copied
	defer func() { afterCopy = nil }()
	dst := make([]float64, inCap)
	n := in.Read(dst)
	if n != inKeep-1000 || !inOrder(dst[:n], start+1000) {
		t.Fatalf("read %d from %v, want %d from %d", n, dst[0], inKeep-1000, start+1000)
	}
	afterCopy = nil
	// The next read picks up exactly where this one stopped.
	if n2 := in.Read(dst); n2 != 1000 || !inOrder(dst[:n2], start+inKeep) {
		t.Fatalf("next read %d from %v", n2, dst[0])
	}
}

func TestWebInFailedPageReportsAndRetries(t *testing.T) {
	in, _ := newTestInput()
	if in.Err() != nil {
		t.Fatal("error before failure")
	}
	in.atomics.Call("store", in.ctrl, inState, pageFailed)
	if in.Err() != errPageFailed {
		t.Fatalf("Err %v, want errPageFailed", in.Err())
	}
	if in.Listening() {
		t.Fatal("listening after failure")
	}
	_ = in.Close()
	if in.Err() != nil || in.Read(make([]float64, 4)) != 0 {
		t.Fatal("closed input still reports or reads")
	}
}
