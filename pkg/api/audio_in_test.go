package api_test

import (
	"testing"

	"github.com/nooga/let-go/pkg/api"
)

// scriptedInput hands out a fixed sequence of frames, the way a recorded
// source would make a guest that reads audio replay identically.
type scriptedInput struct {
	frames   []float64
	listened bool
}

func (s *scriptedInput) Listen() error   { s.listened = true; return nil }
func (s *scriptedInput) Rate() int       { return 48000 }
func (s *scriptedInput) Listening() bool { return s.listened }
func (s *scriptedInput) Read(dst []float64) int {
	n := copy(dst, s.frames)
	s.frames = s.frames[n:]
	return n
}

func TestWithAudioInput(t *testing.T) {
	in := &scriptedInput{frames: []float64{0.5, -0.25, 1, 0.125, -1}}
	lg, err := api.NewLetGo("withaudioin-test", api.WithAudioInput(in))
	if err != nil {
		t.Fatal(err)
	}
	// One form: Run evaluates only the first (#585).
	v, err := lg.Run(`(do (audio/listen)
	                  (let [buf (double-array 3)
	                        n1 (audio/read! buf)
	                        first3 (vec buf)
	                        n2 (audio/read! buf)
	                        n3 (audio/read! buf)]
	                    [n1 first3 n2 (aget buf 0) (aget buf 1) n3
	                     (audio/input-rate) (audio/listening?)]))`)
	if err != nil {
		t.Fatal(err)
	}
	want := `[3 [0.5 -0.25 1.0] 2 0.125 -1.0 0 48000 true]`
	if got := v.String(); got != want {
		t.Errorf("got %s, want %s", got, want)
	}
}

// With no backend bound, input is a silent no-op: nothing arrives, which is
// what a deterministic guest gets by default.
func TestAudioInputUnbound(t *testing.T) {
	lg, err := api.NewLetGo("audioin-unbound-test")
	if err != nil {
		t.Fatal(err)
	}
	v, err := lg.Run(`(do (audio/listen)
	                      [(audio/read! (double-array 4)) (audio/input-rate) (audio/listening?)])`)
	if err != nil {
		t.Fatal(err)
	}
	if got := v.String(); got != `[0 0 false]` {
		t.Errorf("got %s, want [0 0 false]", got)
	}
}
