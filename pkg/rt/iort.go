/*
 * Copyright (c) 2021-2026 Marcin Gasperowicz <xnooga@gmail.com>
 * SPDX-License-Identifier: MIT
 */

package rt

import (
	"bufio"
	"fmt"
	"io"
	"os"

	"github.com/nooga/let-go/pkg/vm"
)

// IOHandle is the runtime's I/O abstraction. It wraps an io.Writer and/or
// io.Reader so the same type backs file handles, stdin/stdout/stderr,
// bytes.Buffer-style captures, and embedder-supplied sinks. File-backed
// handles also retain the *os.File so callers that need Fd()/Sync() still
// have it.
type IOHandle struct {
	name   string
	file   *os.File // set only when this handle wraps a file
	writer io.Writer
	reader io.Reader
	bufrd  *bufio.Reader
}

// NewIOHandle wraps an *os.File. Preserves all existing call sites and
// keeps file-specific operations (Fd, Sync) available via File().
func NewIOHandle(f *os.File) *IOHandle {
	return &IOHandle{name: f.Name(), file: f, writer: f, reader: f}
}

// stdStreamWriter defers to the CURRENT value of a std-stream package
// variable (os.Stdout / os.Stderr) at every write. The *out*/*err* handles
// live for the whole process, but tests silence output by swapping the
// package variable (the documented mechanism in BenchmarkClojureTestSuite);
// capturing the *os.File value at install time made those swaps no-ops, and
// the suite's prints then landed between go test's benchmark name and its
// metrics line, breaking benchfmt parsing in cmd/bench-ratchet.
type stdStreamWriter struct{ cur func() *os.File }

func (w stdStreamWriter) Write(p []byte) (int, error) { return w.cur().Write(p) }

// newStdStreamHandle builds the boot-time handle for a std stream: writes
// re-read the package variable via cur; file keeps the ORIGINAL *os.File so
// Fd()/Sync() (term raw mode) still target the real descriptor.
func newStdStreamHandle(orig *os.File, cur func() *os.File) *IOHandle {
	return &IOHandle{name: orig.Name(), file: orig, writer: stdStreamWriter{cur}}
}

// NewWriterHandle wraps an arbitrary io.Writer. No reads.
func NewWriterHandle(name string, w io.Writer) *IOHandle {
	return &IOHandle{name: name, writer: w}
}

// NewReaderHandle wraps an arbitrary io.Reader. No writes.
func NewReaderHandle(name string, r io.Reader) *IOHandle {
	return &IOHandle{name: name, reader: r}
}

// File returns the underlying *os.File or nil when the handle wraps an
// arbitrary writer/reader. Callers that need Fd()/Sync() (e.g. term/raw
// mode) must handle nil.
func (h *IOHandle) File() *os.File { return h.file }

// Writer / Reader are the interface-shaped accessors the print/error
// refactor consults.
func (h *IOHandle) Writer() io.Writer    { return h.writer }
func (h *IOHandle) ReaderRaw() io.Reader { return h.reader }

// ProcessWriter returns the writer to hand a child process. Go's os/exec
// passes an *os.File through as the child's descriptor and pipes anything
// else, so file-backed handles yield their file: the std-stream handles
// resolve the CURRENT os.Stdout/os.Stderr (test-time swaps still redirect
// the child), and a handle over a file from `open` yields that file.
// Handles over arbitrary writers (with-out-str, io/buffer) keep the writer.
func (h *IOHandle) ProcessWriter() io.Writer {
	if w, ok := h.writer.(stdStreamWriter); ok {
		if f := w.cur(); f != nil {
			return f
		}
		return h.writer
	}
	if h.file != nil && h.writer == io.Writer(h.file) {
		return h.file
	}
	return h.writer
}

// Write is the convenience write-string path used by the print fns and
// (write! handle x). Returns an error if the handle isn't writable.
func (h *IOHandle) Write(s string) (int, error) {
	if h.writer == nil {
		return 0, fmt.Errorf("IOHandle %q is not writable", h.name)
	}
	return io.WriteString(h.writer, s)
}

func (h *IOHandle) String() string {
	return fmt.Sprintf("#<IOHandle %s>", h.name)
}

