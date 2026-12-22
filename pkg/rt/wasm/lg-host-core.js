// --- Cross-origin isolation: prefer server headers, fall back to SW ---
// When the dev/host server sends the COI headers itself (dev/serve.json
// does this), crossOriginIsolated is already true and we don't need the
// SW. Any leftover SW from a prior visit (e.g. earlier GitHub Pages load)
// would intercept future fetches with stale content — unregister it now
// so the headers path stays clean.
if (crossOriginIsolated && 'serviceWorker' in navigator) {
  navigator.serviceWorker.getRegistrations().then(rs => rs.forEach(r => r.unregister())).catch(()=>{});
}
// No isolation? Register the SW shim — but only once per tab. Without a
// loop guard, a SW that fails to provide isolation (Safari rejects
// credentialless, or activation races a tab close) reloads forever.
if (!crossOriginIsolated && window.isSecureContext && 'serviceWorker' in navigator
    && !sessionStorage.getItem('_lgCoiTried')) {
  sessionStorage.setItem('_lgCoiTried', '1');
  navigator.serviceWorker.register('coi-serviceworker.js').then(() => location.reload()).catch(()=>{});
}

// --- wasm_exec.js + WASM payload ---
// WASM_MODE is 'inline' (gzip-base64 baked into this page, decoded in JS) or
// 'external' (a separate main.wasm fetched + stream-compiled). Both load paths
// ship below; the build picks one via -w-wasm.
const WASM_EXEC_JS = __WASM_EXEC_JS__;
const WASM_MODE = __WASM_MODE__;
const WASM_GZ_B64 = __WASM_GZ_B64__; // inline payload; "" in external mode
const HOST_EVAL = __LG_HOST_EVAL__;  // built with -w-host-eval? gates LetGoHost.eval
// External mode resolves the payload to an absolute URL so the Blob-URL worker
// (whose relative base is the blob, not the page) can fetch it. A client can
// override this to point at its own CDN.
const WASM_URL = WASM_MODE === 'external' ? new URL('main.wasm', location.href).href : null;

// --- Decompress gzipped base64 WASM (inline mode) ---
async function decompressWasm(b64) {
  const compressed = Uint8Array.from(atob(b64), c => c.charCodeAt(0));
  const ds = new DecompressionStream('gzip');
  const w = ds.writable.getWriter();
  w.write(compressed); w.close();
  const r = ds.readable.getReader();
  const chunks = [];
  while (true) { const {done,value} = await r.read(); if(done) break; chunks.push(value); }
  let total = 0; for(const c of chunks) total += c.length;
  const out = new Uint8Array(total);
  let off = 0; for(const c of chunks) { out.set(c, off); off += c.length; }
  return out;
}

// --- window.LetGoHost — public host API ---
// Single object on window. This is the whole contract between the runtime
// glue (this file) and a shell — the default xterm shell that ships with
// `lg -w`, or a client's own under `-w-shell none`. Surface:
//   onReady(cb)       cb(mode) once glue is wired and the boot mode
//                     ('worker' | 'main') is known, before the VM runs.
//                     A shell opens its UI and binds output/input here.
//   onOutput(cb)      register sink for VM stdout; cb(string)
//   onEmit(cb)        register sink for js/emit events; cb(name, parsedData)
//   sendInput(str)    inject UTF-8 keystrokes/bytes toward the VM
//   setSize(c, r)     advertise a new terminal size to the VM
//   eval(code)        -w-host-eval bundles only: run code in the loaded image,
//                     -> Promise<string> (stringified value or error). Direct
//                     call on the main thread, worker round-trip when isolated.
//
// wake() is intentionally NOT in this slice. Unblocking a parked read-key
// without sending real input requires a SAB-level protocol change (a
// wake-epoch cell or tri-state ready flag) so the Go-side read-key can
// distinguish a real keystroke from an unblock. That lands in its own
// PR with a concrete contract.
//
// The internal _lg* globals (_lgKey, _lgSetSize, _lgFlush, _lgEmit) remain
// as compatibility hooks and are also the implementation backing for the
// LetGoHost methods. Callers using either shape keep working.
window.LetGoHost = (function() {
  // Output emitted before a shell registers onOutput is buffered and
  // replayed on the first onOutput, not dropped to console. The boot path
  // runs synchronously to its first await, so in main-thread mode the
  // "interactive input unavailable" notice is written before the default
  // shell (concatenated after core) registers its sink; without the buffer
  // that text would leak to console instead of the terminal. Buffering also
  // covers a client shell that binds onOutput late (e.g. after an async CDN
  // load) under -w-shell none.
  let outputSink = null;
  const outputBuffer = [];
  let emitSink = (name, data) => {
    try {
      window.dispatchEvent(new CustomEvent(name, { detail: data }));
    } catch (err) { console.error('lg emit:', err); }
  };
  // Surface sink — backs onSurface, fed by the binary _lgSurface channel. The
  // payload is a raw RGBA ArrayBuffer + size; a shell blits it (putImageData).
  let surfaceSink = null;
  let readyCb = null;
  let readyMode = null; // set if _ready fires before onReady registers
  return {
    onReady(cb) {
      readyCb = cb;
      if (readyMode !== null) cb(readyMode); // late registration still fires
    },
    onOutput(cb) {
      outputSink = cb;
      if (outputBuffer.length) { for (const s of outputBuffer.splice(0)) cb(s); }
    },
    onEmit(cb) { emitSink = cb; },
    // Wiring a sink flips surface/available? true for the guest. _lgSurfaceNotify
    // is defined per mode below (main thread sets the flag directly; worker mode
    // relays it to the worker's globalThis, where the Go binding reads it).
    onSurface(cb) { surfaceSink = cb; if (globalThis._lgSurfaceNotify) globalThis._lgSurfaceNotify(!!cb); },
    sendInput(s) { return window._lgKey ? window._lgKey(s) : false; },
    setSize(c, r) { return window._lgSetSize ? window._lgSetSize(c, r) : undefined; },
    // Audio input source (DRAFT, -w-audio): fn(ctx) returns an AudioNode, or a
    // Promise of one, built in the capture context ctx; audio/listen then
    // hears that node instead of the microphone. A page playing a file uses
    // it: ctx.createMediaElementSource(el), connected to ctx.destination too
    // so the file is heard. Call it before the program's audio/listen. fn
    // runs once, at the first listen (again only if it failed); ctx lives
    // for the page, and unlisten leaves the page's own connections playing.
    // Calling it again with a new fn keeps ctx: reuse a node made earlier
    // for an element, since an element takes only one MediaElementSource.
    setAudioInput(fn) { lgAudioIn.setSource(fn); },
    // Internal — invoked by the runtime/relay code below.
    _output(s) { if (outputSink) outputSink(s); else outputBuffer.push(s); },
    _emit(name, data) { emitSink(name, data); },
    _surface(buf, w, h) { if (surfaceSink) surfaceSink(buf, w, h); },
    _ready(mode) { readyMode = mode; if (readyCb) readyCb(mode); },
  };
})();

