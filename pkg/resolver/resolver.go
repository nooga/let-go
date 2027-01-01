package resolver

import (
	"fmt"
	"io"
	"os"
	"path"
	stdstrings "strings"

	"github.com/nooga/let-go/pkg/compiler"
	"github.com/nooga/let-go/pkg/rt"
	"github.com/nooga/let-go/pkg/vm"
)

type NSResolver struct {
	ctx      *compiler.Context
	path     []string
	cloading map[string]bool
	// LoadedChunks captures the compiled bytecode for each user-loaded namespace.
	// Used by the compiler to serialize all namespaces into a bundle.
	LoadedChunks map[string]*vm.CodeChunk
	// LoadOrder preserves the order in which namespaces were loaded (dependency order).
	LoadOrder []string
}

// Embedded namespace sources are looked up via rt.EmbeddedSource, which
// derives the path from the dotted ns name (every "." is a path separator;
// hyphens in the leaf segment map to underscores). Adding a new embedded
// namespace requires only dropping a `.lg` file under `pkg/rt/core/` — no
// edits here.

// ParseSearchPaths splits a path-list string on os.PathListSeparator,
// dropping empty entries. Returns nil for empty input.
func ParseSearchPaths(raw string) []string {
	if raw == "" {
		return nil
	}
	parts := stdstrings.Split(raw, string(os.PathListSeparator))
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if p != "" {
			out = append(out, p)
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// PathsFromInputs returns the namespace search path from explicit and
// fallback inputs. When explicitSet is true the explicit value wins
// even if empty. Otherwise the fallback is used. The returned path is
// exactly the parsed inputs — the current directory is NOT included
// implicitly; callers that want it must list "." themselves. An empty
// input therefore yields no paths.
func PathsFromInputs(explicit, fallback string, explicitSet bool) []string {
	raw := fallback
	if explicitSet {
		raw = explicit
	}
	return ParseSearchPaths(raw)
}

func asVector(v vm.Value) (vm.Indexed, bool) {
	switch v := v.(type) {
	case vm.ArrayVector:
		return v, true
	case vm.PersistentVector:
		return v, true
	default:
		return nil, false
	}
}

// PathsFromDepsEdn reads deps.edn in dir and returns the :paths entries.
// Returns nil if the file doesn't exist, can't be parsed, or has no :paths.
func PathsFromDepsEdn(dir string) []string {
	depsPath := path.Join(dir, "deps.edn")
	data, err := os.ReadFile(depsPath)
	if err != nil {
		return nil
	}
	val, err := compiler.ReadString(string(data))
	if err != nil {
		return nil
	}
	m, ok := val.(*vm.PersistentMap)
	if !ok {
		return nil
	}
	if !m.Contains(vm.Keyword("paths")) {
		return nil
	}
	pathsVal := m.ValueAt(vm.Keyword("paths"))
	vec, ok := asVector(pathsVal)
	if !ok {
		return nil
	}
	out := make([]string, 0, vec.RawCount())
	for i := 0; i < vec.RawCount(); i++ {
		item := vec.Nth(i)
		if s, ok := item.(vm.String); ok && s != "" {
			out = append(out, string(s))
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func NewNSResolver(ctx *compiler.Context, path []string) *NSResolver {
	return &NSResolver{
		ctx:          ctx,
		path:         path,
		cloading:     make(map[string]bool),
		LoadedChunks: make(map[string]*vm.CodeChunk),
	}
}

// DiscoverDepsEdn reads deps.edn in dir and, if present, appends its
// :paths entries to the resolver's search path. Called by runtime entry
// points after NewNSResolver when the caller wants deps.edn support.
func (r *NSResolver) DiscoverDepsEdn(dir string) {
	if depsPaths := PathsFromDepsEdn(dir); depsPaths != nil {
		r.path = append(r.path, depsPaths...)
	}
}

func (r *NSResolver) loadFile(path string) (*vm.Namespace, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var ns *vm.Namespace
	err = rt.WithFile(path, func() error {
		var lerr error
		ns, lerr = r.loadSource(path, f, true)
		return lerr
	})
	return ns, err
}

func (r *NSResolver) loadSource(sourceName string, reader io.Reader, recordChunk bool) (*vm.Namespace, error) {
	ons := r.ctx.CurrentNS()
	// Restore the requiring namespace on EVERY exit path. CurrentNS is a
	// process-wide var that the compile below repoints (via the scratch ns and
	// the loaded file's own `(ns …)`); if CompileMultiple panics or returns
	// early, an explicit single-site restore would be skipped and leave a stale
	// CurrentNS poisoning later compiles. Deferring makes restoration
	// unconditional.
	defer r.ctx.SetCurrentNS(ons)
	// Compile the dependency with a throwaway namespace as the initial
	// CurrentNS — NOT the requiring namespace (ons). CurrentNS is a process-wide
	// var, and the alias/refer simulations run against whatever it points at; if
	// we seed it with `ons`, any ns-op the dependency emits before its own
	// `(ns …)` switches CurrentNS lands in the REQUIRING namespace's alias/refer
	// table and clobbers it (e.g. a `[graph :as g]` in the dependency overwrites
	// the requiring ns's `[gogen :as g]`). A well-formed namespace file's first
	// form is `(ns …)`, which immediately switches CurrentNS to its own ns, so
	// the scratch ns is only transiently current and never receives real defs.
	// It still needs clojure.core referred so that very first `(ns …)` form can
	// resolve the `ns` macro itself (RegisterNS does the same for real ns's).
	scratch := vm.NewNamespace("<load:" + sourceName + ">")
	if rt.CoreNS != nil {
		scratch.Refer(rt.CoreNS, "", true)
	}
	freshCtx := r.ctx.ChildForLoad(scratch)
	freshCtx.SetSource(sourceName)
	chunk, _, err := freshCtx.CompileMultiple(reader)
	nns := freshCtx.CurrentNS()
	if err != nil {
		return nil, err
	}
	if recordChunk && chunk != nil && nns != nil {
		name := nns.Name()
		r.LoadedChunks[name] = chunk
		r.LoadOrder = append(r.LoadOrder, name)
	}
	return nns, nil
}

func (r *NSResolver) SetPath(path []string) {
	r.path = path
}

func (r *NSResolver) Load(name string) *vm.Namespace {
	ns, _ := r.LoadWithError(name)
	return ns
}

func (r *NSResolver) LoadWithError(name string) (*vm.Namespace, error) {
	if r.cloading[name] {
		return nil, nil
	}
	// Try embedded namespaces first
	if embedded, err := r.loadEmbedded(name); err != nil || embedded != nil {
		return embedded, err
	}
	if source := r.SourcePath(name); source != "" {
		r.cloading[name] = true
		endOverrides := rt.BeginGoOverrideLoad(name)
		lns, err := r.loadFile(source)
		endOverrides()
		delete(r.cloading, name)
		if err != nil {
			return nil, err
		}
		// gogen_ir: drain Go-native overrides (no-op untagged).
		rt.ApplyGoOverrides(lns)
		return lns, nil
	}
	return nil, nil
}

// SourcePath finds a namespace's filesystem source without loading or executing
// it. Embedded namespaces are handled separately by LoadWithError.
func (r *NSResolver) SourcePath(name string) string {
	blocks := stdstrings.Split(name, ".")
	// Build candidate paths: try .lg, .cljc, then .clj extensions,
	// and hyphen vs underscore variants for each path segment.
	hyphenPath := path.Join(blocks...)
	for i, b := range blocks {
		blocks[i] = stdstrings.ReplaceAll(b, "-", "_")
	}
	underscorePath := path.Join(blocks...)

	candidates := []string{
		hyphenPath + ".lg",
		underscorePath + ".lg",
		hyphenPath + ".cljc",
		underscorePath + ".cljc",
		hyphenPath + ".clj",
		underscorePath + ".clj",
	}

	for _, dir := range r.path {
		for _, candidate := range candidates {
			cp := path.Join(dir, candidate)
			if _, err := os.Stat(cp); err == nil {
				return cp
			}
		}
	}
	return ""
}

// forceSourceNS reports whether namespace `name` is listed in the
// LG_FORCE_SOURCE_NS env var (comma-separated). Such namespaces skip the
// precompiled bundle chunk and load from the //go:embed raw .lg source, which
// `go build`/`go test` recompiles whenever the .lg file changes — giving a
// fast edit→test loop for a single namespace WITHOUT `make generate`. Dev/test
// only; empty/unset means normal (bundle-first) behavior for every namespace.
func forceSourceNS(name string) bool {
	env := os.Getenv("LG_FORCE_SOURCE_NS")
	if env == "" {
		return false
	}
	for _, s := range stdstrings.Split(env, ",") {
		if stdstrings.TrimSpace(s) == name {
			return true
		}
	}
	return false
}

// loadEmbedded loads bundled namespaces from embedded sources
func (r *NSResolver) loadEmbedded(name string) (*vm.Namespace, error) {
	// Try precompiled bytecode first — unless this ns is pinned to source
	// loading via LG_FORCE_SOURCE_NS (dev loop; see forceSourceNS).
	if !forceSourceNS(name) {
		chunk, err := compiler.PrecompiledNSChunk(name)
		if err != nil {
			return nil, err
		}
		if chunk != nil {
			return r.execPrecompiled(name, chunk)
		}
	}

	if name == "term" {
		// term is a pure-Go namespace installed at init() on platforms that
		// have an installTermNS (see pkg/rt/term*.go). When it isn't installed —
		// e.g. wasip1, where the interactive terminal is build-tagged out —
		// there is nothing to load: return the registered ns if present, else
		// nil so the require reports term unavailable. Must be a non-registering
		// lookup; rt.NS would re-register a placeholder and re-enter the loader
		// (infinite recursion → "call stack exhausted").
		return rt.LookupNS("term"), nil
	}
	src, ok := rt.EmbeddedSource(name)
	if !ok || src == "" {
		return nil, nil
	}
	r.cloading[name] = true
	defer delete(r.cloading, name)
	endOverrides := rt.BeginGoOverrideLoad(name)
	ns, err := r.loadSource("<embedded:"+name+">", stdstrings.NewReader(src), false)
	endOverrides()
	if err != nil {
		return nil, err
	}
	// gogen_ir: drain Go-native overrides for this namespace (no-op untagged).
	rt.ApplyGoOverrides(ns)
	return ns, nil
}

// execPrecompiled executes a precompiled namespace chunk.
func (r *NSResolver) execPrecompiled(name string, chunk *vm.CodeChunk) (*vm.Namespace, error) {
	r.cloading[name] = true
	defer delete(r.cloading, name)

	ons := r.ctx.CurrentNS()
	endOverrides := rt.BeginGoOverrideLoad(name)
	err := vm.WithTypeScope(compiler.PrecompiledTypeScope(), func() error {
		f := vm.NewFrame(chunk, nil)
		f.SetExecContext(r.ctx.EvaluationExecContext())
		_, err := f.RunProtected()
		vm.ReleaseFrame(f)
		return err
	})
	endOverrides()
	if err != nil {
		r.ctx.SetCurrentNS(ons)
		// Wrap with vm.ExecutionError, not fmt.Errorf: FormatError walks the
		// cause chain by concrete type (GetCause), so a %w-wrapped
		// ExecutionError/ThrownError from RunProtected would render as one
		// flat line, losing the source snippet and the stack.
		return nil, vm.NewExecutionError(
			fmt.Sprintf("failed to load precompiled namespace %s", name)).Wrap(err)
	}
	nns := r.ctx.CurrentNS()
	r.ctx.SetCurrentNS(ons)
	// gogen_ir: drain Go-native overrides registered by the lowered
	// package for this namespace (no-op on untagged builds).
	rt.ApplyGoOverrides(nns)
	return nns, nil
}

func init() {
	// Register the resolver namespace so Lisp code can call
	// resolver/deps-paths to read deps.edn :paths entries.
	ns := vm.NewNamespace("resolver")

	depsPathsFn, _ := vm.NativeFnType.Wrap(func(vs []vm.Value) (vm.Value, error) {
		if len(vs) != 1 {
			return vm.NIL, fmt.Errorf("resolver/deps-paths expects 1 arg")
		}
		dir, ok := vs[0].(vm.String)
		if !ok {
			return vm.NIL, fmt.Errorf("resolver/deps-paths expected String dir")
		}
		paths := PathsFromDepsEdn(string(dir))
		result := make([]vm.Value, len(paths))
		for i, p := range paths {
			result[i] = vm.String(p)
		}
		return vm.NewArrayVector(result), nil
	})
	ns.Def("deps-paths", depsPathsFn)

	rt.RegisterNS(ns)
}