// Reader returns a buffered reader over the underlying io.Reader, lazily
// constructed on first use. Returns nil for write-only handles.
func (h *IOHandle) Reader() *bufio.Reader {
	if h.reader == nil {
		return nil
	}
	if h.bufrd == nil {
		h.bufrd = bufio.NewReader(h.reader)
	}
	return h.bufrd
}

// Close closes the underlying file if file-backed, or any wrapped writer/
// reader that implements io.Closer. No-op for non-closable handles like
// bytes.Buffer or os.Stdout.
func (h *IOHandle) Close() error {
	if h.file != nil {
		return h.file.Close()
	}
	if c, ok := h.writer.(io.Closer); ok {
		return c.Close()
	}
	if c, ok := h.reader.(io.Closer); ok {
		return c.Close()
	}
	return nil
}

// Sync flushes/syncs the handle. For file-backed handles, calls File.Sync.
// For writers that implement a Flush() error method (e.g. bufio.Writer),
// calls that. Otherwise no-op (buffers are eager).
func (h *IOHandle) Sync() error {
	if h.file != nil {
		return h.file.Sync()
	}
	if f, ok := h.writer.(interface{ Flush() error }); ok {
		return f.Flush()
	}
	return nil
}

// getIOHandle extracts an *IOHandle from a Boxed value or wraps a raw *os.File.
func getIOHandle(v vm.Value) (*IOHandle, error) {
	b, ok := v.(*vm.Boxed)
	if !ok {
		return nil, fmt.Errorf("expected IOHandle, got %s", v.Type().Name())
	}
	switch u := b.Unbox().(type) {
	case *IOHandle:
		return u, nil
	case *os.File:
		return NewIOHandle(u), nil
	}
	return nil, fmt.Errorf("expected IOHandle, got %T", b.Unbox())
}