// --- Audio (the page side of pkg/audio's browser backend, -w-audio) ---
// The Go side renders into a ring and calls _lgAudioOpen(spec); this opens
// the AudioContext and the worklet that plays the ring. spec is
// {sampleRate, cap} plus, where SharedArrayBuffer is available, {data, ctrl}:
// the ring itself (cap stereo float32 frames) and an Int32Array buffer of
// [write, read, underruns, page state]. Without them the ring lives in the
// worklet, slices arrive through handle.push(Float32Array), and the worklet
// reports what it has played in handle.played. Layout MUST stay in sync with
// pkg/audio/web.go. A bundle built without -w-audio never calls this.
const LG_AUDIO_WORKLET = `
class LgAudioShared extends AudioWorkletProcessor {
  constructor(o) { super(); this.cap = o.processorOptions.cap; this.buf = new Float32Array(o.processorOptions.data);
    this.c = new Int32Array(o.processorOptions.ctrl); this.started = false; }
  process(_, outs) { const L = outs[0][0], R = outs[0][1], c = this.c, cap = this.cap;
    const w = Atomics.load(c, 0); let r = c[1], avail = (w - r + cap) % cap, short = false;
    for (let i = 0; i < L.length; i++) {
      if (avail > 0) { L[i] = this.buf[r * 2]; R[i] = this.buf[r * 2 + 1]; r = (r + 1) % cap; avail--; this.started = true; }
      else { L[i] = 0; R[i] = 0; short = true; } }
    Atomics.store(c, 1, r);
    if (short && this.started) Atomics.add(c, 2, 1);
    return true; } }
registerProcessor('lg-audio-shared', LgAudioShared);
// The message ring never allocates while playing: it is sized once, and a
// slice that would overflow it is dropped and counted (the pump counts slices
// in flight, so this is a guard, not a path).
class LgAudioRing extends AudioWorkletProcessor {
  constructor(o) { super(); this.cap = o.processorOptions.cap; this.buf = new Float32Array(this.cap * 2);
    this.w = 0; this.r = 0; this.fill = 0; this.played = 0; this.under = 0; this.over = 0; this.n = 0;
    this.port.onmessage = (e) => { const d = e.data, f = d.length / 2;
      if (this.fill + f > this.cap) { this.over++; return; }
      for (let i = 0; i < f; i++) { this.buf[this.w * 2] = d[i * 2]; this.buf[this.w * 2 + 1] = d[i * 2 + 1]; this.w = (this.w + 1) % this.cap; }
      this.fill += f; }; }
  process(_, outs) { const L = outs[0][0], R = outs[0][1]; let short = false;
    for (let i = 0; i < L.length; i++) {
      if (this.fill > 0) { L[i] = this.buf[this.r * 2]; R[i] = this.buf[this.r * 2 + 1]; this.r = (this.r + 1) % this.cap; this.fill--; this.played++; }
      else { L[i] = 0; R[i] = 0; short = true; } }
    if (short && this.played > 0) this.under++;
    if (++this.n % 4 === 0) this.port.postMessage([this.played, this.under, this.over]);
    return true; } }
registerProcessor('lg-audio-ring', LgAudioRing);
`;
const lgAudio = (() => {
  const all = new Set(); // every open AudioContext, for the gesture unlock
  let moduleURL = null;
  // Browsers start audio only from a user gesture. resume() alone is not
  // reliable on iOS Safari for a context created before the gesture; starting
  // a one-frame silent source inside the same gesture is the long-standing
  // unlock. The listeners stay, so a context the OS suspends later (iOS does
  // on interruptions) resumes on the next tap.
  const unlock = () => {
    for (const ctx of all) {
      if (ctx.state === 'running') continue;
      ctx.resume();
      const s = ctx.createBufferSource();
      s.buffer = ctx.createBuffer(1, 1, ctx.sampleRate);
      s.connect(ctx.destination);
      s.start(0);
    }
  };
  let listening = false;
  return {
    open(spec) {
      // The page's state goes back to the pump, which fills the ring only
      // while it plays: 0 opening, 1 running, 2 stopped (suspended), 3 failed.
      // Shared: ctrl[3]. Messages: handle.state. Constants in pkg/audio/web.go.
      const shared = !!spec.data;
      const c32 = shared ? new Int32Array(spec.ctrl) : null;
      const handle = { played: 0, underruns: 0, state: 0, push() {} };
      const setState = (v) => { handle.state = v; if (c32) Atomics.store(c32, 3, v); };
      const AC = window.AudioContext || window.webkitAudioContext;
      if (!AC) { setState(3); return null; }
      // A browser may refuse the rate. Failing here, rather than throwing, is
      // what both callers handle: the page path returns null to Go, and a
      // worker's pump reads the state.
      let ctx;
      try { ctx = new AC({ sampleRate: spec.sampleRate }); }
      catch (err) { console.error('lg audio:', err); setState(3); return null; }
      if (!ctx.audioWorklet) { ctx.close(); setState(3); return null; } // Safari: secure contexts only
      all.add(ctx);
      if (!listening) {
        listening = true;
        for (const ev of ['touchend', 'mouseup', 'keyup', 'click']) document.addEventListener(ev, unlock, true);
      }
      let node = null;
      const pending = [];
      handle.push = (a) => { if (node) node.port.postMessage(a, [a.buffer]); else pending.push(a); };
      // Running only once the worklet is connected: a context that autoplays
      // before addModule resolves has nothing reading the ring yet.
      const report = () => setState(node && ctx.state === 'running' ? 1 : 2);
      ctx.onstatechange = report;
      moduleURL ??= URL.createObjectURL(new Blob([LG_AUDIO_WORKLET], { type: 'application/javascript' }));
      ctx.audioWorklet.addModule(moduleURL).then(() => {
        node = new AudioWorkletNode(ctx, shared ? 'lg-audio-shared' : 'lg-audio-ring', {
          outputChannelCount: [2],
          processorOptions: shared ? { cap: spec.cap, data: spec.data, ctrl: spec.ctrl } : { cap: spec.cap },
        });
        if (!shared) {
          node.port.onmessage = (e) => { handle.played = e.data[0]; handle.underruns = e.data[1]; };
          for (const a of pending.splice(0)) node.port.postMessage(a, [a.buffer]);
        }
        node.connect(ctx.destination);
        report();
        ctx.resume(); // succeeds outright where autoplay is allowed
      }).catch((err) => {
        // A blocked blob: module (a strict CSP) lands here; tell the pump so
        // audio/enabled? stops claiming sound.
        console.error('lg audio:', err);
        all.delete(ctx);
        // Closing fires statechange. Keep that event from replacing failure.
        ctx.onstatechange = null;
        setState(3);
        ctx.close();
      });
      return handle;
    },
  };
})();

