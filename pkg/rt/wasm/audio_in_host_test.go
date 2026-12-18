/*
 * Copyright (c) 2026 Matt Parrett
 * SPDX-License-Identifier: MIT
 */

package wasm

import (
	"context"
	"os/exec"
	"strings"
	"testing"
	"time"
)

// Drives the page side of audio input (lgAudioIn) in node against a fake
// AudioContext: failures must end in the failed state with the session
// released, and a page source must survive unlisten and listen again.
func TestAudioInputPageReleasesAndReusesItsSource(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not on PATH; cannot run the browser audio host")
	}
	_, section, found := strings.Cut(lgHostCoreJS, "// --- Audio input (")
	if !found {
		t.Fatal("audio input section missing from lg-host-core.js")
	}
	section, _, found = strings.Cut(section, "// --- LetGoHost request/eval")
	if !found {
		t.Fatal("audio input section end missing from lg-host-core.js")
	}

	const driver = `
const listeners = new Set();
globalThis.document = {
  addEventListener(ev, fn) { listeners.add(fn); },
  removeEventListener(ev, fn) { listeners.delete(fn); },
};
globalThis.navigator = {};
let contexts = 0, closes = 0;
class FakeNode {
  constructor() { this.outs = new Set(); }
  connect(n) { this.outs.add(n); return n; }
  disconnect(n) {
    if (arguments.length && n === undefined) throw new Error('disconnect(undefined) cuts everything');
    if (n === undefined) this.outs.clear(); else this.outs.delete(n);
  }
}
let stops = 0;
globalThis.AudioWorkletNode = class extends FakeNode { port = { postMessage: () => { stops++; } }; };
globalThis.window = { AudioContext: class {
  constructor() { contexts++; }
  sampleRate = 48000;
  state = 'running';
  destination = new FakeNode();
  audioWorklet = { addModule: () => Promise.resolve() };
  createGain() { const g = new FakeNode(); g.gain = {}; return g; }
  resume() { return Promise.resolve(); }
  close() { closes++; this.state = 'closed'; return Promise.resolve(); }
}};
const spec = () => ({ cap: 512, data: new SharedArrayBuffer(2048), ctrl: new SharedArrayBuffer(16) });
const state = (sp) => Atomics.load(new Int32Array(sp.ctrl), 2);
const tick = () => new Promise((r) => setImmediate(r));
const check = (ok, what) => { if (!ok) throw new Error(what); };

(async () => {
  // A factory that throws: failed, released, nothing thrown at the caller.
  lgAudioIn.setSource(() => { throw new Error('page bug'); });
  let sp = spec();
  lgAudioIn.open(sp);
  await tick(); await tick();
  check(state(sp) === 3, 'throwing factory: state ' + state(sp));
  check(listeners.size === 0, 'throwing factory left listeners');

  // A page source: fn runs once, and unlisten leaves its own connections.
  let calls = 0, el = null;
  lgAudioIn.setSource((ctx) => {
    calls++;
    el = new FakeNode();
    el.connect(ctx.destination); // the page plays the file too
    return el;
  });
  // The throwing source already made the page's context; later ones reuse it.
  const before = contexts;
  for (let i = 0; i < 2; i++) {
    sp = spec();
    lgAudioIn.open(sp);
    await tick(); await tick();
    check(state(sp) === 1, 'page source listen ' + i + ': state ' + state(sp));
    check(el.outs.size === 2, 'page source not connected to the worklet');
    lgAudioIn.close();
    check(el.outs.size === 1, 'unlisten cut the page source from its speakers');
  }
  check(calls === 1, 'factory called ' + calls + ' times');
  check(stops === 2, 'worklet told to stop ' + stops + ' times, want 2');
  check(contexts === before, 'page source made ' + (contexts - before) + ' new contexts');
  check(closes === 0, 'the page source context was closed');
  check(listeners.size === 0, 'page source left listeners');

  // A new fn keeps the page's context, and the next listen calls it.
  const first = el;
  lgAudioIn.setSource((ctx) => { calls++; return first; });
  sp = spec();
  lgAudioIn.open(sp);
  await tick(); await tick();
  check(state(sp) === 1, 'new fn: state ' + state(sp));
  check(calls === 2 && contexts === before, 'new fn: calls ' + calls + ', contexts ' + (contexts - before));
  lgAudioIn.close();

  // The microphone on a page without mediaDevices (plain http).
  lgAudioIn.setSource(null);
  sp = spec();
  lgAudioIn.open(sp);
  await tick();
  check(state(sp) === 3, 'no mediaDevices: state ' + state(sp));
  check(closes === 1, 'no mediaDevices: context not closed');
  check(listeners.size === 0, 'no mediaDevices left listeners');
})().catch((e) => { console.error(e); process.exit(1); });
`
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, node)
	cmd.Stdin = strings.NewReader("// --- Audio input (" + section + driver)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("node: %v\n%s", err, out)
	}
}