// nolint
func installIOBuiltins(ns *vm.Namespace) {
	// open — (open path mode) → IOHandle
	openf, _ := vm.NativeFnType.Wrap(func(vs []vm.Value) (vm.Value, error) {
		if len(vs) < 1 || len(vs) > 2 {
			return vm.NIL, fmt.Errorf("open expects 1-2 args")
		}
		path, ok := vs[0].(vm.String)
		if !ok {
			return vm.NIL, fmt.Errorf("open expected String path")
		}
		mode := vm.Keyword("read")
		if len(vs) == 2 {
			m, ok := vs[1].(vm.Keyword)
			if !ok {
				return vm.NIL, fmt.Errorf("open expected Keyword mode")
			}
			mode = m
		}
		var flag int
		switch mode {
		case "read":
			flag = os.O_RDONLY
		case "write":
			flag = os.O_WRONLY | os.O_CREATE | os.O_TRUNC
		case "append":
			flag = os.O_WRONLY | os.O_CREATE | os.O_APPEND
		case "rw":
			flag = os.O_RDWR | os.O_CREATE
		default:
			return vm.NIL, fmt.Errorf("open: unknown mode %s", mode)
		}
		f, err := os.OpenFile(string(path), flag, 0644)
		if err != nil {
			return vm.NIL, err
		}
		h := NewIOHandle(f)
		return vm.NewBoxed(h), nil
	})

	// close! — (close! handle-or-chan) — works on IO handles and channels
	closef, _ := vm.NativeFnType.Wrap(func(vs []vm.Value) (vm.Value, error) {
		if len(vs) != 1 {
			return vm.NIL, fmt.Errorf("close! expects 1 arg")
		}
		// Channel?
		if ch, ok := vs[0].(vm.Chan); ok {
			close(ch)
			return vm.NIL, nil
		}
		// IO handle
		h, err := getIOHandle(vs[0])
		if err != nil {
			return vm.NIL, err
		}
		return vm.NIL, h.Close()
	})

	// read-line — (read-line handle) -> String or nil at EOF.
	// (read-line) with no args reads the current *in*, like Clojure.
	stdinHandle := vm.NewBoxed(NewIOHandle(os.Stdin))
	readLine := vm.NewCtxNativeFn("read-line", func(ec *vm.ExecContext, vs []vm.Value) (vm.Value, error) {
		if len(vs) > 1 {
			return vm.NIL, fmt.Errorf("read-line expects 0 or 1 args")
		}
		src := vm.Value(stdinHandle)
		if len(vs) == 1 {
			src = vs[0]
		} else if v := LookupCoreVar("*in*"); v != nil {
			src = ec.Deref(v)
		}
		h, err := getIOHandle(src)
		if err != nil {
			return vm.NIL, err
		}
		r := h.Reader()
		if r == nil {
			return vm.NIL, fmt.Errorf("read-line: handle %q is not readable", h.name)
		}
		line, err := r.ReadString('\n')
		if err != nil {
			if len(line) > 0 {
				// Return what we have even on EOF
				if line[len(line)-1] == '\n' {
					line = line[:len(line)-1]
				}
				return vm.String(line), nil
			}
			return vm.NIL, nil // EOF
		}
		// Strip trailing newline
		if len(line) > 0 && line[len(line)-1] == '\n' {
			line = line[:len(line)-1]
		}
		return vm.String(line), nil
	})

	// write! — (write! handle str)
	writef, _ := vm.NativeFnType.Wrap(func(vs []vm.Value) (vm.Value, error) {
		if len(vs) != 2 {
			return vm.NIL, fmt.Errorf("write! expects 2 args")
		}
		h, err := getIOHandle(vs[0])
		if err != nil {
			return vm.NIL, err
		}
		// A String writes its bytes verbatim, and a byte-array writes its raw bytes
		// (not its #byte-array[…] repr) so binary output works; anything else falls
		// back to its printed form.
		var s string
		if b, ok := asBytes(vs[1]); ok {
			s = string(b)
		} else {
			s = vs[1].String()
		}
		_, err = h.Write(s)
		return vm.NIL, err
	})

	// flush! — (flush! handle)
	flushf, _ := vm.NativeFnType.Wrap(func(vs []vm.Value) (vm.Value, error) {
		if len(vs) != 1 {
			return vm.NIL, fmt.Errorf("flush! expects 1 arg")
		}
		h, err := getIOHandle(vs[0])
		if err != nil {
			return vm.NIL, err
		}
		return vm.NIL, h.Sync()
	})

	// read-bytes — (read-bytes handle n) → String or nil at EOF
	readBytes, _ := vm.NativeFnType.Wrap(func(vs []vm.Value) (vm.Value, error) {
		if len(vs) != 2 {
			return vm.NIL, fmt.Errorf("read-bytes expects 2 args")
		}
		h, err := getIOHandle(vs[0])
		if err != nil {
			return vm.NIL, err
		}
		n, ok := vs[1].(vm.Int)
		if !ok {
			return vm.NIL, fmt.Errorf("read-bytes expected Int count")
		}
		if h.reader == nil {
			return vm.NIL, fmt.Errorf("read-bytes: handle is not readable")
		}
		buf := make([]byte, int(n))
		nread, err := h.reader.Read(buf)
		if nread == 0 {
			return vm.NIL, nil // EOF
		}
		return vm.String(buf[:nread]), nil
	})

	// file-exists? — (file-exists? path)
	fileExists, _ := vm.NativeFnType.Wrap(func(vs []vm.Value) (vm.Value, error) {
		if len(vs) != 1 {
			return vm.NIL, fmt.Errorf("file-exists? expects 1 arg")
		}
		path, ok := vs[0].(vm.String)
		if !ok {
			return vm.NIL, fmt.Errorf("file-exists? expected String path")
		}
		_, err := os.Stat(string(path))
		if err != nil {
			if os.IsNotExist(err) {
				return vm.FALSE, nil
			}
			return vm.NIL, err
		}
		return vm.TRUE, nil
	})

	// delete-file — (delete-file path)
	deleteFile, _ := vm.NativeFnType.Wrap(func(vs []vm.Value) (vm.Value, error) {
		if len(vs) != 1 {
			return vm.NIL, fmt.Errorf("delete-file expects 1 arg")
		}
		path, ok := vs[0].(vm.String)
		if !ok {
			return vm.NIL, fmt.Errorf("delete-file expected String path")
		}
		return vm.NIL, os.Remove(string(path))
	})

	// mkdir — (mkdir path)
	mkdirf, _ := vm.NativeFnType.Wrap(func(vs []vm.Value) (vm.Value, error) {
		if len(vs) != 1 {
			return vm.NIL, fmt.Errorf("mkdir expects 1 arg")
		}
		path, ok := vs[0].(vm.String)
		if !ok {
			return vm.NIL, fmt.Errorf("mkdir expected String path")
		}
		return vm.NIL, os.MkdirAll(string(path), 0755)
	})

	// *in*, *out*, *err* — stdin, stdout, stderr as IOHandle. Writers defer
	// to the CURRENT os.Stdout/os.Stderr per write (see stdStreamWriter) so
	// test-time swaps of the package variables still silence lg output.
	stdoutHandle := vm.NewBoxed(newStdStreamHandle(os.Stdout, func() *os.File { return os.Stdout }))
	stderrHandle := vm.NewBoxed(newStdStreamHandle(os.Stderr, func() *os.File { return os.Stderr }))

	ns.Def("open", openf)
	ns.Def("close!", closef)
	ns.Def("read-line", readLine)
	ns.Def("write!", writef)
	ns.Def("flush!", flushf)
	ns.Def("read-bytes", readBytes)
	ns.Def("file-exists?", fileExists)
	ns.Def("delete-file", deleteFile)
	ns.Def("mkdir", mkdirf)
	ns.Def("*in*", stdinHandle)
	ns.Def("*out*", stdoutHandle)
	ns.Def("*err*", stderrHandle)

	// register-test-out — (register-test-out (var *test-out*)). Called by
	// test.lg right after *test-out* is interned so InstallHostOutputRoots
	// can update it alongside *out*/*err* regardless of load order.
	ns.Def("register-test-out", vm.NewCtxNativeFn("register-test-out", func(ec *vm.ExecContext, vs []vm.Value) (vm.Value, error) {
		if len(vs) != 1 {
			return vm.NIL, fmt.Errorf("register-test-out expects 1 arg")
		}
		v, ok := vs[0].(*vm.Var)
		if !ok {
			return vm.NIL, fmt.Errorf("register-test-out expected Var")
		}
		RegisterTestOut(v)
		return vm.NIL, nil
	}))

	// *emit* — host event sink for (js/emit ...). Defaults to a no-op so
	// emit is harmless when no host is listening; the WASM bundle installs
	// a HostEmitter root and Go embedders push a FuncEmitter via
	// api.WithEmit. Lives in core (not the js ns) so it binds the same way
	// *out* does. See emitter.go.
	ns.Def("*emit*", vm.NewBoxed(nopEmitter{}))

	// *keys* — host key-source for term/read-key and key-pending?. Defaults
	// to a no-op (no input); each platform's term install replaces the root
	// with a real source (stdin+SIGWINCH on native, the SAB in WASM), and
	// api.WithKeySource rebinds it per Run. See keysource.go.
	ns.Def("*keys*", vm.NewBoxed(nopKeySource{}))

	// *storage* — host key/value store for the storage namespace. Defaults to
	// per-process memory so native dev/tests get deterministic behavior even
	// when no persistent host binding is installed.
	ns.Def("*storage*", vm.NewBoxed(NewMemoryStorage()))

	// *surface* — host RGBA frame sink for the surface namespace. Defaults to a
	// no-op so (surface/present ...) is harmless and (surface/available?) is
	// false when nothing is wired, the same way *emit* does. See surface.go.
	ns.Def("*surface*", vm.NewBoxed(nopSurface{}))

	// *audio* — host sound for the audio namespace. Defaults to a no-op so
	// audio/ calls are harmless and (audio/enabled?) is false until a backend
	// binds the root (SetAudioRoot) or a Run binds one (api.WithAudio).
	ns.Def("*audio*", vm.NewBoxed(nopAudio{}))

	// *audio-in* — host capture for audio/listen and audio/read!. Defaults to
	// a no-op that reads nothing, which is also what a deterministic guest
	// wants: input is a source, outside #255's quarantine. See audio_in.go.
	ns.Def("*audio-in*", vm.NewBoxed(nopAudioInput{}))
}