// --- Audio input (DRAFT; the page side of pkg/audio/web_in.go, -w-audio) ---
// The Go side allocates a shared ring and calls _lgAudioInOpen(spec), and
// _lgAudioInClose() to release the microphone. open opens a capture context, connects a source to a worklet that writes the
// ring, and reports through ctrl. spec is {cap, data, ctrl}: data holds cap
// mono float32 frames; ctrl is an Int32Array buffer of [written, rate, state,
// overruns]. Layout MUST stay in sync with pkg/audio/web_in.go.
const LG_AUDIO_IN_WORKLET = `
class LgAudioIn extends AudioWorkletProcessor {
  constructor(o) { super(); this.cap = o.processorOptions.cap; this.buf = new Float32Array(o.processorOptions.data);
    this.c = new Int32Array(o.processorOptions.ctrl);
    // A page source's context outlives the session, so release says stop:
    // returning false lets the processor, and the ring it holds, be freed.
    this.port.onmessage = () => { this.done = true; }; }
  process(ins) { if (this.done) return false;
    const chs = ins[0]; if (!chs || chs.length === 0) return true;
    const n = chs[0].length, k = chs.length, cap = this.cap; let w = Atomics.load(this.c, 0);
    for (let i = 0; i < n; i++) { let v = 0; for (let j = 0; j < k; j++) v += chs[j][i];
      this.buf[(w >>> 0) % cap] = v / k; w = (w + 1) | 0; }
    Atomics.store(this.c, 0, w);
    return true; } }
registerProcessor('lg-audio-in', LgAudioIn);
`;
const lgAudioIn = (() => {
  let factory = null;
  // A page source lives as long as the page, not a session: the node fn
  // builds belongs to the context fn was given, and a media element takes
  // createMediaElementSource only once. So fn runs once, in a context that
  // outlives every session, and later listens reuse its node.
  // {ctx, mod, src} once a listen has used fn.
  let page = null;
  let moduleURL = null;
  let session = null; // the one capture running or starting
  const UNLOCK_EVENTS = ['touchend', 'mouseup', 'keyup', 'click'];
  // Releases what a session acquired, whichever step it reached. Microphone
  // tracks and the microphone's context are ours to stop and close. A page
  // source's node and context are the page's: only our branch comes off, so
  // whatever else the page connected it to (its speakers) keeps playing.
  const release = (s) => {
    if (s.closed) return;
    s.closed = true;
    for (const ev of UNLOCK_EVENTS) document.removeEventListener(ev, s.unlock, true);
    s.ctx.onstatechange = null;
    if (s.stream) for (const t of s.stream.getTracks()) t.stop();
    // disconnect(undefined) would cut every connection, so only with a node.
    if (s.node) { try { s.page ? s.src?.disconnect(s.node) : s.src?.disconnect(); } catch {} }
    try { s.node?.port.postMessage('stop'); } catch {}
    try { s.node?.disconnect(); } catch {}
    try { s.mute?.disconnect(); } catch {}
    if (!s.page) s.ctx.close().catch(() => {});
    if (session === s) session = null;
  };
  const close = () => { if (session) release(session); };
  const open = (spec) => {
    close(); // one capture at a time; a new Listen replaces the old one
    // 0 opening, 1 running, 2 stopped (suspended), 3 failed: pkg/audio/web.go.
    const c32 = new Int32Array(spec.ctrl);
    const setState = (v) => Atomics.store(c32, 2, v);
    let s = null;
    // Every failure, thrown here or rejected later, ends here: the guest sees
    // it through audio/input-error, and audio/listen tries again. A refused
    // microphone lands here too.
    const fail = (err) => {
      if (s?.closed) return;
      console.error('lg audio input:', err);
      setState(3);
      if (s) release(s);
    };
    try {
      const AC = window.AudioContext || window.webkitAudioContext;
      if (!AC) throw new Error('no AudioContext in this browser');
      // The device's own rate, not the output's 44.1 kHz: some browsers
      // refuse to connect a MediaStream source to a context at another rate.
      // The guest reads the rate and resamples if it cares.
      if (factory) page ??= { ctx: new AC(), mod: null, src: null };
      const ctx = factory ? page.ctx : new AC();
      const resume = () => { if (ctx.state !== 'running') ctx.resume().catch(() => {}); };
      s = session = { ctx, page: !!factory, stream: null, src: null, node: null, mute: null,
                      closed: false, unlock: resume };
      if (!ctx.audioWorklet) throw new Error('no AudioWorklet in this browser');
      Atomics.store(c32, 1, ctx.sampleRate);
      for (const ev of UNLOCK_EVENTS) document.addEventListener(ev, s.unlock, true);
      moduleURL ??= URL.createObjectURL(new Blob([LG_AUDIO_IN_WORKLET], { type: 'application/javascript' }));
      let mod, source;
      if (factory) {
        // Kept only once they succeed, so a listen after a failure calls fn
        // (or loads the worklet) again.
        const keep = (k, p) => { p.catch(() => { if (page?.[k] === p) page[k] = null; }); return p; };
        mod = page.mod ?? (page.mod = keep('mod', ctx.audioWorklet.addModule(moduleURL)));
        source = page.src ?? (page.src = keep('src', new Promise((r) => r(factory(ctx)))));
      } else {
        // Missing outside a secure context (plain http).
        if (!navigator.mediaDevices?.getUserMedia) throw new Error('no navigator.mediaDevices (is the page served over https?)');
        mod = ctx.audioWorklet.addModule(moduleURL);
        // No processing: echo cancellation and gain control flatten the
        // music a visualizer wants to hear.
        source = navigator.mediaDevices.getUserMedia({ audio: { echoCancellation: false, noiseSuppression: false, autoGainControl: false } })
          .then((stream) => {
            s.stream = stream;
            // Closed while the prompt was up: the tracks arrive after release.
            if (s.closed) { for (const t of stream.getTracks()) t.stop(); throw new Error('closed'); }
            // A track ends when the user revokes the permission or the
            // device goes away. The context keeps running on silence, so
            // without this the guest would see capture as running and a new
            // listen would not reopen. stop() in release does not fire it.
            for (const t of stream.getTracks()) {
              t.addEventListener('ended', () => fail(new Error('microphone track ended')));
            }
            return ctx.createMediaStreamSource(stream);
          });
      }
      Promise.all([mod, source]).then(([, src]) => {
        if (s.closed) return;
        s.src = src;
        s.node = new AudioWorkletNode(ctx, 'lg-audio-in', {
          numberOfInputs: 1, numberOfOutputs: 1, outputChannelCount: [1],
          processorOptions: { cap: spec.cap, data: spec.data, ctrl: spec.ctrl },
        });
        src.connect(s.node);
        // A worklet nothing pulls may never run; route it to the speakers
        // through silence so the graph keeps it live.
        s.mute = ctx.createGain();
        s.mute.gain.value = 0;
        s.node.connect(s.mute).connect(ctx.destination);
        const report = () => setState(ctx.state === 'running' ? 1 : 2);
        ctx.onstatechange = report;
        report();
        resume();
      }).catch(fail);
    } catch (err) {
      fail(err);
    }
  };
  // A new fn keeps the page's context: a media element bound to a source in
  // it can't be bound again in another, so a new fn for the same element
  // must hand back that element's node. The next listen calls the new fn.
  return { setSource(fn) { if (fn !== factory) { factory = fn; if (page) page.src = null; } }, open, close };
})();

