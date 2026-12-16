//go:build !audio_oto

// Separate from audio_in_test.go: under audio_oto the native backend is
// linked into the test binary, so input is bound.

package api_test

import (
	"testing"

	"github.com/nooga/let-go/pkg/api"
)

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