// registeredHostStdout is the host's stdout handle after
// InstallHostOutputRoots; nil until a host installs one. Written only by
// InstallHostOutputRoots and read by RegisterTestOut; both run during
// single-threaded host/guest setup before any concurrent guest execution
// begins, so no lock is needed here.
var registeredHostStdout *IOHandle

// testOutVar is test/*test-out* once interned (RegisterTestOut), so a later
// InstallHostOutputRoots can update it in the same operation as *out*. Same
// single-threaded-setup assumption as registeredHostStdout above.
var testOutVar *vm.Var

// InstallHostOutputRoots replaces the process roots of *out* and *err* with
// the host's handles, and *test-out* too if the test namespace is already
// loaded. Hosts must use this instead of SetRoot on *out* directly so the
// two vars never disagree. Spec 10.2.
func InstallHostOutputRoots(stdout, stderr *IOHandle) {
	registeredHostStdout = stdout
	core := NS(NameCoreNS)
	// One shared Boxed for *out* and *test-out* so they stay `identical?`
	// after install, matching the pre-install path where *test-out*'s root
	// is seeded directly from *out*'s current Boxed value.
	stdoutBox := vm.NewBoxed(stdout)
	if v := core.LookupLocal(vm.Symbol("*out*")); v != nil {
		v.SetRoot(stdoutBox)
	}
	if v := core.LookupLocal(vm.Symbol("*err*")); v != nil {
		v.SetRoot(vm.NewBoxed(stderr))
	}
	if testOutVar != nil {
		testOutVar.SetRoot(stdoutBox)
	}
}