// --- LetGoHost request/eval plumbing (-w-host-eval bundles only) ---
// runtimeReady resolves once the wasm runtime has installed its _lgEval/_lgRequest
// hooks and called _lgRuntimeReady (wired per boot mode below). requestImpl is
// installed by whichever boot mode runs: a direct _lgRequest call on the main
// thread, or a worker round-trip when cross-origin isolated. The vars stay
// declared in every bundle (the boot relays below reference them), but the public
// request/eval APIs are exposed only when the bundle was built with -w-host-eval:
// a default bundle never calls _lgRuntimeReady, so installed APIs would await a
// ready signal that never comes (hang) and would lie to feature detection.
let runtimeReadyResolve;
const runtimeReady = new Promise((r) => { runtimeReadyResolve = r; });
let requestImpl = null;
let requestSeq = 0;
const requestPending = new Map();
// Worker-path safety net: a worker crash or dropped message means the
// 'request-result' reply never arrives, so without this the pending entry leaks
// and the caller's Promise hangs forever. The timer rejects + removes the entry
// so the leak is bounded and the caller sees a failure. A late reply arriving
// after the timeout is harmless — its id is already gone from requestPending and
// the result is dropped. Generous by design: the worker runs host requests
// synchronously today, so this guards lost responses, not slow-but-valid work.
const REQUEST_TIMEOUT_MS = 30000;
if (HOST_EVAL) {
  window.LetGoHost.request = function(req, onFrame) {
    return runtimeReady.then(() => requestImpl(req || {}, onFrame));
  };
  window.LetGoHost.eval = function(code) {
    let lastValue = null;
    let lastError = null;
    return window.LetGoHost.request({ op: 'eval', session: 'default', code }, (frame) => {
      if (!frame || typeof frame !== 'object') return;
      if (frame.kind === 'out' && typeof frame.text === 'string') {
        window.LetGoHost._output(frame.text);
      }
      if (frame.kind === 'value' && typeof frame.value === 'string') {
        lastValue = frame.value;
      }
      if (frame.kind === 'err' && typeof frame.text === 'string') {
        lastError = frame.text;
      }
    }).then((resp) => {
      const frames = resp && Array.isArray(resp.frames) ? resp.frames : [];
      const failed = frames.some((frame) => frame && frame.kind === 'status' && Array.isArray(frame.status) && frame.status.includes('error'));
      if (failed || lastError !== null) {
        throw new Error(lastError || 'request failed');
      }
      return lastValue === null ? 'nil' : lastValue;
    });
  };
}

// Boot status text. May be absent when a client ships its own HTML without
// a #status element, so every use is guarded.
const status = document.getElementById('status');
function setStatus(t) { if (status) status.textContent = t; }