// RegisterTestOut records test/*test-out* and seeds its root: the host
// stdout if one is installed, else the current root of *out*. Called by
// test.lg immediately after the var is interned, so either load order works.
func RegisterTestOut(v *vm.Var) {
	testOutVar = v
	if registeredHostStdout != nil {
		v.SetRoot(vm.NewBoxed(registeredHostStdout))
		return
	}
	if out := NS(NameCoreNS).LookupLocal(vm.Symbol("*out*")); out != nil {
		// Root(), not Deref(): Deref returns the current dynamic top
		// binding when one is pushed (e.g. inside an api.WithStdout Run),
		// which would bake a per-Run writer into *test-out*'s ROOT. The
		// brief specifies the current ROOT of *out*.
		v.SetRoot(out.Root())
	}
}

// resolveIOHandleVar looks up a var (e.g. "*out*") in the core namespace
// and unwraps its current binding to an *IOHandle. Returns nil if the var
// isn't installed yet (e.g. during early init) or the current binding
// doesn't unwrap to a handle / *os.File. Callers must fall back to a sane
// default in that case.
//
// Resolution path: ns.LookupLocal -> Var.Deref (lock-free atomic load,
// respects (binding [...] ...) per pkg/vm/var.go:95-103) -> Boxed.Unbox.
func resolveIOHandleVar(ec *vm.ExecContext, varName string) *IOHandle {
	ns := lookupNSCached(NameCoreNS)
	if ns == nil {
		return nil
	}
	v := ns.LookupLocal(vm.Symbol(varName))
	if v == nil {
		return nil
	}
	b, ok := ec.Deref(v).(*vm.Boxed)
	if !ok {
		return nil
	}
	switch u := b.Unbox().(type) {
	case *IOHandle:
		return u
	case *os.File:
		return NewIOHandle(u)
	case *LGBuffer:
		return &IOHandle{name: "io/buffer", writer: u}
	}
	return nil
}

// WriteToOut writes s through the current dynamic binding of *out*. Falls
// back to os.Stdout if *out* isn't installed yet or doesn't resolve to a
// handle (early-boot conditions only).
func WriteToOut(ec *vm.ExecContext, s string) error {
	if h := resolveIOHandleVar(ec, "*out*"); h != nil {
		_, err := h.Write(s)
		return err
	}
	_, err := io.WriteString(os.Stdout, s)
	return err
}

// WriteToErr writes s through the current dynamic binding of *err*. Falls
// back to os.Stderr.
func WriteToErr(ec *vm.ExecContext, s string) error {
	if h := resolveIOHandleVar(ec, "*err*"); h != nil {
		_, err := h.Write(s)
		return err
	}
	_, err := io.WriteString(os.Stderr, s)
	return err
}

// LookupCoreVar returns the *Var for a name in the core namespace, or nil
// if not installed. Exported for packages (e.g. nrepl) that need to
// PushBinding/PopBinding on the core I/O vars to implement scoped capture.
func LookupCoreVar(varName string) *vm.Var {
	ns := lookupNSCached(NameCoreNS)
	if ns == nil {
		return nil
	}
	return ns.LookupLocal(vm.Symbol(varName))
}