// --- Worker mode (interactive, needs cross-origin isolation) ---
async function startWorkerMode() {
  // SPSC ring buffer between this main thread (producer) and the worker
  // (consumer). Layout MUST stay in sync with pkg/rt/term_wasm.go — the consts
  // below mirror the Go consts. The producer never blocks the main thread:
  // when the ring is full, _lgKey returns false and the caller decides (held-
  // repeat callers ignore the return; 8 slots is plenty for human/auto-repeat
  // input rates). Replaces the old single-slot busy-wait that spun the main
  // thread for the worker's whole per-key turn cost under hold-to-repeat.
  //
  // Int32 view: [0] readIdx, [1] writeIdx, [6] cols, [7] rows.
  // Uint8 view: bytes 64..71 slot lengths, bytes 72..199 slot keys (8×16).
  const CAPACITY = 8, MAX_KEY_LEN = 16, LEN_OFFSET = 64, KEY_OFFSET = 72, READ_IDX = 0, WRITE_IDX = 1;
  const sab = new SharedArrayBuffer(256);
  const keyInt32 = new Int32Array(sab);
  const keyUint8 = new Uint8Array(sab);

  // Input is unsafe until the worker has been told to start (init posted):
  // before that there is no consumer, so pre-start keys would sit in the ring
  // and be replayed as stale input once the VM boots. Drop them. (Kept from the
  // single-slot era; with the ring there's no main-thread lock to avoid, but
  // dropping pre-boot keystrokes is still the correct behavior.)
  let workerReady = false;

  // Public input hook — backs LetGoHost.sendInput. Writes UTF-8 bytes to the
  // next ring slot and advances writeIdx; never blocks. Returns true if
  // accepted, false if dropped (worker not started, input >16 bytes, or ring
  // full). Single producer (only this context writes), so no CAS needed; the
  // slot write happens-before the writeIdx publish because Atomics.store is
  // sequentially consistent, so the worker never sees an advanced writeIdx
  // over an unwritten slot.
  window._lgKey = function(data) {
    if (!workerReady) return false;
    const bytes = new TextEncoder().encode(data);
    if (bytes.length === 0 || bytes.length > MAX_KEY_LEN) return false;
    const w = Atomics.load(keyInt32, WRITE_IDX);
    const r = Atomics.load(keyInt32, READ_IDX);
    if (w - r >= CAPACITY) return false;            // ring full → drop
    const slot = w % CAPACITY;
    keyUint8[LEN_OFFSET + slot] = bytes.length;
    keyUint8.set(bytes, KEY_OFFSET + slot * MAX_KEY_LEN);
    Atomics.store(keyInt32, WRITE_IDX, w + 1);       // publish
    Atomics.notify(keyInt32, WRITE_IDX, 1);          // wake the consumer
    return true;
  };

  // Public size hook — backs LetGoHost.setSize.
  window._lgSetSize = function(cols, rows) {
    Atomics.store(keyInt32, 6, cols);
    Atomics.store(keyInt32, 7, rows);
  };

  // Glue is wired (_lgKey / _lgSetSize installed). The shell opens its UI,
  // binds output via onOutput, and pushes input/size via sendInput/setSize.
  window.LetGoHost._ready('worker');

  // Build worker code: fs shim + wasm_exec.js + bootstrap
  const workerCode = `
    const decoder = new TextDecoder('utf-8');
    const enosys = () => { const e = new Error("not implemented"); e.code = "ENOSYS"; return e; };
    globalThis.fs = {
      constants: { O_WRONLY:-1, O_RDWR:-1, O_CREAT:-1, O_TRUNC:-1, O_APPEND:-1, O_EXCL:-1, O_DIRECTORY:-1 },
      // App output now flows through _lgOutput (the Go-side HostWriter), not
      // fd 1/2 interception. This only catches Go-runtime direct writes
      // (e.g. panics) — surface those on the worker console.
      writeSync(fd, buf) {
        if (fd === 1 || fd === 2) { console.log(decoder.decode(buf)); return buf.length; }
        return 0;
      },
      write(fd, buf, offset, length, position, callback) {
        if (offset !== 0 || length !== buf.length || position !== null) { callback(enosys()); return; }
        callback(null, this.writeSync(fd, buf));
      },
      chmod(p,m,cb){cb(null);}, chown(p,u,g,cb){cb(null);}, close(fd,cb){cb(null);},
      fchmod(fd,m,cb){cb(null);}, fchown(fd,u,g,cb){cb(null);},
      fstat(fd,cb){cb(null,{isDirectory(){return false;},isFile(){return true;}});},
      fsync(fd,cb){cb(null);}, ftruncate(fd,l,cb){cb(null);},
      lchown(p,u,g,cb){cb(null);}, link(p,l,cb){cb(null);}, lstat(p,cb){cb(null);},
      mkdir(p,m,cb){cb(null);}, open(p,f,m,cb){cb(enosys());},
      read(fd,buf,off,len,pos,cb){cb(null,0);},
      readdir(p,cb){cb(null,[]);}, readlink(p,cb){cb(null,"");},
      rename(o,n,cb){cb(null);}, rmdir(p,cb){cb(null);},
      stat(p,cb){cb(null,{isDirectory(){return false;},isFile(){return true;}});},
      symlink(p,l,cb){cb(null);}, truncate(p,l,cb){cb(null);},
      unlink(p,cb){cb(null);}, utimes(p,a,m,cb){cb(null);},
    };
    // Worker side of the output bridge — the Go HostWriter calls _lgOutput;
    // relay each chunk to the main thread, which feeds LetGoHost._output.
    globalThis._lgOutput = function(s) {
      postMessage({t:'out', d:s});
    };
    globalThis._lgFlush = function() {};
    // Worker side of the js/emit bridge — forward to main thread, which
    // dispatches into LetGoHost (workers have no DOM, no LetGoHost).
    globalThis._lgEmit = function(name, dataJson) {
      postMessage({t:'emit', name, data: dataJson});
    };
    // Worker side of the surface bridge — the Go binding hands us a Uint8Array of
    // RGBA; transfer its ArrayBuffer to the main thread (the [arr.buffer] transfer
    // list) so the pixels move without a second copy. The main thread blits it.
    globalThis._lgSurface = function(arr, w, h) {
      try { postMessage({t:'surface', w, h, d: arr.buffer}, [arr.buffer]); }
      catch (err) { console.error('lg surface:', err); }
    };
    // Worker side of the audio bridge: a worker has no AudioContext, so the
    // shared ring goes to the page, which plays it (lgAudio.open). The worker
    // keeps rendering into it.
    globalThis._lgAudioOpen = function(spec) {
      postMessage({t:'audio-open', spec});
      return {};
    };
    // Audio input (DRAFT): capture happens on the page; the ring is shared.
    globalThis._lgAudioInOpen = function(spec) {
      postMessage({t:'audio-in-open', spec});
    };
    globalThis._lgAudioInClose = function() {
      postMessage({t:'audio-in-close'});
    };
    // Host-eval (worker): the runtime sets globalThis._lgEval, then calls this to
    // announce readiness; relay to the main thread so it can resolve the gate.
    globalThis._lgRuntimeReady = function() {
      postMessage({t:'host-eval-ready'});
    };
    onmessage = async (e) => {
      // Surface readiness relay: the main thread tells the worker when the shell
      // wires (or drops) an onSurface sink, so HostSurface.Available() in the
      // worker's Go reads the real main-thread state.
      if (e.data.t === 'surface-ready') { globalThis._lgSurfaceReady = e.data.v; }
      if (e.data.t === 'request') {
        // Runs synchronously even while the program is parked on go.run: an
        // async onmessage doesn't block the worker, and the _lgRequest FuncOf
        // returns its value on the calling stack.
        globalThis._lgRequestFrame = function(frameJson) {
          postMessage({t:'request-frame', id: e.data.id, frame: frameJson});
        };
        const r = globalThis._lgRequest ? globalThis._lgRequest(JSON.stringify(e.data.req || {})) : '{"ok":false,"error":{"code":"not-ready","message":"runtime not ready"}}';
        postMessage({t:'request-result', id: e.data.id, result: r});
        globalThis._lgRequestFrame = undefined;
        return;
      }
      if (e.data.t !== 'init') return;
      const { sab, mode, wasmModule, wasmGzB64, wasmExecJS, urlSearch, storage } = e.data;
      globalThis._lgKeyInt32 = new Int32Array(sab);
      globalThis._lgKeyUint8 = new Uint8Array(sab); // full ring (lengths @64, keys @72)
      // Page URL search string, forwarded from the main thread (the worker's
      // own location is the blob URL, not the page). Read by js/url-param.
      globalThis._lgUrlSearch = urlSearch || '';
      // Storage bridge (#1078): a worker has no localStorage, so the Go
      // HostStorage falls back to _lgStorage. Reads come from the page's
      // let-go: entries as they were at init; each write updates that copy and
      // is posted to the page, which applies it to localStorage. storage is
      // null when the page's localStorage was unreadable, and then storage
      // calls fail as they would without the bridge.
      if (storage) {
        const m = new Map(Object.entries(storage));
        let keys = null; // key(i) order, rebuilt after a key is added or removed
        globalThis._lgStorage = {
          get length() { return m.size; },
          key(i) { keys ??= [...m.keys()]; return i < keys.length ? keys[i] : null; },
          getItem(k) { return m.has(k) ? m.get(k) : null; },
          setItem(k, v) {
            v = String(v);
            if (!m.has(k)) keys = null;
            m.set(k, v);
            postMessage({t:'storage-set', k, v});
          },
          removeItem(k) {
            if (m.delete(k)) keys = null;
            postMessage({t:'storage-remove', k});
          },
        };
      }
      // Load wasm_exec.js in worker scope
      eval(wasmExecJS);
      const go = new Go();
      let instance;
      if (mode === 'external') {
        // External: the main thread compiled the payload via compileStreaming
        // and posted the WebAssembly.Module (structured-cloneable). The worker
        // only instantiates — no fetch, no recompile — so download+compile
        // overlapped worker spin-up. instantiate(Module, imports) resolves to
        // the Instance directly (the {instance,module} shape is BufferSource-only).
        instance = await WebAssembly.instantiate(wasmModule, go.importObject);
      } else {
        // Inline: decode the gzip-base64 payload posted from the main thread.
        const compressed = Uint8Array.from(atob(wasmGzB64), c => c.charCodeAt(0));
        const ds = new DecompressionStream('gzip');
        const w = ds.writable.getWriter(); w.write(compressed); w.close();
        const r = ds.readable.getReader();
        const chunks = []; let total = 0;
        while (true) { const {done,value} = await r.read(); if(done) break; chunks.push(value); total += value.length; }
        const wasmBytes = new Uint8Array(total);
        let off = 0; for(const c of chunks) { wasmBytes.set(c, off); off += c.length; }
        ({ instance } = await WebAssembly.instantiate(wasmBytes, go.importObject));
      }
      postMessage({t:'ready'});
      await go.run(instance);
      globalThis._lgFlush();
      postMessage({t:'exit'});
    };
  `;

  // External mode: kick off download + streaming compile on the main thread
  // *now*, so it overlaps worker creation. instantiateStreaming is MIME-strict,
  // so fall back to compile(arrayBuffer) if the host doesn't serve application/wasm.
  const modPromise = WASM_MODE === 'external' ? (async () => {
    try {
      return await WebAssembly.compileStreaming(fetch(WASM_URL));
    } catch (streamErr) {
      return await WebAssembly.compile(await (await fetch(WASM_URL)).arrayBuffer());
    }
  })() : null;

  // The page's let-go: localStorage entries, which the worker serves storage
  // reads from (see _lgStorage in the worker code); null if unreadable.
  const storageSnapshot = () => {
    try {
      const out = {};
      for (let i = 0; i < localStorage.length; i++) {
        const k = localStorage.key(i);
        if (k !== null && k.startsWith('let-go:')) out[k] = localStorage.getItem(k);
      }
      return out;
    } catch (err) {
      console.error('lg storage snapshot:', err);
      return null;
    }
  };

  const blob = new Blob([workerCode], { type: 'application/javascript' });
  const worker = new Worker(URL.createObjectURL(blob));

  // Worker mode: relay onSurface sink attach/detach to the worker, where the Go
  // HostSurface.Available() reads globalThis._lgSurfaceReady.
  globalThis._lgSurfaceNotify = (ready) => worker.postMessage({ t: 'surface-ready', v: ready });

  worker.onmessage = (e) => {
    if (e.data.t === 'out') window.LetGoHost._output(e.data.d);
    if (e.data.t === 'exit') window.LetGoHost._output('\r\n\x1b[90m[program exited]\x1b[0m\r\n');
    if (e.data.t === 'audio-open') {
      try { lgAudio.open(e.data.spec); }
      catch (err) {
        // open threw before reporting a state: mark the page failed, or the
        // worker's pump discards forever and audio/enabled? stays true.
        // Relayed opens are shared.
        console.error('lg audio relay:', err);
        Atomics.store(new Int32Array(e.data.spec.ctrl), 3, 3);
      }
    }
    if (e.data.t === 'audio-in-close') lgAudioIn.close();
    if (e.data.t === 'audio-in-open') {
      try { lgAudioIn.open(e.data.spec); }
      catch (err) {
        console.error('lg audio input relay:', err);
        Atomics.store(new Int32Array(e.data.spec.ctrl), 2, 3);
      }
    }
    if (e.data.t === 'emit') {
      try { window.LetGoHost._emit(e.data.name, JSON.parse(e.data.data)); }
      catch (err) { console.error('lg emit relay:', err); }
    }
    // Storage relay: the worker already applied the write to its copy, so a
    // failure here (quota, storage disabled) can only be logged.
    if (e.data.t === 'storage-set' || e.data.t === 'storage-remove') {
      try {
        if (e.data.t === 'storage-set') localStorage.setItem(e.data.k, e.data.v);
        else localStorage.removeItem(e.data.k);
      } catch (err) { console.error('lg storage relay:', err); }
    }
    // Surface relay: the worker transferred the RGBA ArrayBuffer; hand it to the
    // shell's onSurface sink (which putImageDatas it to a canvas).
    // Guarded like the emit relay: this runs on a separate main-thread event,
    // so an exception here (a throwing shell sink, a bad ImageData) can never
    // be caught by Go-side recovery in the worker — the frame drops instead.
    if (e.data.t === 'surface') {
      try { window.LetGoHost._surface(e.data.d, e.data.w, e.data.h); }
      catch (err) { console.error('lg surface relay:', err); }
    }
    // Host-request relay: the worker runs the request and posts the JSON string
    // back, matched to its request id. requestImpl is installed here (not at
    // startup) so it only exists once the worker's runtime is actually ready.
    if (e.data.t === 'host-eval-ready') {
      requestImpl = (req, onFrame) => new Promise((resolve, reject) => {
        const id = ++requestSeq;
        const timer = setTimeout(() => {
          if (requestPending.delete(id)) {
            reject(new Error('LetGoHost.request: no worker response within ' + REQUEST_TIMEOUT_MS + 'ms'));
          }
        }, REQUEST_TIMEOUT_MS);
        requestPending.set(id, { resolve, reject, timer, onFrame, frames: [] });
        worker.postMessage({t:'request', id, req});
      });
      runtimeReadyResolve();
    }
    if (e.data.t === 'request-frame') {
      const pending = requestPending.get(e.data.id);
      if (pending) {
        try {
          const frame = JSON.parse(e.data.frame);
          pending.frames.push(frame);
          if (typeof pending.onFrame === 'function') {
            pending.onFrame(frame);
          }
        } catch (err) {
          clearTimeout(pending.timer);
          requestPending.delete(e.data.id);
          pending.reject(err);
        }
      }
    }
    if (e.data.t === 'request-result') {
      const pending = requestPending.get(e.data.id);
      if (pending) {
        clearTimeout(pending.timer);
        requestPending.delete(e.data.id);
        try {
          pending.resolve({ ack: JSON.parse(e.data.result), frames: pending.frames });
        } catch (err) {
          pending.reject(err);
        }
      }
    }
  };

  const initMsg = { t: 'init', sab, mode: WASM_MODE, wasmExecJS: WASM_EXEC_JS, urlSearch: location.search,
                    storage: storageSnapshot() };
  if (WASM_MODE === 'external') {
    initMsg.wasmModule = await modPromise; // compiled on the main thread
  } else {
    initMsg.wasmGzB64 = WASM_GZ_B64;       // worker decodes the inline payload
  }
  worker.postMessage(initMsg);
  // A consumer now exists — accept input. Keys typed during the (possibly
  // multi-second, external-mode) load above were dropped, not queued.
  workerReady = true;
}

// --- Main-thread mode (output only, no input) ---
async function startMainThreadMode() {
  // Glue is wired (no SAB input in this mode). The shell opens its UI and
  // binds output via onOutput before the unavailable-input notice below.
  window.LetGoHost._ready('main');

  const out = (s) => window.LetGoHost._output(s);
  if (location.protocol === 'file:') {
    out('\x1b[33mInteractive input requires a local server. Run:\x1b[0m\r\n');
    out('\x1b[33m  python3 -m http.server\x1b[0m\r\n');
    out('\x1b[33mthen open http://localhost:8000\x1b[0m\r\n\r\n');
  } else {
    out('\x1b[33mInteractive input unavailable (no cross-origin isolation).\x1b[0m\r\n');
    out('\x1b[33mDeploy coi-serviceworker.js alongside this file.\x1b[0m\r\n\r\n');
  }

  const decoder = new TextDecoder('utf-8');
  const enosys = () => { const e = new Error("not implemented"); e.code = "ENOSYS"; return e; };
  globalThis.fs = {
    constants: { O_WRONLY:-1, O_RDWR:-1, O_CREAT:-1, O_TRUNC:-1, O_APPEND:-1, O_EXCL:-1, O_DIRECTORY:-1 },
    // App output now flows through _lgOutput (the Go-side HostWriter), not
    // fd 1/2 interception. This only catches Go-runtime direct writes
    // (e.g. panics) — surface those on the console.
    writeSync(fd, buf) {
      if (fd === 1 || fd === 2) { console.log(decoder.decode(buf)); return buf.length; }
      return 0;
    },
    write(fd, buf, offset, length, position, callback) {
      if (offset !== 0 || length !== buf.length || position !== null) {
        callback(enosys()); return;
      }
      callback(null, this.writeSync(fd, buf));
    },
    chmod(p,m,cb){cb(null);}, chown(p,u,g,cb){cb(null);}, close(fd,cb){cb(null);},
    fchmod(fd,m,cb){cb(null);}, fchown(fd,u,g,cb){cb(null);},
    fstat(fd,cb){cb(null,{isDirectory(){return false;},isFile(){return true;}});},
    fsync(fd,cb){cb(null);}, ftruncate(fd,l,cb){cb(null);},
    lchown(p,u,g,cb){cb(null);}, link(p,l,cb){cb(null);}, lstat(p,cb){cb(null);},
    mkdir(p,m,cb){cb(null);}, open(p,f,m,cb){cb(enosys());},
    read(fd,buf,off,len,pos,cb){cb(null,0);},
    readdir(p,cb){cb(null,[]);}, readlink(p,cb){cb(null,"");},
    rename(o,n,cb){cb(null);}, rmdir(p,cb){cb(null);},
    stat(p,cb){cb(null,{isDirectory(){return false;},isFile(){return true;}});},
    symlink(p,l,cb){cb(null);}, truncate(p,l,cb){cb(null);},
    unlink(p,cb){cb(null);}, utimes(p,a,m,cb){cb(null);},
  };
  globalThis._lgFlush = function(){};
  // Main-thread path runs on the page itself, so its location IS the page —
  // expose the search string for js/url-param (matches the worker path).
  globalThis._lgUrlSearch = location.search;
  // Main-thread side of the output bridge — the Go HostWriter calls
  // _lgOutput; feed it straight into LetGoHost (no worker round-trip).
  globalThis._lgOutput = function(s) {
    window.LetGoHost._output(s);
  };
  // Main-thread side of the js/emit bridge — dispatch straight into
  // LetGoHost (no worker round-trip needed).
  globalThis._lgEmit = function(name, dataJson) {
    try { window.LetGoHost._emit(name, JSON.parse(dataJson)); }
    catch (err) { console.error('lg emit:', err); }
  };
  // Main-thread side of the surface bridge — no worker hop, so pass the
  // Uint8Array's buffer straight to the shell's onSurface sink.
  globalThis._lgSurface = function(arr, w, h) {
    try { window.LetGoHost._surface(arr.buffer, w, h); }
    catch (err) { console.error('lg surface:', err); }
  };
  // Main-thread side of the audio bridge: Go shares the page, so it opens
  // the context directly and pushes slices through the returned handle.
  globalThis._lgAudioOpen = (spec) => lgAudio.open(spec);
  // open reports its own failures through the state cell; this catches
  // anything that slips past it, so it never reaches Go as a panic.
  globalThis._lgAudioInOpen = (spec) => {
    try { lgAudioIn.open(spec); }
    catch (err) {
      console.error('lg audio input:', err);
      Atomics.store(new Int32Array(spec.ctrl), 2, 3);
    }
  };
  globalThis._lgAudioInClose = () => lgAudioIn.close();
  // Main-thread mode: Go and the sink share globalThis, so set the readiness
  // flag directly when the shell wires (or drops) onSurface.
  globalThis._lgSurfaceNotify = (ready) => { globalThis._lgSurfaceReady = ready; };
  // Host-request (main thread): the runtime sets window._lgRequest, then calls
  // this to announce readiness. Requests run in-page, so dispatch is a direct call.
  globalThis._lgRuntimeReady = function() {
    requestImpl = (req, onFrame) => {
      const frames = [];
      const prevEmitFrame = window._lgRequestFrame;
      window._lgRequestFrame = function(frameJson) {
        const frame = JSON.parse(frameJson);
        frames.push(frame);
        if (typeof onFrame === 'function') {
          onFrame(frame);
        }
      };
      try {
        const ack = JSON.parse(window._lgRequest(JSON.stringify(req || {})));
        return Promise.resolve({ ack, frames });
      } finally {
        window._lgRequestFrame = prevEmitFrame;
      }
    };
    runtimeReadyResolve();
  };

  // Load wasm_exec.js
  eval(WASM_EXEC_JS);
  const go = new Go();
  let instance;
  if (WASM_MODE === 'external') {
    // Fetch the separate payload (streaming, with arrayBuffer fallback).
    try {
      ({ instance } = await WebAssembly.instantiateStreaming(fetch(WASM_URL), go.importObject));
    } catch (streamErr) {
      const buf = await (await fetch(WASM_URL)).arrayBuffer();
      ({ instance } = await WebAssembly.instantiate(buf, go.importObject));
    }
  } else {
    // Decode the inline gzip-base64 payload.
    const wasmBytes = await decompressWasm(WASM_GZ_B64);
    ({ instance } = await WebAssembly.instantiate(wasmBytes, go.importObject));
  }
  go.run(instance);
}

// --- Entry point ---
(async () => {
  try {
    setStatus(WASM_MODE === 'external' ? 'fetching wasm...' : 'decompressing wasm...');
    if (typeof SharedArrayBuffer !== 'undefined' && crossOriginIsolated) {
      // await so external-mode fetch/compile rejections (after the first await
      // in startWorkerMode) surface through the catch below, not as an
      // unhandled rejection that strands the page at "fetching wasm...".
      await startWorkerMode();
    } else {
      await startMainThreadMode();
    }
  } catch(err) {
    setStatus('error: ' + err);
    console.error(err);
  }
})();
