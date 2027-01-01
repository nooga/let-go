/*
 * Copyright (c) 2021-2026 Marcin Gasperowicz <xnooga@gmail.com>
 * SPDX-License-Identifier: MIT
 */

package rt

import (
	"bytes"
	"context"
	crand "crypto/rand"
	_ "embed"
	"encoding/base64"
	"errors"
	"fmt"
	"math"
	"math/big"
	"math/bits"
	"math/rand/v2"
	"os"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"
	"unsafe"

	"github.com/nooga/let-go/pkg/rt/builtins"
	"github.com/nooga/let-go/pkg/vm"
)

// eqPair keys visited-pair memoization for valueEqualsCtx. Built from the
// underlying pointer/slice-header identity of two collection values that
// are mid-walk; re-encountering the same pair during recursion coinductively
// returns true, which collapses both true cycles and shared substructure
// (the latter is otherwise exponential when the same subtree is reachable
// through many parents — common in compiler IR graphs).
type eqPair struct{ a, b uintptr }

type eqCtx struct {
	visited map[eqPair]struct{}
}

func (c *eqCtx) seenOrMark(a, b vm.Value) bool {
	if c == nil {
		return false
	}
	pa, ok := valuePtr(a)
	if !ok {
		return false
	}
	pb, ok := valuePtr(b)
	if !ok {
		return false
	}
	key := eqPair{pa, pb}
	if c.visited == nil {
		c.visited = make(map[eqPair]struct{}, 8)
	}
	if _, seen := c.visited[key]; seen {
		return true
	}
	c.visited[key] = struct{}{}
	return false
}

// valuePtr extracts a stable identity uintptr for collection-shaped values.
// Pointer-receiver types yield the pointer; slice-backed ArrayVector yields
// the first element's address; Go maps yield the runtime hmap header. Used
// only as an opaque memoization key — never dereferenced. Returns false for
// scalars (they never need memoization; equality on them is O(1) anyway).
func valuePtr(v vm.Value) (uintptr, bool) {
	switch x := v.(type) {
	case vm.ArrayVector:
		if len(x) == 0 {
			return 0, false
		}
		return uintptr(unsafe.Pointer(&x[0])), true
	case vm.Map:
		if x == nil {
			return 0, false
		}
		return mapPtr(x), true
	case vm.Set:
		if x == nil {
			return 0, false
		}
		return setPtr(x), true
	case vm.PersistentVector:
		key := x.IdentityKey()
		return key, key != 0
	case *vm.PersistentMap:
		return uintptr(unsafe.Pointer(x)), true
	case *vm.PersistentSet:
		return uintptr(unsafe.Pointer(x)), true
	case *vm.SortedMap:
		return uintptr(unsafe.Pointer(x)), true
	case *vm.SortedSet:
		return uintptr(unsafe.Pointer(x)), true
	case *vm.List:
		return uintptr(unsafe.Pointer(x)), true
	case *vm.Cons:
		return uintptr(unsafe.Pointer(x)), true
	case *vm.LazySeq:
		return uintptr(unsafe.Pointer(x)), true
	}
	return 0, false
}

// mapPtr / setPtr return the opaque runtime identity of a Go map. The value is
// used only for identity comparisons and memoization; it is never dereferenced.
func mapPtr(m vm.Map) uintptr {
	return reflect.ValueOf(m).Pointer()
}

func setPtr(s vm.Set) uintptr {
	return reflect.ValueOf(s).Pointer()
}

type arrayVectorIdentity struct {
	data uintptr
	len  int
	cap  int
}

func arrayVectorIdentityOf(v vm.ArrayVector) arrayVectorIdentity {
	return arrayVectorIdentity{
		data: uintptr(unsafe.Pointer(unsafe.SliceData(v))),
		len:  len(v),
		cap:  cap(v),
	}
}

// identicalValue compares Go representations without falling back to deep
// equality. Comparable values retain Go's == behavior; slice- and map-backed
// runtime values use their complete representation identity.
func identicalValue(a, b vm.Value) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	av := reflect.ValueOf(a)
	bv := reflect.ValueOf(b)
	if av.Comparable() && bv.Comparable() {
		// Interface == on distinct dynamic types is false without comparing
		// values, so no separate type check is needed on this path.
		return a == b
	}
	if av.Type() != bv.Type() {
		return false
	}

	switch left := a.(type) {
	case vm.ArrayVector:
		return arrayVectorIdentityOf(left) == arrayVectorIdentityOf(b.(vm.ArrayVector))
	case vm.PersistentVector:
		return left.SameIdentity(b.(vm.PersistentVector))
	case vm.Map:
		return mapPtr(left) == mapPtr(b.(vm.Map))
	case vm.Set:
		return setPtr(left) == setPtr(b.(vm.Set))
	default:
		return false
	}
}

// identityEqShortCircuit decides equality without descending when the two
// values are demonstrably identical at the Go level: same comparable scalar,
// same backing slice, or same pointer. Returns (result, true) when it can
// decide, (_, false) otherwise. Never executes interface == on uncomparable
// underlying types — each arm pre-checks the dynamic type first.
func identityEqShortCircuit(a, b vm.Value) (bool, bool) {
	// Comparable scalars: interface == is safe and ~free.
	switch a.(type) {
	case vm.Int, vm.Float, vm.Boolean, vm.String, vm.Char, vm.Keyword, vm.Symbol:
		switch b.(type) {
		case vm.Int, vm.Float, vm.Boolean, vm.String, vm.Char, vm.Keyword, vm.Symbol:
			return a == b, true
		}
		return false, false
	}
	// Slice-backed: same backing array + same length ⇒ equal.
	if av, ok := a.(vm.ArrayVector); ok {
		bv, ok := b.(vm.ArrayVector)
		if !ok {
			return false, false
		}
		if len(av) != len(bv) {
			return false, true
		}
		if len(av) == 0 {
			return true, true
		}
		if &av[0] == &bv[0] {
			return true, true
		}
		return false, false
	}
	// Pointer-receiver collections + refs: pointer identity ⇒ equal.
	switch av := a.(type) {
	case *vm.PersistentVector:
		if bv, ok := b.(*vm.PersistentVector); ok && av == bv {
			return true, true
		}
	case *vm.PersistentMap:
		if bv, ok := b.(*vm.PersistentMap); ok && av == bv {
			return true, true
		}
	case *vm.PersistentSet:
		if bv, ok := b.(*vm.PersistentSet); ok && av == bv {
			return true, true
		}
	case *vm.SortedMap:
		if bv, ok := b.(*vm.SortedMap); ok && av == bv {
			return true, true
		}
	case *vm.SortedSet:
		if bv, ok := b.(*vm.SortedSet); ok && av == bv {
			return true, true
		}
	case *vm.List:
		if bv, ok := b.(*vm.List); ok && av == bv {
			return true, true
		}
	case *vm.BigInt:
		if bv, ok := b.(*vm.BigInt); ok && av == bv {
			return true, true
		}
	// Functions and refs: Clojure semantics are identity-equal anyway, so
	// pointer-compare here is the *right* answer, not just an approximation.
	case *vm.Func:
		if bv, ok := b.(*vm.Func); ok && av == bv {
			return true, true
		}
	case *vm.Closure:
		if bv, ok := b.(*vm.Closure); ok && av == bv {
			return true, true
		}
	case *vm.NativeFn:
		if bv, ok := b.(*vm.NativeFn); ok && av == bv {
			return true, true
		}
	case *vm.MultiArityFn:
		if bv, ok := b.(*vm.MultiArityFn); ok && av == bv {
			return true, true
		}
	case *vm.MultiFn:
		if bv, ok := b.(*vm.MultiFn); ok && av == bv {
			return true, true
		}
	case *vm.Atom:
		if bv, ok := b.(*vm.Atom); ok && av == bv {
			return true, true
		}
	case *vm.Var:
		if bv, ok := b.(*vm.Var); ok && av == bv {
			return true, true
		}
	}
	return false, false
}

// hashEqShortCircuit rejects two Hashable values whose cached hashes differ.
// Costs at most two cached-hash reads. Same idea as vm.valueEquiv at
// pkg/vm/hash.go:166, generalized to the main equality entry rather than
// only map-key equivalence.
//
// Skipped when both sides are sequence-like: let-go's hash protocol is not
// consistent across all sequence concrete types (e.g. ArrayVector hashes
// differently from EmptyList / PersistentVector), so a hash mismatch is
// not a sound rejection signal there. Clojure's equality treats `[]` and
// `'()` as equal regardless.
func hashEqShortCircuit(a, b vm.Value) (bool, bool) {
	if _, aSeq := a.(vm.Sequable); aSeq {
		if _, bSeq := b.(vm.Sequable); bSeq {
			return false, false
		}
	}
	ha, aOk := a.(vm.Hashable)
	if !aOk {
		return false, false
	}
	hb, bOk := b.(vm.Hashable)
	if !bOk {
		return false, false
	}
	if ha.Hash() != hb.Hash() {
		return false, true
	}
	return false, false
}

var nsRegistry map[string]*vm.Namespace

// nsMu protects concurrent access to nsRegistry and nsNeedsLoad
var nsMu sync.RWMutex

var (
	tapsMu sync.Mutex
	taps   []vm.Fn
)

// ClearTaps drops every registered tap fn. `add-tap` appends to a
// process-global slice with no automatic removal, so a test that taps
// without `remove-tap` (e.g. clojure-test-suite's taps.cljc) leaks its
// tap closure — and, because all of a compile pass's fns share one
// vm.Consts, the closure pins that whole constant pool. Re-running the
// suite in a loop (BenchmarkClojureTestSuite) thus accumulates ~one
// Consts pool per iteration. The bench calls this between iterations to
// keep that from growing unboundedly.
func ClearTaps() {
	tapsMu.Lock()
	taps = nil
	tapsMu.Unlock()
}

// asBytes returns the raw bytes of a String or a byte-array (an ArrayByte
// TypedArray) for the binary file/stream sinks (spit, write!). A let-go String
// already holds arbitrary bytes — read-bytes/read-file return one — but there was
// no way to *write* a byte-array's bytes: it would stringify to its #byte-array[…]
// repr. This is the inverse of the `bytes` coercion. ok is false for other values.
func asBytes(v vm.Value) ([]byte, bool) {
	switch c := v.(type) {
	case vm.String:
		return []byte(string(c)), true
	case *vm.TypedArray:
		if c.Kind() == vm.ArrayByte {
			return c.Unbox().([]byte), true
		}
	}
	return nil, false
}

// nsAliases maps alternative namespace names to canonical names.
// e.g. "clojure.core" → "core", "clojure.test" → "test", "clojure.string" → "string"
// Both names resolve to the same *Namespace object.
var nsAliases = map[string]string{
	"clojure.core":     "core",
	"clojure.test":     "test",
	"clojure.string":   "string",
	"clojure.set":      "set",
	"clojure.walk":     "walk",
	"clojure.edn":      "edn",
	"clojure.zip":      "zip",
	"clojure.data":     "data",
	"clojure.test.tap": "test.tap",
}

// resolveNSAlias returns the canonical name for a namespace.
func resolveNSAlias(name string) string {
	if canonical, ok := nsAliases[name]; ok {
		return canonical
	}
	return name
}

func externalNSName(name string) string {
	for alias, canonical := range nsAliases {
		if canonical == name {
			return alias
		}
	}
	return name
}

type NSLoader interface {
	Load(string) *vm.Namespace
}

// NSLoaderWithError optionally preserves loader failures for RequireNS while
// NSLoader retains its original Go API for embedders.
type NSLoaderWithError interface {
	LoadWithError(string) (*vm.Namespace, error)
}

var nsLoader NSLoader
var nsLoadErrors = map[string]error{}

func SetNSLoader(loader NSLoader) {
	nsLoader = loader
}

func GetNSLoader() NSLoader {
	return nsLoader
}

func init() {
	nsRegistry = make(map[string]*vm.Namespace)

	// Register global namespace lookup so qualified symbols (foo/x) work.
	// This callback is called on every qualified symbol resolution that misses
	// the cache. It must be cheap and must not trigger the loader—that only
	// happens in LookupOrRegisterNS.
	vm.SetNSLookup(func(name string) *vm.Namespace {
		return lookupNSCached(resolveNSAlias(name))
	})

	// Wire up ValueEquals for OP_EQ fast path in the VM
	vm.SetValueEquals(func(a, b vm.Value) bool {
		return valueEquals(a, b)
	})

	initTypeMappings()
	// installLangNS is called directly (not via the installers queue) so
	// CoreNS exists before any other installer that Refer's it (async,
	// io, math, term...) runs. Other installers register themselves via
	// their own init() into the installers slice; the actual iteration
	// happens from zz_run_installers.go::init which sorts last
	// alphabetically so every file has registered first.
	installLangNS()
	installNativeDirectNS()

	// Generated primitives self-register via the installer queue (see
	// zz_primitives_generated.go's init → RegisterInstaller), drained last by
	// zz_run_installers.go. registerBuiltinsModule() runs there too, AFTER the
	// drain, so builtin versions override the generated primitives (EPIC-012
	// seam). Shadow-warn suppression lives in the generated
	// RegisterGeneratedPrimitives body.
	// walk namespace is embedded via coreFS and will be loaded on demand
}

// registerBuiltinsModule registers pkg/rt/builtins as a native direct-call
// module for clojure.core. The descriptors are pure metadata (GoPkg/GoIdent
// strings), so rt does not import builtins here — only the AOT-generated tree
// imports it to emit `builtins.X(...)` direct calls. This is the seam that
// turns hot clojure.core primitives (list, vector, …) from allocating
// CachedVarFn trampolines into direct Go calls under -tags gogen_ir. The full
// clojure.core builtin set migrates here incrementally (EPIC-012); this is the
// first hot batch.
func registerBuiltinsModule() {
	RegisterNativeModule(&NativeModule{
		GoPkg:     "github.com/nooga/let-go/pkg/rt/builtins",
		Namespace: "clojure.core",
		Fns: map[string]NativeDirectFn{
			// `list` is handled by a lowering intrinsic (list-intrinsic-call-stmts):
			// it emits vm.EmptyList.Cons(…) directly, with no args-slice alloc — a
			// strictly better path than a variadic native call, so it is NOT
			// registered here.
			"vector":    {GoIdent: "Vector", Arity: 0, Variadic: true, ParamSpecs: []string{"vm.Value"}, ResultSpec: "vm.Value", NeedsError: true},
			"not":       {GoIdent: "Not", Arity: 1, ParamSpecs: []string{"vm.Value"}, ResultSpec: "vm.Value", NeedsError: true},
			"cons":      {GoIdent: "Cons", Arity: 2, ParamSpecs: []string{"vm.Value", "vm.Value"}, ResultSpec: "vm.Value", NeedsError: true},
			"contains?": {GoIdent: "Contains", Arity: 2, ParamSpecs: []string{"vm.Value", "vm.Value"}, ResultSpec: "vm.Value", NeedsError: true},
			"seq?":      {GoIdent: "IsSeq", Arity: 1, ParamSpecs: []string{"vm.Value"}, ResultSpec: "vm.Value", NeedsError: true},
			// Second hot batch, measured from the AOT-lowered ir tree: these were
			// the top remaining CachedVarFn trampolines with no direct path at all
			// (vec 127, hash-set 130, array-map 122 call sites).
			"vec":       {GoIdent: "Vec", Arity: 1, ParamSpecs: []string{"vm.Value"}, ResultSpec: "vm.Value", NeedsError: true},
			"hash-set":  {GoIdent: "HashSet", Arity: 0, Variadic: true, ParamSpecs: []string{"vm.Value"}, ResultSpec: "vm.Value", NeedsError: true},
			"array-map": {GoIdent: "ArrayMap", Arity: 0, Variadic: true, ParamSpecs: []string{"vm.Value"}, ResultSpec: "vm.Value", NeedsError: true},
			// Third hot batch: nth with vm.Value index parameter (avoiding type-coercion
			// bottleneck of the typed primitive). These are the index-access callsites
			// that currently fall back to trampolines due to proven numeric index types.
			// Registered with LgName: "nth" so the registry lookup finds them by name+arity.
			"nth@2": {GoIdent: "Nth", Arity: 2, LgName: "nth", ParamSpecs: []string{"vm.Value", "vm.Value"}, ResultSpec: "vm.Value", NeedsError: true},
			"nth@3": {GoIdent: "Nth3", Arity: 3, LgName: "nth", ParamSpecs: []string{"vm.Value", "vm.Value", "vm.Value"}, ResultSpec: "vm.Value", NeedsError: true},
		},
	})
}

func AllNSes() map[string]*vm.Namespace {
	nsMu.RLock()
	defer nsMu.RUnlock()
	result := make(map[string]*vm.Namespace)
	for k, v := range nsRegistry {
		result[k] = v
	}
	return result
}

// RemoveNS drops a namespace from the registry so a subsequent require/def
// materializes a FRESH Namespace (and fresh Vars). Test-isolation helper:
// vars are interned process-globally, so anything attached to them (e.g.
// watches added by a test) survives re-running a suite in the same process
// unless its namespaces are removed between runs.
func RemoveNS(name string) {
	canonical := resolveNSAlias(name)
	nsMu.Lock()
	delete(nsRegistry, canonical)
	delete(nsNeedsLoad, canonical)
	delete(bundleTable, canonical)
	delete(nsReferredOnly, canonical)
	nsMu.Unlock()
}

// FuzzyNamespacedSymbolLookup fuzzy-matches s (which may be ns-qualified) as
// a symbol prefix, resolving any ns segment against currentNS. Alongside the
// matches it returns namePrefix, the unqualified name segment of s that was
// actually matched against — callers that need to strip the typed prefix
// from a candidate (e.g. pkg/complete's REPL completer) should use this
// instead of independently re-splitting s, so the two derivations can't
// drift apart.
func FuzzyNamespacedSymbolLookup(currentNS *vm.Namespace, s vm.Symbol) (matches []vm.Symbol, namePrefix vm.Symbol) {
	sns, name, hasNS := s.NamespacedRaw()
	var ns *vm.Namespace
	if hasNS {
		nsMu.RLock()
		ns = nsRegistry[string(sns)]
		nsMu.RUnlock()
	} else {
		ns = currentNS
	}
	return vm.FuzzySymbolLookup(ns, name, true), name
}

func NS(name string) *vm.Namespace {
	return LookupOrRegisterNS(resolveNSAlias(name))
}

// RequireNS loads/materializes a namespace and reports an error if a loader
// is configured but the namespace could not be loaded. Returns nil namespace
// on error (no half-initialized placeholder is leaked).
func RequireNS(name string) (*vm.Namespace, error) {
	canonical := resolveNSAlias(name)
	ns := LookupOrRegisterNS(canonical)

	nsMu.RLock()
	needsLoad := nsNeedsLoad[canonical]
	loadErr := nsLoadErrors[canonical]
	nsMu.RUnlock()

	inBundle := bundleTableHas(canonical)
	if needsLoad && (nsLoader != nil || inBundle) {
		// Loader is configured but namespace still needs loading (load failed).
		// Back out the placeholder registration so retry is clean. A bundle's
		// namespace keeps its registration: the bundle's code refers to the
		// vars in it.
		nsMu.Lock()
		if !inBundle {
			delete(nsRegistry, canonical)
		}
		delete(nsLoadErrors, canonical)
		nsMu.Unlock()
		if loadErr != nil {
			return nil, loadErr
		}
		return nil, fmt.Errorf("unable to load namespace %s", name)
	}
	return ns, nil
}

func RegisterNS(namespace *vm.Namespace) *vm.Namespace {
	// Auto-refer CoreNS so user code can use clojure.core symbols (defn, def,
	// require, etc.) after switching into this namespace via (in-ns 'foo) —
	// matching JVM Clojure semantics. Skip when registering CoreNS itself, and
	// when CoreNS isn't installed yet (very early init).
	if CoreNS != nil && namespace != CoreNS {
		namespace.Refer(CoreNS, "", true)
	}
	// Auto-refer the lg baseline namespaces (let-go.core/types) alongside
	// clojure.core so unqualified lg-isms keep resolving. They are lowest-priority
	// baselines: an explicit (:require [lib :refer :all]) shadows them (see
	// Namespace.Lookup). Never refer'd into core or into themselves.
	referBaselines(namespace)

	nsMu.Lock()
	nsRegistry[resolveNSAlias(namespace.Name())] = namespace
	delete(nsReferredOnly, resolveNSAlias(namespace.Name()))
	nsMu.Unlock()

	return namespace
}

// nsNeedsLoad tracks namespaces that were pre-registered during bytecode
// decoding but still need their precompiled chunks executed.
var nsNeedsLoad = map[string]bool{}

// MarkNSNeedsLoad flags a namespace as needing on-demand loading even though
// it already exists in the registry (created during bytecode decoding).
func MarkNSNeedsLoad(name string) {
	nsMu.Lock()
	defer nsMu.Unlock()
	nsNeedsLoad[name] = true
}

// ClearNSNeedsLoad removes the needs-load flag — used after a namespace's
// precompiled chunk has been executed eagerly (hybrid native+bundled
// namespaces; see compiler.loadPrecompiledBundle).
func ClearNSNeedsLoad(name string) {
	nsMu.Lock()
	defer nsMu.Unlock()
	delete(nsNeedsLoad, name)
}

// NSNeedsLoad reports whether name is registered but still waiting for its
// precompiled chunk to run — the state LoadCoreBundle leaves every
// non-core, non-baseline bundled namespace in until it is required.
func NSNeedsLoad(name string) bool {
	nsMu.RLock()
	defer nsMu.RUnlock()
	return nsNeedsLoad[resolveNSAlias(name)]
}

// LookupNS returns a namespace if it exists, nil otherwise. Does not create.
// lookupNSCached returns a namespace from the registry without invoking the loader.
// Used by the VM's qualified symbol resolver to avoid triggering loads on every miss.
func lookupNSCached(name string) *vm.Namespace {
	nsMu.RLock()
	defer nsMu.RUnlock()
	return nsRegistry[name]
}

func LookupNS(name string) *vm.Namespace {
	nsMu.RLock()
	defer nsMu.RUnlock()
	return nsRegistry[resolveNSAlias(name)]
}

// DefNSBare creates and registers a minimal namespace (with CoreNS refer)
// without triggering the loader. Used during bytecode decoding to create
// var homes for not-yet-loaded namespaces.
func DefNSBare(name string) *vm.Namespace {
	name = resolveNSAlias(name)
	nsMu.RLock()
	if e := nsRegistry[name]; e != nil {
		nsMu.RUnlock()
		return e
	}
	nsMu.RUnlock()

	ns := vm.NewNamespace(name)
	if CoreNS != nil {
		ns.Refer(CoreNS, "", true)
	}
	// Auto-refer the lg baseline namespaces (let-go.core/types); a freshly-created
	// user ns is never a baseline. (purify-clojure-core ②)
	referBaselines(ns)

	nsMu.Lock()
	nsRegistry[name] = ns
	nsMu.Unlock()

	return ns
}

// nsReferredOnly holds the namespaces decoded code created only by referring
// to them: registered so their vars have a home, but never run. load-bundle
// counts them as not loaded, so a later bundle that holds one still runs it.
// An in-ns, a loader, or an explicit registration defines the namespace and
// drops it from the set. Guarded by nsMu.
var nsReferredOnly = map[string]bool{}

// defNSReferred is DefNSBare for a namespace decoded code refers to: one it
// creates is recorded as referred only.
func defNSReferred(name string) *vm.Namespace {
	name = resolveNSAlias(name)
	nsMu.RLock()
	e := nsRegistry[name]
	nsMu.RUnlock()
	if e != nil {
		return e
	}
	ns := DefNSBare(name)
	nsMu.Lock()
	nsReferredOnly[name] = true
	nsMu.Unlock()
	return ns
}

// markNSDefined records that something ran name's definition.
func markNSDefined(name string) {
	nsMu.Lock()
	delete(nsReferredOnly, resolveNSAlias(name))
	nsMu.Unlock()
}

func LookupOrRegisterNS(name string) *vm.Namespace {
	nsMu.RLock()
	e := nsRegistry[name]
	needsLoad := nsNeedsLoad[name]
	nsMu.RUnlock()

	// If namespace exists and doesn't need loading, return it
	if e != nil && !needsLoad {
		return e
	}

	// A namespace a loaded bundle left deferred runs from that bundle, before
	// and regardless of any loader.
	if needsLoad && bundleTableHas(name) {
		loadedNS, _, loadErr := loadFromBundleTable(name)
		nsMu.Lock()
		if loadErr == nil {
			delete(nsLoadErrors, name)
		} else {
			nsLoadErrors[name] = loadErr
		}
		nsMu.Unlock()
		if loadedNS != nil {
			return loadedNS
		}
		if loadErr != nil {
			return DefNSBare(name)
		}
	}

	// Try to load if: (a) namespace exists but needs loading, or (b) loader is configured
	if nsLoader != nil && (needsLoad || e == nil) {
		// Mark that we're attempting load to prevent re-entrancy
		nsMu.Lock()
		wasMarked := nsNeedsLoad[name]
		delete(nsNeedsLoad, name)
		nsMu.Unlock()

		var loadedNS *vm.Namespace
		var loadErr error
		if loader, ok := nsLoader.(NSLoaderWithError); ok {
			loadedNS, loadErr = loader.LoadWithError(name)
		} else {
			loadedNS = nsLoader.Load(name)
		}
		nsMu.Lock()
		if loadErr == nil {
			delete(nsLoadErrors, name)
		} else {
			nsLoadErrors[name] = loadErr
		}
		nsMu.Unlock()
		if loadedNS != nil {
			nsMu.Lock()
			nsRegistry[name] = loadedNS
			delete(nsReferredOnly, name)
			nsMu.Unlock()
			// The load re-ran the namespace's bootstrap Lisp defs, which
			// overwrite any generated native adapters Def'd at init
			// (e.g. clojure.string/upper-case) — restore them.
			reapplyGeneratedPrimitives(name, loadedNS)
			return loadedNS
		}
		if loadErr != nil {
			nsMu.Lock()
			nsNeedsLoad[name] = true
			nsMu.Unlock()
		}

		// Loader returned nil. Check if in-ns side-effected the registry.
		nsMu.RLock()
		if e := nsRegistry[name]; e != nil {
			nsMu.RUnlock()
			return e
		}
		nsMu.RUnlock()

		// Loader failed. Mark for retry if this namespace needed loading.
		if wasMarked || e == nil {
			nsMu.Lock()
			nsNeedsLoad[name] = true
			nsMu.Unlock()
		}
	}

	// No loader, or loader didn't produce a namespace. Create/return placeholder.
	nsMu.RLock()
	if e := nsRegistry[name]; e != nil {
		nsMu.RUnlock()
		return e
	}
	nsMu.RUnlock()

	ns := vm.NewNamespace(name)
	if CoreNS != nil {
		ns.Refer(CoreNS, "", true)
	}
	// Auto-refer the lg baseline namespaces (let-go.core/types); a freshly-created
	// user ns is never a baseline. (purify-clojure-core ②)
	referBaselines(ns)

	nsMu.Lock()
	nsRegistry[name] = ns
	nsMu.Unlock()

	return ns
}

func LookupOrRegisterNSNoLoad(name string) *vm.Namespace {
	// Resolve the alias BEFORE touching the registry, as the loading callers do.
	// Without this, LookupOrRegisterNSNoLoad("clojure.core") registers a DISTINCT
	// "clojure.core" namespace instead of returning the canonical "core" — so the
	// generated primitive registrar (RegisterGeneratedPrimitives, which calls this
	// with "clojure.core"/"clojure.string"/…) Defs into the wrong namespace,
	// invisible to core.lg's own bootstrap compile. Hand-registered primitives
	// hid this by also Def'ing into the canonical ns via installLangNS; a primitive
	// hoisted to //lg:native has ONLY the generated registration, so it must land
	// in the canonical namespace to resolve.
	canonical := resolveNSAlias(name)
	aliased := canonical != name
	name = canonical
	nsMu.RLock()
	e := nsRegistry[name]
	nsMu.RUnlock()

	if e != nil {
		return e
	}

	ns := vm.NewNamespace(name)
	if CoreNS != nil {
		ns.Refer(CoreNS, "", true)
	}
	// Auto-refer the lg baseline namespaces (let-go.core/types); a freshly-created
	// user ns is never a baseline. (purify-clojure-core ②)
	referBaselines(ns)

	nsMu.Lock()
	nsRegistry[name] = ns
	nsMu.Unlock()

	// If we just PRE-CREATED a canonical ns from an alias (e.g. clojure.string →
	// string) to home a generated native, its .lg source has NOT run — only the
	// native being registered now exists. Flag it needs-load so a later
	// (require 'clojure.string) still executes the .lg defns (join, split, …)
	// instead of short-circuiting on this native-only ns in LookupOrRegisterNS.
	// Core is exempt: it is installed eagerly (installLangNS) before any generated
	// registrar runs, so it never reaches this newly-created branch.
	if aliased {
		MarkNSNeedsLoad(name)
	}

	return ns
}

//go:embed core/core.lg
var CoreSrc string

const NameCoreNS = "core"

// NameLetGoCoreNS is the home for lg-specific extras that are not part of the
// portable Clojure surface (clojure ∪ bb) — e.g. gt/lt/ge/le. It is auto-refer'd
// alongside clojure.core so unqualified use keeps resolving, while clojure.core
// itself stays a faithful Clojure surface. See openspec/changes/purify-clojure-core.
const NameLetGoCoreNS = "let-go.core"

// NameLetGoTypesNS is a focused namespace for lg-specific type predicates
// (array?, bigint?, range?, …) that are not part of the portable Clojure surface
// but should stay visible. Auto-refer'd as a baseline like let-go.core.
const NameLetGoTypesNS = "let-go.types"

var CoreNS *vm.Namespace

// lgBaselineNSs holds the lg-specific extra namespaces (let-go.core, let-go.types)
// auto-refer'd alongside clojure.core once created. Registered as resolution
// baselines with the vm so an explicit :refer shadows them.
var lgBaselineNSs []*vm.Namespace

// registerBaselineNS registers ns as an lg auto-refer'd resolution baseline.
func registerBaselineNS(ns *vm.Namespace) {
	lgBaselineNSs = append(lgBaselineNSs, ns)
	vm.AddBaselineNamespace(ns)
}

// LgBaselineNSNames lists the lg baseline namespace names (auto-refer'd extras).
// The boot loader runs their bundle chunks eagerly — they are never explicitly
// required, so on-demand loading would never fire.
func LgBaselineNSNames() []string {
	return []string{NameLetGoCoreNS, NameLetGoTypesNS}
}

// referBaselines auto-refers every lg baseline namespace (let-go.core,
// let-go.types, …) into ns, so unqualified lg-isms resolve. clojure.core is
// deliberately excluded — it must not depend on the extras namespaces. Baselines
// are lowest-priority in Namespace.Lookup, so an explicit :refer shadows them.
func referBaselines(ns *vm.Namespace) {
	if ns == CoreNS {
		return
	}
	for _, b := range lgBaselineNSs {
		if ns != b {
			ns.Refer(b, "", true)
		}
	}
}

var CurrentNS *vm.Var

// gensymID backs gensym. Atomic so concurrent gensym calls (e.g. lowering
// namespaces' defns in parallel) don't race the counter. Single-threaded
// the sequence is unchanged.
var gensymID atomic.Int64

func nextID() int {
	return int(gensymID.Add(1))
}

// mapLike is any map type with Lookup + Counted + Sequable
type mapLike interface {
	vm.Lookup
	vm.Counted
	vm.Sequable
}

// setLike is any set type with Contains + Counted + Sequable
type setLike interface {
	vm.Keyed
	vm.Counted
	vm.Sequable
}

// sentinel is a unique Value used to detect missing keys.
var sentinel vm.Value = vm.Symbol("__sentinel__")

func mapEquals(a, b mapLike) bool {
	if a.RawCount() != b.RawCount() {
		return false
	}
	seq := a.Seq()
	for seq != nil && seq != vm.EmptyList {
		entry := seq.First()
		if k, v, ok := mapEntryKV(entry); ok {
			bv := b.ValueAtOr(k, sentinel)
			if bv == sentinel {
				return false
			}
			if !valueEquals(v, bv) {
				return false
			}
		}
		seq = seq.Next()
	}
	return true
}

func setEquals(a, b setLike) bool {
	if a.RawCount() != b.RawCount() {
		return false
	}
	seq := a.Seq()
	for seq != nil && seq != vm.EmptyList {
		if b.Contains(seq.First()) == vm.FALSE {
			return false
		}
		seq = seq.Next()
	}
	return true
}

func isMapType(v vm.Value) bool {
	switch v.(type) {
	case vm.Map, *vm.PersistentMap, *vm.SortedMap, *vm.TransientMap:
		return true
	}
	return false
}

// conjTakesEntries reports whether conj onto coll takes map entries, so that
// anything else is an error, as in Clojure. A record is one, though it is not
// a map type elsewhere.
func conjTakesEntries(coll vm.Value) bool {
	if _, ok := coll.(*vm.Record); ok {
		return true
	}
	return isMapType(coll)
}

func canConjMapEntry(v vm.Value) bool {
	if conjTakesEntries(v) {
		return true
	}
	if _, _, ok := vm.MapEntryKV(v); ok {
		return true
	}
	switch pv := v.(type) {
	case vm.PersistentVector:
		return pv.RawCount() == 2
	}
	return false
}

func isSetType(v vm.Value) bool {
	switch v.(type) {
	case vm.Set, *vm.PersistentSet, *vm.SortedSet:
		return true
	}
	return false
}

// crossMapEquals compares two map-like values of potentially different types.
func crossMapEquals(a, b vm.Value) bool {
	// Get count and lookup for both sides
	ac, al := mapCountAndLookup(a)
	bc, bl := mapCountAndLookup(b)
	if ac != bc || al == nil || bl == nil {
		return false
	}
	// Iterate a's entries and check b
	iterateMap(a, func(k, v vm.Value) bool {
		bv := bl.ValueAtOr(k, sentinel)
		if bv == sentinel || !valueEquals(v, bv) {
			ac = -1 // signal mismatch
			return false
		}
		return true
	})
	return ac >= 0
}

func mapCountAndLookup(v vm.Value) (int, vm.Lookup) {
	switch m := v.(type) {
	case vm.Map:
		return len(m), m
	case *vm.PersistentMap:
		return m.RawCount(), m
	case *vm.SortedMap:
		return m.RawCount(), m
	}
	return -1, nil
}

func iterateMap(v vm.Value, f func(k, v vm.Value) bool) {
	switch m := v.(type) {
	case vm.Map:
		for k, val := range m {
			if !f(k, val) {
				return
			}
		}
	case vm.Sequable:
		seq := m.Seq()
		for seq != nil && seq != vm.EmptyList {
			entry := seq.First()
			if k, v, ok := mapEntryKV(entry); ok {
				if !f(k, v) {
					return
				}
			}
			seq = seq.Next()
		}
	}
}

func mapEntryKV(entry vm.Value) (vm.Value, vm.Value, bool) {
	return vm.MapEntryKV(entry)
}

// crossSetEquals compares two set-like values of potentially different types.
func crossSetEquals(a, b vm.Value) bool {
	ac := setCount(a)
	bc := setCount(b)
	if ac != bc {
		return false
	}
	bk := asKeyed(b)
	if bk == nil {
		return false
	}
	match := true
	iterateSet(a, func(v vm.Value) bool {
		if bk.Contains(v) == vm.FALSE {
			match = false
			return false
		}
		return true
	})
	return match
}

func setCount(v vm.Value) int {
	switch s := v.(type) {
	case vm.Set:
		return len(s)
	case *vm.PersistentSet:
		return s.RawCount()
	case *vm.SortedSet:
		return s.RawCount()
	}
	return -1
}

func asKeyed(v vm.Value) vm.Keyed {
	if k, ok := v.(vm.Keyed); ok {
		return k
	}
	return nil
}

func iterateSet(v vm.Value, f func(vm.Value) bool) {
	switch s := v.(type) {
	case vm.Set:
		for k := range s {
			if !f(k) {
				return
			}
		}
	case vm.Sequable:
		seq := s.Seq()
		for seq != nil && seq != vm.EmptyList {
			if !f(seq.First()) {
				return
			}
			seq = seq.Next()
		}
	}
}

// valueEquals performs deep equality comparison for Clojure semantics.
//
// Adds three layers of early-exit before the structural walk:
//   - nil-pair fast path (preserved from original)
//   - identityEqShortCircuit: same scalar, same backing slice, same pointer
//   - hashEqShortCircuit: Hashable pair with mismatched cached hashes ⇒ false
//
// The recursive walk is delegated to valueEqualsCtx, which threads a
// visited-pair set so shared substructure and cycles collapse to O(N)
// instead of exponential. The motivating workload was compiler IR graphs
// where the same subtree is reachable through many parents.
func valueEquals(a, b vm.Value) bool {
	if isNilValue(a) && isNilValue(b) {
		return true
	}
	if isNilValue(a) || isNilValue(b) {
		return false
	}
	if r, decided := identityEqShortCircuit(a, b); decided {
		return r
	}
	if r, decided := hashEqShortCircuit(a, b); decided {
		return r
	}
	return valueEqualsCtx(a, b, &eqCtx{})
}

// valueEqualsCtx is the recursive workhorse. When ctx is non-nil it tracks
// (a,b) pointer pairs seen mid-walk so shared substructure and cycles don't
// blow up. Callers with no need for memoization (e.g. internal helpers
// recursing into freshly-allocated subvalues) may pass nil.
func valueEqualsCtx(a, b vm.Value, ctx *eqCtx) bool {
	if vm.IsNumber(a) && vm.IsNumber(b) {
		return vm.NumEq(a, b)
	}
	switch av := a.(type) {
	case *vm.Range:
		if av == b {
			return true
		}
	case *vm.InfiniteRange:
		if av == b {
			return true
		}
	}

	// Allow cross-type comparison for numbers and vectors
	if a.Type() != b.Type() {
		if vm.IsNumber(a) && vm.IsNumber(b) {
			return vm.NumEq(a, b)
		}
		// Cross-type vector equality (ArrayVector vs PersistentVector)
		if eq, ok := a.(interface{ Equals(vm.Value) bool }); ok {
			if eq.Equals(b) {
				return true
			}
		}
		if eq, ok := b.(interface{ Equals(vm.Value) bool }); ok {
			if eq.Equals(a) {
				return true
			}
		}
		// Cross-type sequential equality: compare any two seq-like
		// values element-by-element (lists, vectors, cons, lazy seqs,
		// ranges — but not maps or sets).
		if isSequentialType(a) && isSequentialType(b) {
			as := toSeq(a)
			bs := toSeq(b)
			for as != nil && bs != nil {
				if !valueEqualsCtx(as.First(), bs.First(), ctx) {
					return false
				}
				as, bs = as.Next(), bs.Next()
			}
			return as == nil && bs == nil
		}
		// Cross-type map equality (SortedMap vs Map vs PersistentMap)
		if isMapType(a) && isMapType(b) {
			return crossMapEquals(a, b)
		}
		// Cross-type set equality (SortedSet vs Set vs PersistentSet)
		if isSetType(a) && isSetType(b) {
			return crossSetEquals(a, b)
		}
		return false
	}

	// Handle collections specially
	switch av := a.(type) {
	case vm.ArrayVector:
		bv, ok := b.(vm.ArrayVector)
		if !ok {
			// Could be PersistentVector — use Equals
			if eq, ok2 := a.(interface{ Equals(vm.Value) bool }); ok2 {
				return eq.Equals(b)
			}
			return false
		}
		if len(av) != len(bv) {
			return false
		}
		if len(av) > 0 && &av[0] == &bv[0] {
			return true
		}
		if ctx.seenOrMark(a, b) {
			return true
		}
		for i := range av {
			if !nilListEquivalent(av[i], bv[i]) && !valueEqualsCtx(av[i], bv[i], ctx) {
				return false
			}
		}
		return true
	case *vm.List:
		// b could be any Seq-like type (List, Cons, ArrayVectorSeq, etc.)
		if av == vm.EmptyList {
			if bl, ok := b.(*vm.List); ok {
				return bl == vm.EmptyList || bl.RawCount() == 0
			}
			if isSequentialType(b) {
				return toSeq(b) == nil
			}
			return false
		}
		if bl, ok := b.(*vm.List); ok && bl == vm.EmptyList {
			return false
		}
		bs, ok := b.(vm.Seq)
		if !ok {
			return false
		}
		if ctx.seenOrMark(a, b) {
			return true
		}
		as := vm.Seq(av)
		for as != nil && bs != nil {
			if !listElementEquals(as.First(), bs.First()) {
				return false
			}
			as, bs = as.Next(), bs.Next()
		}
		return as == nil && bs == nil
	case vm.Map:
		if bm, ok := b.(vm.Map); ok {
			if len(av) != len(bm) {
				return false
			}
			if ctx.seenOrMark(a, b) {
				return true
			}
			for k, v := range av {
				bv, ok := bm[k]
				if !ok || !valueEqualsCtx(v, bv, ctx) {
					return false
				}
			}
			return true
		}
		// Cross-type: vm.Map vs SortedMap/PersistentMap
		if bm, ok := b.(mapLike); ok {
			if len(av) != bm.RawCount() {
				return false
			}
			for k, v := range av {
				bv := bm.ValueAtOr(k, sentinel)
				if bv == sentinel || !valueEqualsCtx(v, bv, ctx) {
					return false
				}
			}
			return true
		}
		return false
	case *vm.PersistentMap:
		if bm, ok := b.(*vm.PersistentMap); ok {
			return av.Equals(bm)
		}
		if bm, ok := b.(*vm.SortedMap); ok {
			return mapEquals(av, bm)
		}
		return false
	case *vm.SortedMap:
		if bm, ok := b.(*vm.SortedMap); ok {
			return mapEquals(av, bm)
		}
		if bm, ok := b.(*vm.PersistentMap); ok {
			return mapEquals(av, bm)
		}
		if bm, ok := b.(vm.Map); ok {
			if av.RawCount() != len(bm) {
				return false
			}
			for k, v := range bm {
				sv := av.ValueAtOr(k, sentinel)
				if sv == sentinel || !valueEqualsCtx(v, sv, ctx) {
					return false
				}
			}
			return true
		}
		return false
	case vm.Set:
		bs := b.(vm.Set)
		if len(av) != len(bs) {
			return false
		}
		for k := range av {
			if _, ok := bs[k]; !ok {
				return false
			}
		}
		return true
	case *vm.PersistentSet:
		if bs, ok := b.(*vm.PersistentSet); ok {
			return setEquals(av, bs)
		}
		if bs, ok := b.(*vm.SortedSet); ok {
			return setEquals(av, bs)
		}
		return false
	case *vm.SortedSet:
		if bs, ok := b.(*vm.SortedSet); ok {
			return setEquals(av, bs)
		}
		if bs, ok := b.(*vm.PersistentSet); ok {
			return setEquals(av, bs)
		}
		return false
	case *vm.BigInt:
		if bv, ok := b.(*vm.BigInt); ok {
			return av.Equals(bv)
		}
		return false
	default:
		// Try Equals interface for types that implement it (PersistentVector, etc.)
		if eq, ok := a.(interface{ Equals(vm.Value) bool }); ok {
			return eq.Equals(b)
		}
		// Same-type seq comparison (Range, Cons, LazySeq, etc.)
		if isSequentialType(a) && isSequentialType(b) {
			as := toSeq(a)
			bs := toSeq(b)
			for as != nil && bs != nil {
				if !valueEqualsCtx(as.First(), bs.First(), ctx) {
					return false
				}
				as, bs = as.Next(), bs.Next()
			}
			return as == nil && bs == nil
		}
		return a == b
	}
}

func isNilValue(v vm.Value) bool {
	return v == nil || v == vm.NIL
}

// strReplaceCallback adapts a let-go replacement fn to the Go callback used by
// (*vm.Regex).ReplaceAllFunc. Per clojure.string/replace semantics, the fn is
// called with the whole match (a String) when the pattern has no capture
// groups, or a vector [whole g1 g2 ...] when it does (nil for groups that did
// not participate). The fn must return a String.
func strReplaceCallback(fn vm.Fn) func(groups []string, present []bool) (string, error) {
	return func(groups []string, present []bool) (string, error) {
		var arg vm.Value
		if len(groups) <= 1 {
			arg = vm.String(groups[0])
		} else {
			elems := make([]vm.Value, len(groups))
			for i := range groups {
				if present[i] {
					elems[i] = vm.String(groups[i])
				} else {
					elems[i] = vm.NIL
				}
			}
			arg = vm.NewArrayVector(elems)
		}
		res, err := fn.Invoke([]vm.Value{arg})
		if err != nil {
			return "", err
		}
		rs, ok := res.(vm.String)
		if !ok {
			return "", fmt.Errorf("str-replace replacement function must return a String")
		}
		return string(rs), nil
	}
}

// literalReplaceFn implements (str/replace s "lit" fn): a literal match with a
// function replacement, called with the matched substring for each occurrence.
func literalReplaceFn(lit, s string, fn vm.Fn, first bool) (vm.Value, error) {
	if lit == "" {
		return vm.String(s), nil
	}
	cb := strReplaceCallback(fn)
	var b strings.Builder
	for {
		idx := strings.Index(s, lit)
		if idx < 0 {
			b.WriteString(s)
			break
		}
		b.WriteString(s[:idx])
		rep, err := cb([]string{lit}, []bool{true})
		if err != nil {
			return vm.NIL, err
		}
		b.WriteString(rep)
		s = s[idx+len(lit):]
		if first {
			b.WriteString(s)
			break
		}
	}
	return vm.String(b.String()), nil
}

func isNaNValue(v vm.Value) bool {
	if f, ok := v.(vm.Float); ok {
		return math.IsNaN(float64(f))
	}
	if f, ok := v.(vm.Float32); ok {
		return math.IsNaN(float64(f))
	}
	return false
}

func listElementEquals(a, b vm.Value) bool {
	if isNaNValue(a) && isNaNValue(b) {
		return true
	}
	return valueEquals(a, b)
}

func nilListEquivalent(a, b vm.Value) bool {
	return (a == vm.NIL && b == vm.EmptyList) || (a == vm.EmptyList && b == vm.NIL)
}

// isSequentialType returns true for types that participate in cross-type
// sequential equality (lists, vectors, cons, lazy seqs, ranges — not maps/sets).
func isSequentialType(v vm.Value) bool {
	if _, ok := v.(vm.String); ok {
		return false
	}
	switch v.(type) {
	case vm.ArrayVector, vm.PersistentVector, *vm.PersistentVector, *vm.List, *vm.Cons, *vm.LazySeq, *vm.PersistentQueue:
		return true
	case *vm.PersistentMap, vm.Map, *vm.PersistentSet, vm.Set, *vm.SortedMap, *vm.SortedSet:
		return false
	}
	// Range and other Seq implementations
	_, isSeq := v.(vm.Seq)
	return isSeq
}

// toSeq converts a sequential value to a Seq for element-by-element comparison.
func toSeq(v vm.Value) vm.Seq {
	if v == vm.NIL || v == vm.EmptyList {
		return nil
	}
	if ls, ok := v.(*vm.LazySeq); ok {
		// Resolve() returns nil (never EmptyList) for an empty lazy seq.
		return ls.Resolve()
	}
	if c, ok := v.(*vm.Cons); ok {
		// Counting a cons would force its tail before comparing the head.
		return c
	}
	if c, ok := v.(vm.Counted); ok && c.RawCount() == 0 {
		return nil
	}
	if sq, ok := v.(vm.Sequable); ok {
		s := sq.Seq()
		if s == vm.EmptyList {
			return nil
		}
		return s
	}
	if s, ok := v.(vm.Seq); ok {
		return s
	}
	return nil
}

func seqOf(v vm.Value) (vm.Seq, error) {
	if v == vm.NIL {
		return nil, nil
	}
	if v == vm.EmptyList {
		return nil, nil
	}
	// For concrete collections (not LazySeq), prefer Sequable.Seq() which
	// produces a stable seq view (e.g. MapSeq with cached entries).
	// For LazySeq, return it directly — callers that iterate must
	// handle empty lazy seqs by checking First()/Next() properly.
	if _, isLazy := v.(*vm.LazySeq); !isLazy {
		if sq, ok := v.(vm.Sequable); ok {
			s := sq.Seq()
			if s == nil || s == vm.EmptyList {
				return nil, nil
			}
			return s, nil
		}
	}
	if s, ok := v.(vm.Seq); ok {
		return s, nil
	}
	return nil, fmt.Errorf("don't know how to create ISeq from %s", v.Type())
}

// forceSeq fully resolves a LazySeq chain to a concrete seq (or nil if empty).
// Non-LazySeq inputs pass through unchanged.
func forceSeq(s vm.Seq) vm.Seq {
	if s == nil {
		return nil
	}
	if ls, ok := s.(*vm.LazySeq); ok {
		return ls.Resolve()
	}
	return s
}

func appendSeqValues(dst []vm.Value, s vm.Seq) []vm.Value {
	for s != nil {
		if cs, ok := vm.AsChunkedSeq(s); ok {
			c := cs.ChunkedFirst()
			n := c.ChunkCount()
			for i := 0; i < n; i++ {
				dst = append(dst, c.Nth(i))
			}
			s = cs.ChunkedNext()
			continue
		}
		dst = append(dst, s.First())
		s = s.Next()
	}
	return dst
}

func nthInSeq(s vm.Seq, n int) (vm.Value, bool) {
	for i := 0; s != nil; i++ {
		if cs, ok := vm.AsChunkedSeq(s); ok {
			c := cs.ChunkedFirst()
			nc := c.ChunkCount()
			if n < i+nc {
				return c.Nth(n - i), true
			}
			i += nc - 1
			s = cs.ChunkedNext()
			continue
		}
		if i == n {
			return s.First(), true
		}
		s = s.Next()
	}
	return vm.NIL, false
}

func emptyLazySeq() vm.Seq {
	thunk, _ := vm.NativeFnType.Wrap(func(_ []vm.Value) (vm.Value, error) {
		return vm.NIL, nil
	})
	return vm.NewLazySeq(thunk.(vm.Fn))
}

func mapLazy1(f vm.Fn, s vm.Seq) vm.Seq {
	if s == nil {
		return nil
	}
	captured := s
	thunk, _ := vm.NativeFnType.Wrap(func(_ []vm.Value) (vm.Value, error) {
		// Force the captured seq before reading First(): a LazySeq that
		// resolves to empty must produce EmptyList, not f(nil).
		head := forceSeq(captured)
		if head == nil {
			return vm.EmptyList, nil
		}
		// Chunked fast path: if the input exposes a chunk, apply f across
		// the whole chunk into a ChunkBuffer and emit a ChunkedCons. This
		// preserves chunked-ness through map so pmap (and any other
		// downstream chunk-aware consumer) sees bursts of work rather
		// than element-at-a-time realization.
		if cs, ok := vm.AsChunkedSeq(head); ok {
			c := cs.ChunkedFirst()
			n := c.ChunkCount()
			buf := vm.NewChunkBuffer(n)
			for i := 0; i < n; i++ {
				v, err := f.Invoke([]vm.Value{c.Nth(i)})
				if err != nil {
					return vm.NIL, err
				}
				buf.Append(v)
			}
			more := cs.ChunkedNext()
			tail := mapLazy1(f, more)
			return vm.ConsChunk(buf.Chunk(), tail), nil
		}
		v, err := f.Invoke([]vm.Value{head.First()})
		if err != nil {
			return vm.NIL, err
		}
		rest := head.Next()
		tail := mapLazy1(f, rest)
		if tail == nil {
			return vm.EmptyList.Cons(v), nil
		}
		return vm.NewCons(v, tail), nil
	})
	return vm.NewLazySeq(thunk.(vm.Fn))
}

// chunkedHeads returns the chunked view of every head if and only if all of
// them expose one. Used to decide whether the multi-coll map path can take
// the chunked fast path; falls back to element-wise when any input is not
// chunked.
func chunkedHeads(heads []vm.Seq) ([]vm.IChunkedSeq, bool) {
	out := make([]vm.IChunkedSeq, len(heads))
	for i, h := range heads {
		cs, ok := vm.AsChunkedSeq(h)
		if !ok {
			return nil, false
		}
		out[i] = cs
	}
	return out, true
}

func mapLazyN(f vm.Fn, seqs []vm.Seq) vm.Seq {
	for _, s := range seqs {
		if s == nil {
			return nil
		}
	}
	captured := make([]vm.Seq, len(seqs))
	copy(captured, seqs)
	thunk, _ := vm.NativeFnType.Wrap(func(_ []vm.Value) (vm.Value, error) {
		// Force every captured seq before reading First(); if any is empty,
		// the whole multi-coll map ends.
		heads := make([]vm.Seq, len(captured))
		for i, s := range captured {
			h := forceSeq(s)
			if h == nil {
				return vm.EmptyList, nil
			}
			heads[i] = h
		}
		// Chunked fast path: requires every input to be chunked. Bulk-apply
		// over min(ChunkCount()) elements; the next batch picks up where
		// each input left off via ChunkedMore + DropFirst.
		if css, ok := chunkedHeads(heads); ok {
			chunks := make([]vm.IChunk, len(css))
			minN := -1
			for i, cs := range css {
				chunks[i] = cs.ChunkedFirst()
				if minN < 0 || chunks[i].ChunkCount() < minN {
					minN = chunks[i].ChunkCount()
				}
			}
			buf := vm.NewChunkBuffer(minN)
			fargs := make([]vm.Value, len(chunks))
			for j := 0; j < minN; j++ {
				for i, c := range chunks {
					fargs[i] = c.Nth(j)
				}
				v, err := f.Invoke(fargs)
				if err != nil {
					return vm.NIL, err
				}
				buf.Append(v)
			}
			// Advance each input by minN. If a chunk had more than minN
			// elements remaining, leave the residual as a ChunkedCons of
			// (chunk.dropN, ChunkedMore); otherwise just ChunkedMore.
			nexts := make([]vm.Seq, len(css))
			for i, cs := range css {
				c := chunks[i]
				if c.ChunkCount() > minN {
					d := c
					for k := 0; k < minN; k++ {
						d = d.DropFirst()
					}
					nexts[i] = vm.ConsChunk(d, cs.ChunkedMore())
				} else {
					nexts[i] = cs.ChunkedNext()
				}
			}
			tail := mapLazyN(f, nexts)
			return vm.ConsChunk(buf.Chunk(), tail), nil
		}
		fargs := make([]vm.Value, len(heads))
		nexts := make([]vm.Seq, len(heads))
		for i, s := range heads {
			fargs[i] = s.First()
			nexts[i] = s.Next()
		}
		v, err := f.Invoke(fargs)
		if err != nil {
			return vm.NIL, err
		}
		tail := mapLazyN(f, nexts)
		if tail == nil {
			return vm.EmptyList.Cons(v), nil
		}
		return vm.NewCons(v, tail), nil
	})
	return vm.NewLazySeq(thunk.(vm.Fn))
}

func fnComparator(comp vm.Fn) vm.Comparator {
	return func(a, b vm.Value) (int, error) {
		r, err := comp.Invoke([]vm.Value{a, b})
		if err != nil {
			return 0, err
		}
		if br, ok := r.(vm.Boolean); ok {
			if bool(br) {
				return -1, nil
			}
			r, err = comp.Invoke([]vm.Value{b, a})
			if err != nil {
				return 0, err
			}
			if reverse, ok := r.(vm.Boolean); ok && bool(reverse) {
				return 1, nil
			}
			return 0, nil
		}
		n, ok := vm.ToInt(r)
		if !ok {
			return 0, fmt.Errorf("comparator returned non-numeric value %s", r.Type().Name())
		}
		switch {
		case n < 0:
			return -1, nil
		case n > 0:
			return 1, nil
		default:
			return 0, nil
		}
	}
}

// hostMethods backs the pluggable host-method-dispatch seam: a (type, method)
// registry consulted by the `.`-form when a value has no native method of that
// name. Mirrors the pluggable NSLoader — core ships the seam; callers (e.g. a
// library-compat module) register the specific method names they need, rather
// than baking a general reflective bridge into core.
var (
	hostMethodsMu sync.RWMutex
	hostMethods   = map[vm.ValueType]map[vm.Symbol]vm.Fn{}
)

// hostClasses backs host-class resolution: a bare class symbol used as a
// value (e.g. `java.util.Map`, `CharSequence` in `(instance? java.util.Map x)`)
// resolves to a registered let-go value (typically a type). Like the
// host-method seam, core ships the lookup; a compat module registers names.
var (
	hostClassesMu sync.RWMutex
	hostClasses   = map[string]vm.Value{}
)

// RegisterHostClass maps a bare class name to a let-go value.
func RegisterHostClass(name string, v vm.Value) {
	hostClassesMu.Lock()
	hostClasses[name] = v
	hostClassesMu.Unlock()
}

// LookupHostClass resolves a registered host-class name.
func LookupHostClass(name string) (vm.Value, bool) {
	hostClassesMu.RLock()
	defer hostClassesMu.RUnlock()
	v, ok := hostClasses[name]
	return v, ok
}

// RegisterHostMethod registers fn as the handler for `.name` on values whose
// type is t. The handler is invoked with the receiver as its first argument.
func RegisterHostMethod(t vm.ValueType, name vm.Symbol, fn vm.Fn) {
	hostMethodsMu.Lock()
	defer hostMethodsMu.Unlock()
	m := hostMethods[t]
	if m == nil {
		m = map[vm.Symbol]vm.Fn{}
		hostMethods[t] = m
	}
	m[name] = fn
}

func lookupHostMethod(t vm.ValueType, name vm.Symbol) (vm.Fn, bool) {
	hostMethodsMu.RLock()
	defer hostMethodsMu.RUnlock()
	if m := hostMethods[t]; m != nil {
		fn, ok := m[name]
		return fn, ok
	}
	return nil, false
}

func invokeMethodFallback(rec vm.Value, name vm.Symbol, args []vm.Value, originalErr error) (vm.Value, error) {
	// Explicit host-method registrations win over the generic name→fn fallbacks
	// below (so e.g. a registered `.pop` is not shadowed by core `pop`).
	if rec != nil {
		if fn, ok := lookupHostMethod(rec.Type(), name); ok {
			return fn.Invoke(append([]vm.Value{rec}, args...))
		}
	}
	// Generic JVM collection-interface interop (.valAt/.iterator/.assoc/.cons/
	// .nth/.count/.hashCode/.longValue) on any let-go collection — see
	// host_interop.go. Placed before the name→fn fallbacks because `.cons`
	// (append) must not resolve to core `cons` (prepend).
	if v, handled, err := hostCollectionMethod(rec, name, args); handled || err != nil {
		return v, err
	}
	// Every JVM object answers .toString, so give it str semantics for any
	// value whose own type does not implement it (honeysql's util.str calls
	// (.toString a) on arbitrary values). Placed after registered host
	// methods and collection interop so a more specific handler wins, and
	// deliberately not for nil — Java would NPE there, and answering ""
	// would hide the bug.
	if name == "toString" && len(args) == 0 && rec != nil && rec != vm.Value(vm.NIL) {
		return vm.String(strValue(rec)), nil
	}
	if isCompatChecker(rec) && len(args) == 1 {
		switch name {
		case "isLong":
			if _, boxed := args[0].(*vm.DTypeInstance); boxed {
				return vm.FALSE, nil
			}
			_, ok := args[0].(vm.Int)
			return vm.Boolean(ok), nil
		case "isDouble":
			if _, boxed := args[0].(*vm.DTypeInstance); boxed {
				return vm.FALSE, nil
			}
			_, ok := args[0].(vm.Float)
			return vm.Boolean(ok), nil
		}
	}
	if name == "reduce" && len(args) == 1 {
		if v := CoreNS.Lookup(vm.Symbol("reduce")); v != vm.NIL {
			if methodVar, ok := v.(*vm.Var); ok {
				if fn, ok := methodVar.Deref().(vm.Fn); ok {
					return fn.Invoke([]vm.Value{args[0], rec})
				}
			}
		}
	}
	if name == "reduce" && len(args) == 2 {
		if v := CoreNS.Lookup(vm.Symbol("reduce")); v != vm.NIL {
			if methodVar, ok := v.(*vm.Var); ok {
				if fn, ok := methodVar.Deref().(vm.Fn); ok {
					return fn.Invoke([]vm.Value{args[0], args[1], rec})
				}
			}
		}
	}
	if v := CurrentNS.Deref().(*vm.Namespace).Lookup(name); v != vm.NIL {
		if methodVar, ok := v.(*vm.Var); ok {
			if fn, ok := methodVar.Deref().(vm.Fn); ok {
				return fn.Invoke(append([]vm.Value{rec}, args...))
			}
		}
	}
	for _, ns := range nsRegistry {
		if v := ns.LookupLocal(name); v != nil {
			if fn, ok := v.Deref().(vm.Fn); ok {
				return fn.Invoke(append([]vm.Value{rec}, args...))
			}
		}
	}
	return vm.NIL, originalErr
}

func isCompatChecker(v vm.Value) bool {
	inst, ok := v.(*vm.DTypeInstance)
	if !ok {
		return false
	}
	return strings.HasSuffix(inst.DType().Name(), "Checker")
}

func roundBigDecimalValue(v *vm.BigDecimal, precision int, modeName string) (vm.Value, error) {
	if precision <= 0 {
		return vm.NIL, fmt.Errorf("precision must be positive")
	}
	f, _ := v.Val().Float64()
	if f == 0 {
		return v, nil
	}
	sign := 1
	if f < 0 {
		sign = -1
		f = -f
	}
	exp := int(math.Floor(math.Log10(f)))
	scaleExp := precision - 1 - exp
	rat, ok := new(big.Rat).SetString(v.Val().Text('f', -1))
	if !ok {
		return vm.NIL, fmt.Errorf("cannot round BigDecimal %s", v)
	}
	if sign < 0 {
		rat.Abs(rat)
	}
	scaled := new(big.Rat).Mul(rat, pow10Rat(scaleExp))
	rounded, err := roundRatToInt(scaled, sign, modeName)
	if err != nil {
		return vm.NIL, err
	}
	result := new(big.Rat).SetInt(rounded)
	result.Quo(result, pow10Rat(scaleExp))
	if sign < 0 {
		result.Neg(result)
	}
	return vm.NewBigDecimal(new(big.Float).SetPrec(vm.BigDecimalPrecConst).SetRat(result)), nil
}

func pow10Rat(exp int) *big.Rat {
	if exp >= 0 {
		return new(big.Rat).SetInt(new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(exp)), nil))
	}
	return new(big.Rat).Inv(new(big.Rat).SetInt(new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(-exp)), nil)))
}

func roundRatToInt(r *big.Rat, sign int, modeName string) (*big.Int, error) {
	q := new(big.Int).Quo(r.Num(), r.Denom())
	rem := new(big.Int).Rem(r.Num(), r.Denom())
	if rem.Sign() == 0 {
		return q, nil
	}
	ceil := new(big.Int).Add(q, big.NewInt(1))
	switch modeName {
	case "up":
		return ceil, nil
	case "down":
		return q, nil
	case "ceiling":
		if sign > 0 {
			return ceil, nil
		}
		return q, nil
	case "floor":
		if sign < 0 {
			return ceil, nil
		}
		return q, nil
	case "unnecessary":
		return nil, fmt.Errorf("rounding necessary")
	case "half-up", "half-down", "half-even":
		twiceRem := new(big.Int).Mul(rem, big.NewInt(2))
		cmp := twiceRem.Cmp(r.Denom())
		if cmp > 0 || (cmp == 0 && modeName == "half-up") {
			return ceil, nil
		}
		if cmp == 0 && modeName == "half-even" && q.Bit(0) == 1 {
			return ceil, nil
		}
		return q, nil
	default:
		return nil, fmt.Errorf("unknown rounding mode %s", modeName)
	}
}

// nolint

// rng backs the rand / rand-int / rand-nth / shuffle primitives and
// math/random. math/rand/v2 has no global Seed by design — for a reproducible
// (set-rand-seed! n) you hold your own source — so we keep one here. A
// *rand.Rand is not safe for concurrent use, so rngMu guards every read and
// the reseed, restoring the concurrency safety the top-level functions have.
//
// rngSeedSpread fills PCG's second state word so small/adjacent seeds
// (0, 1, 2 …) don't produce near-identical streams.
const rngSeedSpread = 0x9E3779B97F4A7C15

var (
	rngMu sync.Mutex
	// Default: non-deterministic, full 128-bit entropy from the auto-seeded
	// top-level v2 generator. (set-rand-seed! n) replaces it for repro runs.
	rng = rand.New(rand.NewPCG(rand.Uint64(), rand.Uint64()))
)

func rngFloat64() float64 {
	rngMu.Lock()
	defer rngMu.Unlock()
	return rng.Float64()
}

func rngIntn(n int) int {
	rngMu.Lock()
	defer rngMu.Unlock()
	return rng.IntN(n)
}

func rngShuffle(n int, swap func(i, j int)) {
	rngMu.Lock()
	defer rngMu.Unlock()
	rng.Shuffle(n, swap)
}

func setRandSeed(seed int64) {
	rngMu.Lock()
	defer rngMu.Unlock()
	rng = rand.New(rand.NewPCG(uint64(seed), rngSeedSpread))
}

func installLangNS() {

	// Apostrophe arithmetic: identical to + - * but promotes to BigInt on
	// int64 overflow instead of wrapping silently.

	// unchecked-* family — silent wrap on int64 overflow.
	//
	// Mirrors Clojure's clojure.core/unchecked-add, unchecked-subtract,
	// unchecked-multiply, unchecked-negate, unchecked-divide-int. Each is
	// strict-arity (2-ary for binary ops, 1-ary for unary) to match Clojure's
	// inliner signatures.
	//
	// Required for porting hash functions, splittable RNGs, and any other
	// code that needs modular int64 / u64 semantics. Pair with the existing
	// unsigned-bit-shift-right to build xxh3-64, splitmix64, SipHash, etc.
	//
	// Float and BigInt inputs are coerced to int64 (matching Clojure's
	// long-arithmetic semantics). Use `+`/`-`/`*` for checked arithmetic,
	// or `+'`/`-'`/`*'` for BigInt-promoting arithmetic.

	equals, _ := vm.NativeFnType.Wrap(func(vs []vm.Value) (vm.Value, error) {
		length := len(vs)
		if length < 1 {
			return vm.NIL, fmt.Errorf("wrong number of arguments %d", len(vs))
		}

		for i := 1; i < length; i++ {
			if !valueEquals(vs[0], vs[i]) {
				return vm.FALSE, nil
			}
		}
		return vm.TRUE, nil
	})

	notEq, _ := vm.NativeFnType.Wrap(func(vs []vm.Value) (vm.Value, error) {
		if len(vs) < 2 {
			return vm.FALSE, nil
		}
		if len(vs) == 2 && isNaNValue(vs[0]) && isNaNValue(vs[1]) {
			return vm.FALSE, nil
		}
		eq, err := equals.(vm.Fn).Invoke(vs)
		if err != nil {
			return vm.NIL, err
		}
		return vm.Boolean(!vm.IsTruthy(eq)), nil
	})

	gt, _ := vm.NativeFnType.Wrap(func(vs []vm.Value) (vm.Value, error) {
		if len(vs) < 1 {
			return vm.NIL, fmt.Errorf("wrong number of arguments %d", len(vs))
		}
		if len(vs) == 1 {
			return vm.TRUE, nil
		}
		for i := 0; i < len(vs)-1; i++ {
			r, err := vm.NumGt(vs[i], vs[i+1])
			if err != nil {
				return vm.NIL, err
			}
			if !r {
				return vm.FALSE, nil
			}
		}
		return vm.TRUE, nil
	})

	lt, _ := vm.NativeFnType.Wrap(func(vs []vm.Value) (vm.Value, error) {
		if len(vs) < 1 {
			return vm.NIL, fmt.Errorf("wrong number of arguments %d", len(vs))
		}
		if len(vs) == 1 {
			return vm.TRUE, nil
		}
		for i := 0; i < len(vs)-1; i++ {
			r, err := vm.NumLt(vs[i], vs[i+1])
			if err != nil {
				return vm.NIL, err
			}
			if !r {
				return vm.FALSE, nil
			}
		}
		return vm.TRUE, nil
	})

	ge, _ := vm.NativeFnType.Wrap(func(vs []vm.Value) (vm.Value, error) {
		if len(vs) < 1 {
			return vm.NIL, fmt.Errorf("wrong number of arguments %d", len(vs))
		}
		if len(vs) == 1 {
			return vm.TRUE, nil
		}
		for i := 0; i < len(vs)-1; i++ {
			r, err := vm.NumGe(vs[i], vs[i+1])
			if err != nil {
				return vm.NIL, err
			}
			if !r {
				return vm.FALSE, nil
			}
		}
		return vm.TRUE, nil
	})

	le, _ := vm.NativeFnType.Wrap(func(vs []vm.Value) (vm.Value, error) {
		if len(vs) < 1 {
			return vm.NIL, fmt.Errorf("wrong number of arguments %d", len(vs))
		}
		if len(vs) == 1 {
			return vm.TRUE, nil
		}
		for i := 0; i < len(vs)-1; i++ {
			r, err := vm.NumLe(vs[i], vs[i+1])
			if err != nil {
				return vm.NIL, err
			}
			if !r {
				return vm.FALSE, nil
			}
		}
		return vm.TRUE, nil
	})

	// and/or are now short-circuiting macros defined in core.lg

	// Body delegates to pkg/rt/builtins (the single source shared with the AOT
	// direct-call target registered in registerBuiltinsModule); the wrapper only
	// enforces interpreter arity.

	list, _ := vm.NativeFnType.WrapNoErr(vm.NewList)
	hashSet, _ := vm.NativeFnType.WrapNoErr(vm.NewSet)

	vec, _ := vm.NativeFnType.Wrap(func(vs []vm.Value) (vm.Value, error) {
		if len(vs) != 1 {
			return vm.NIL, fmt.Errorf("wrong number of arguments %d", len(vs))
		}
		if vs[0] == vm.NIL || vs[0] == vm.EmptyList {
			return vm.ArrayVector{}, nil
		}
		// Empty string → empty vector
		if s, ok := vs[0].(vm.String); ok && len(string(s)) == 0 {
			return vm.ArrayVector{}, nil
		}
		if v, ok := vs[0].(vm.ArrayVector); ok {
			return v, nil
		}
		if a, ok := vs[0].(*vm.TypedArray); ok && a.Kind() == vm.ArrayObject {
			return vm.ArrayVector(a.Unbox().([]vm.Value)), nil
		}
		seq, err := seqOf(vs[0])
		if err != nil {
			return vm.NIL, err
		}
		// Realize lazy seqs to check emptiness
		if ls, ok := seq.(*vm.LazySeq); ok {
			seq = ls.Seq()
		}
		if seq == nil || seq == vm.EmptyList {
			return vm.ArrayVector{}, nil
		}
		ret := []vm.Value{}
		for seq != nil {
			ret = append(ret, seq.First())
			seq = seq.Next()
		}
		return vm.NewArrayVector(ret), nil
	})

	// ---- Chunked-seq primitives ------------------------------------------
	//
	// chunk-first / chunk-rest / chunk-next dispatch on IChunkedSeq (via
	// AsChunkedSeq, so they resolve through LazySeq wrappers). chunk-cons
	// builds a ChunkedCons; chunk-buffer / chunk-append / chunk are the
	update := vm.NewCtxNativeFn("update", func(ec *vm.ExecContext, vs []vm.Value) (vm.Value, error) {
		if len(vs) < 3 {
			return vm.NIL, fmt.Errorf("wrong number of arguments %d", len(vs))
		}
		// Treat nil as empty map
		if vs[0] == vm.NIL {
			vs[0] = vm.EmptyPersistentMap
		}
		colla, ok := vs[0].(vm.Associative)
		if !ok {
			return vm.NIL, fmt.Errorf("update expected Associative")
		}
		collg, ok := vs[0].(vm.Lookup)
		if !ok {
			return vm.NIL, fmt.Errorf("update expected Lookup")
		}
		key := vs[1]
		fn, ok := vm.AsFn(vs[2])
		if !ok {
			return vm.NIL, fmt.Errorf("update expected Fn")
		}
		args := []vm.Value{collg.ValueAt(key)}
		if len(vs) > 3 {
			args = append(args, vs[3:]...)
		}
		v, err := ec.Invoke(fn, args)
		if err != nil {
			return vm.NIL, err
		}
		return colla.Assoc(key, v), nil
	})

	conj, _ := vm.NativeFnType.Wrap(func(vs []vm.Value) (vm.Value, error) {
		if len(vs) == 0 {
			return vm.ArrayVector{}, nil
		}
		if len(vs) == 1 {
			return vs[0], nil
		}
		var seq vm.Collection
		if vs[0] == vm.NIL {
			seq = vm.EmptyList
		} else {
			if _, ok := vs[0].(vm.String); ok {
				return vm.NIL, fmt.Errorf("conj expected Collection")
			}
			var ok bool
			seq, ok = vs[0].(vm.Collection)
			if !ok {
				if s, ok := vs[0].(vm.Seq); ok {
					for i := 1; i < len(vs); i++ {
						if seq == nil {
							seq = vm.NewCons(vs[i], s)
						} else {
							seq = seq.Conj(vs[i])
						}
					}
					return seq, nil
				}
				return vm.NIL, fmt.Errorf("conj expected Collection")
			}
		}
		for i := 1; i < len(vs); i++ {
			if conjTakesEntries(seq) && !canConjMapEntry(vs[i]) {
				return vm.NIL, fmt.Errorf("conj expected map entry")
			}
			seq = seq.Conj(vs[i])
		}
		return seq, nil
	})

	first, _ := vm.NativeFnType.Wrap(func(vs []vm.Value) (vm.Value, error) {
		if len(vs) != 1 {
			return vm.NIL, fmt.Errorf("wrong number of arguments %d", len(vs))
		}
		if vs[0] == vm.NIL {
			return vm.NIL, nil
		}
		// ArrayVector fast path: index the flat slice directly, no seq alloc.
		if av, ok := vs[0].(vm.ArrayVector); ok {
			if len(av) == 0 {
				return vm.NIL, nil
			}
			return av[0], nil
		}
		if seq, ok := vs[0].(vm.Seq); ok {
			return seq.First(), nil
		}
		if sq, ok := vs[0].(vm.Sequable); ok {
			s := sq.Seq()
			if s == nil || s == vm.EmptyList {
				return vm.NIL, nil
			}
			return s.First(), nil
		}
		return vm.NIL, fmt.Errorf("first expected Seq")
	})

	next, _ := vm.NativeFnType.Wrap(func(vs []vm.Value) (vm.Value, error) {
		if len(vs) != 1 {
			return vm.NIL, fmt.Errorf("wrong number of arguments %d", len(vs))
		}
		if vs[0] == vm.NIL {
			return vm.NIL, nil
		}
		// ArrayVector fast path: step in with one alloc instead of Seq()+Next().
		if av, ok := vs[0].(vm.ArrayVector); ok {
			n := av.SeqFrom(1)
			if n == nil {
				return vm.NIL, nil
			}
			return n, nil
		}
		seq, err := seqOf(vs[0])
		if err != nil {
			return vm.NIL, fmt.Errorf("next expected Seq")
		}
		if seq == nil {
			return vm.NIL, nil
		}
		n := seq.Next()
		if n == nil {
			return vm.NIL, nil
		}
		return n, nil
	})

	rest, _ := vm.NativeFnType.Wrap(func(vs []vm.Value) (vm.Value, error) {
		if len(vs) != 1 {
			return vm.NIL, fmt.Errorf("wrong number of arguments %d", len(vs))
		}
		if vs[0] == vm.NIL {
			return vm.EmptyList, nil
		}
		// ArrayVector fast path: step in with one alloc instead of Seq()+More().
		if av, ok := vs[0].(vm.ArrayVector); ok {
			n := av.SeqFrom(1)
			if n == nil {
				return vm.EmptyList, nil
			}
			return n, nil
		}
		s, err := seqOf(vs[0])
		if err != nil {
			return vm.NIL, fmt.Errorf("rest expected Seq")
		}
		if s == nil {
			return vm.EmptyList, nil
		}
		return s.More(), nil
	})

	seq, _ := vm.NativeFnType.Wrap(func(vs []vm.Value) (vm.Value, error) {
		if len(vs) != 1 {
			return vm.NIL, fmt.Errorf("wrong number of arguments %d", len(vs))
		}
		if vs[0] == vm.NIL {
			return vm.NIL, nil
		}
		// Check for empty collection before calling Seq (Clojure semantics: seq of empty returns nil)
		// Skip for types that may be infinite or expensive to count (Cons, LazySeq)
		switch vs[0].(type) {
		case *vm.Cons, *vm.LazySeq:
			// Don't count — could be infinite
		default:
			if coll, ok := vs[0].(vm.Collection); ok {
				if coll.RawCount() == 0 {
					return vm.NIL, nil
				}
			}
		}
		var n vm.Seq
		if sqbl, ok := vs[0].(vm.Sequable); ok {
			n = sqbl.Seq()
		} else if s, ok := vs[0].(vm.Seq); ok {
			n = s
		} else {
			return vm.NIL, fmt.Errorf("seq expected Seqable")
		}
		// Return nil for empty sequences (Clojure semantics)
		if n == nil || n == vm.EmptyList {
			return vm.NIL, nil
		}
		return n, nil
	})

	isSeq, _ := vm.NativeFnType.Wrap(func(vs []vm.Value) (vm.Value, error) {
		if len(vs) != 1 {
			return vm.NIL, fmt.Errorf("wrong number of arguments %d", len(vs))
		}
		switch vs[0].(type) {
		case *vm.Nil, vm.String, *vm.TypedArray,
			vm.ArrayVector, *vm.PersistentVector,
			*vm.PersistentMap, *vm.PersistentSet,
			*vm.SortedSet, *vm.SortedMap:
			return vm.FALSE, nil
		}
		_, ok := vs[0].(vm.Seq)
		return vm.Boolean(ok), nil
	})

	isColl, _ := vm.NativeFnType.Wrap(func(vs []vm.Value) (vm.Value, error) {
		if len(vs) != 1 {
			return vm.NIL, fmt.Errorf("wrong number of arguments %d", len(vs))
		}
		switch vs[0].(type) {
		case *vm.Nil, vm.String, *vm.TypedArray:
			return vm.FALSE, nil
		}
		_, ok := vs[0].(vm.Collection)
		return vm.Boolean(ok), nil
	})

	get, _ := vm.NativeFnType.Wrap(func(vs []vm.Value) (vm.Value, error) {
		vl := len(vs)
		if vl < 2 || vl > 3 {
			return vm.NIL, fmt.Errorf("wrong number of arguments %d", len(vs))
		}
		key := vs[1]
		as, ok := vs[0].(vm.Lookup)
		if !ok {
			// Not a collection - return default value if provided, otherwise nil
			if vl == 3 {
				return vs[2], nil
			}
			return vm.NIL, nil
		}
		if vl == 2 {
			return as.ValueAt(key), nil
		}
		return as.ValueAtOr(key, vs[2]), nil
	})

	// nth: indexed access that works on any sequential type.
	// Fast path for vectors (O(1)), linear walk for seqs (O(n)).
	nthf, _ := vm.NativeFnType.Wrap(func(vs []vm.Value) (vm.Value, error) {
		vl := len(vs)
		if vl < 2 || vl > 3 {
			return vm.NIL, fmt.Errorf("wrong number of arguments %d", len(vs))
		}
		idx, ok := vs[1].(vm.Int)
		if !ok {
			return vm.NIL, fmt.Errorf("nth index must be an integer")
		}
		n := int(idx)
		hasDefault := vl == 3
		var notFound vm.Value = vm.NIL
		if hasDefault {
			notFound = vs[2]
		}
		if vs[0] == vm.NIL {
			if hasDefault {
				return notFound, nil
			}
			return vm.NIL, nil
		}
		// Fast path: positional collections (vm.Indexed) — those addressed by a
		// 0-based integer index. Maps and sets are key-addressable rather than
		// positional and are rejected below; lazy seqs fall through to the seq walk.
		// This path is the only correct route for positional-but-not-seqable
		// types (transient vectors, chunks): the seq walk would return nil.
		if ix, ok := vs[0].(vm.Indexed); ok {
			if n < 0 || n >= ix.RawCount() {
				if hasDefault {
					return notFound, nil
				}
				return vm.NIL, fmt.Errorf("nth index out of bounds")
			}
			return ix.Nth(n), nil
		}
		if err := vm.NthUnsupported(vs[0]); err != nil {
			return vm.NIL, err
		}
		// Seq path: linear walk
		if n < 0 {
			if hasDefault {
				return notFound, nil
			}
			return vm.NIL, fmt.Errorf("nth index out of bounds")
		}
		s, err := seqOf(vs[0])
		if err != nil {
			return notFound, nil
		}
		if v, ok := nthInSeq(forceSeq(s), n); ok {
			return v, nil
		}
		if !hasDefault {
			return vm.NIL, fmt.Errorf("nth index out of bounds")
		}
		return notFound, nil
	})

	// map builtin: always lazy. Clojure semantics require laziness on all
	// inputs — small counted collections must still defer realization so
	// consumers (rose trees, short-circuit take, side-effecting f) work.
	// Use mapv for eager realization to a vector.
	mapf, _ := vm.NativeFnType.Wrap(func(vs []vm.Value) (vm.Value, error) {
		if len(vs) < 2 {
			return vm.NIL, fmt.Errorf("wrong number of arguments %d", len(vs))
		}
		mfn, ok := vm.AsFn(vs[0])
		if !ok {
			return vm.NIL, fmt.Errorf("map expected Fn")
		}
		// single collection path
		if len(vs) == 2 {
			s, err := seqOf(vs[1])
			if err != nil {
				return vm.NIL, fmt.Errorf("map expected Sequable")
			}
			if s == nil || s == vm.EmptyList {
				return emptyLazySeq(), nil
			}
			return mapLazy1(mfn, s), nil
		}
		// multi-collection path
		colls := vs[1:]
		seqs := make([]vm.Seq, len(colls))
		for i := range colls {
			s, err := seqOf(colls[i])
			if err != nil {
				return vm.NIL, fmt.Errorf("map expected Sequable collection")
			}
			if s == nil || s == vm.EmptyList {
				return emptyLazySeq(), nil
			}
			seqs[i] = s
		}
		return mapLazyN(mfn, seqs), nil
	})

	mapv := vm.NewCtxNativeFn("mapv", func(ec *vm.ExecContext, vs []vm.Value) (vm.Value, error) {
		// Bind the mapped fn to the caller's context: map is lazy, so the
		// thunks invoke it through context-free machinery, but vec realizes
		// them inside this (eager) extent — the bindings must still be live.
		if len(vs) >= 1 {
			if f, ok := vm.AsFn(vs[0]); ok {
				bound := make([]vm.Value, len(vs))
				copy(bound, vs)
				bound[0] = ec.Bind(f)
				vs = bound
			}
		}
		v, err := mapf.(vm.Fn).Invoke(vs)
		if err != nil {
			return vm.NIL, err
		}
		return vec.(vm.Fn).Invoke([]vm.Value{v})
	})

	some := vm.NewCtxNativeFn("some", func(ec *vm.ExecContext, vs []vm.Value) (vm.Value, error) {
		if len(vs) != 2 {
			return vm.NIL, fmt.Errorf("wrong number of arguments %d", len(vs))
		}
		f, ok := vm.AsFn(vs[0])
		if !ok {
			return vm.NIL, fmt.Errorf("some expected Fn")
		}
		seq, err := seqOf(vs[1])
		if err != nil {
			return vm.NIL, fmt.Errorf("some expected Seq")
		}
		// seqOf returns LazySeq directly; resolve here so an unresolved-empty
		// LazySeq becomes nil instead of invoking the predicate once with nil.
		if ls, ok := seq.(*vm.LazySeq); ok {
			seq = ls.Resolve()
		}
		fargs := []vm.Value{nil}
		for seq != nil {
			// Chunked fast path: walk whole chunks via Nth to avoid per-element
			// seq.Next()/First() churn on chunked sources such as vectors/ranges.
			if cs, ok := vm.AsChunkedSeq(seq); ok {
				c := cs.ChunkedFirst()
				n := c.ChunkCount()
				for i := 0; i < n; i++ {
					fargs[0] = c.Nth(i)
					v, err := ec.Invoke(f, fargs)
					if err != nil {
						return vm.NIL, err
					}
					if vm.IsTruthy(v) {
						return v, nil
					}
				}
				seq = cs.ChunkedNext()
				continue
			}
			fargs[0] = seq.First()
			v, err := ec.Invoke(f, fargs)
			if err != nil {
				return vm.NIL, err
			}
			if vm.IsTruthy(v) {
				return v, nil
			}
			seq = seq.Next()
		}

		return vm.NIL, nil
	})

	str, _ := vm.NativeFnType.Wrap(func(vs []vm.Value) (vm.Value, error) {
		b := &strings.Builder{}
		for i := range vs {
			b.WriteString(strValue(vs[i]))
		}
		return vm.String(b.String()), nil
	})

	// A fast shape: the hottest dynamic callee of lowered code ((type x) in
	// every type predicate) is reached without an argument slice.
	typef, _ := vm.NativeFnType.Box(func(v vm.Value) vm.Value {
		t := v.Type()
		if t == vm.NilType {
			return vm.NIL
		}
		return t
	})

	apply := vm.NewCtxNativeFn("apply*", func(ec *vm.ExecContext, vs []vm.Value) (vm.Value, error) {
		if len(vs) != 2 {
			return vm.NIL, fmt.Errorf("wrong number of arguments %d", len(vs))
		}
		f, ok := vm.AsFn(vs[0])
		if !ok {
			return vm.NIL, fmt.Errorf("apply expected Fn")
		}
		if vs[1] == vm.NIL {
			return ec.Invoke(f, nil)
		}
		if av, ok := vs[1].(vm.ArrayVector); ok {
			return ec.Invoke(f, av)
		}
		seq, err := seqOf(vs[1])
		if err != nil {
			return vm.NIL, fmt.Errorf("apply expected Seq")
		}
		seq = forceSeq(seq)
		if seq == nil {
			return ec.Invoke(f, nil)
		}
		args := appendSeqValues(nil, seq)
		return ec.Invoke(f, args)
	})

	inNs := vm.NewCtxNativeFn("in-ns", func(ec *vm.ExecContext, vs []vm.Value) (vm.Value, error) {
		if len(vs) != 1 {
			return vm.NIL, fmt.Errorf("wrong number of arguments %d", len(vs))
		}
		sym := vs[0]
		if sym.Type() != vm.SymbolType {
			return vm.NIL, fmt.Errorf("in-ns expected Symbol")
		}
		nns := LookupOrRegisterNSNoLoad(string(sym.(vm.Symbol)))
		markNSDefined(nns.Name())
		// Switch the current namespace thread-locally when *ns* is dynamically
		// bound on this context (a load/eval frame or a future), matching
		// Clojure's (set! *ns* ...) — so concurrent threads don't stomp each
		// other's *ns*. Only at the top level (no binding) does it fall through
		// to the global root.
		if !ec.SetBinding(CurrentNS, nns) {
			CurrentNS.SetRoot(nns)
		}
		return nns, nil
	})

	// removed resolve-var helper (prefer compile-time resolution)

	now, _ := vm.NativeFnType.Wrap(func(vs []vm.Value) (vm.Value, error) {
		return vm.NewBoxed(time.Now()), nil
	})

	// (register-host-method! Type 'name (fn [rec & args] ...)) — register a
	// handler for `.name` dot-forms on values of Type (the host-method seam).

	// (register-host-class! "java.util.Map" value) — make a bare class symbol
	// resolve to value (typically a let-go type) when used as a value.

	deref, _ := vm.NativeFnType.Wrap(func(vs []vm.Value) (vm.Value, error) {
		switch len(vs) {
		case 1:
			ref, ok := vm.AsRef(vs[0])
			if !ok {
				return vm.NIL, fmt.Errorf("deref expected Reference")
			}
			return ref.Deref(), nil
		case 3:
			// (deref blocking-ref timeout-ms timeout-val): block up to ms for a
			// promise/future's value, else return timeout-val.
			bref, ok := vs[0].(vm.BlockingDeref)
			if !ok {
				return vm.NIL, fmt.Errorf("deref with timeout expects a blocking ref (promise or future)")
			}
			ms, ok := vs[1].(vm.Int)
			if !ok {
				return vm.NIL, fmt.Errorf("deref timeout must be an integer number of milliseconds")
			}
			return bref.DerefTimeout(int64(ms), vs[2]), nil
		default:
			return vm.NIL, fmt.Errorf("deref: wrong number of arguments %d (expected 1 or 3)", len(vs))
		}
	})

	// slurp (reintroduced)

	name, _ := vm.NativeFnType.Wrap(func(vs []vm.Value) (vm.Value, error) {
		if len(vs) != 1 {
			return vm.NIL, fmt.Errorf("wrong number of arguments %d", len(vs))
		}
		if vs[0] == vm.NIL {
			return vm.NIL, fmt.Errorf("name called on nil")
		}
		s, ok := vs[0].(vm.String)
		if ok {
			return s, nil
		}
		named, ok := vs[0].(vm.Named)
		if !ok {
			return vm.NIL, fmt.Errorf("name expected Named")
		}
		return named.Name(), nil
	})

	namespace, _ := vm.NativeFnType.Wrap(func(vs []vm.Value) (vm.Value, error) {
		if len(vs) != 1 {
			return vm.NIL, fmt.Errorf("wrong number of arguments %d", len(vs))
		}
		named, ok := vs[0].(vm.Named)
		if !ok {
			return vm.NIL, fmt.Errorf("namespace expected Named")
		}
		return named.Namespace(), nil
	})

	// (swap! a fn)
	swap := vm.NewCtxNativeFn("swap!", func(ec *vm.ExecContext, vs []vm.Value) (vm.Value, error) {
		if len(vs) < 2 {
			return vm.NIL, fmt.Errorf("wrong number of arguments %d", len(vs))
		}
		at, ok := vs[0].(*vm.Atom)
		if !ok {
			return vm.NIL, fmt.Errorf("swap expected Atom")
		}
		fn, ok := vm.AsFn(vs[1])
		if !ok {
			return vm.NIL, fmt.Errorf("swap expected Fn")
		}
		return at.Swap(ec.Bind(fn), vs[2:])
	})

	// (reset! a fn)

	// (compare-and-set! a old new): set to new iff current is identical to old.

	// swap-vals!: like swap! but returns [old new]
	swapVals := vm.NewCtxNativeFn("swap-vals!", func(ec *vm.ExecContext, vs []vm.Value) (vm.Value, error) {
		if len(vs) < 2 {
			return vm.NIL, fmt.Errorf("wrong number of arguments %d", len(vs))
		}
		at, ok := vs[0].(*vm.Atom)
		if !ok {
			return vm.NIL, fmt.Errorf("swap-vals! expected Atom")
		}
		fn, ok := vm.AsFn(vs[1])
		if !ok {
			return vm.NIL, fmt.Errorf("swap-vals! expected Fn")
		}
		old := at.Deref()
		newVal, err := at.Swap(ec.Bind(fn), vs[2:])
		if err != nil {
			return vm.NIL, err
		}
		return vm.ArrayVector{old, newVal}, nil
	})

	// reset-vals!: like reset! but returns [old new]

	gof := vm.NewCtxNativeFn("go*", func(ec *vm.ExecContext, vs []vm.Value) (vm.Value, error) {
		if len(vs) != 1 {
			return vm.NIL, fmt.Errorf("wrong number of arguments %d", len(vs))
		}
		at, ok := vs[0].(vm.Fn)
		if !ok {
			return vm.NIL, fmt.Errorf("go expected Fn")
		}
		ret := make(vm.Chan)
		// The block runs in a tracked goroutine of this execution's scope,
		// under a child context seeded from the spawner's bindings + scope.
		childEc := ec.Child()
		ec.Scope().Go(func(ctx context.Context) {
			v, err := childEc.Invoke(at, nil)
			if err != nil {
				// Async (go ...) error — route to *err*, UNLESS it's the
				// scope-cancellation condition (issue #920): a with-scope
				// that cancels N parked workers ends the block via exactly
				// this path on each of them, and that is ordinary teardown,
				// not a failure — it must print nothing. An ordinary error
				// still routes to *err* exactly as before. Previously
				// fmt.Println, which targets stdout despite being error
				// output: double-wrong.
				if !vm.IsCancelled(vm.ErrorToValue(err)) {
					_ = WriteToErr(childEc, fmt.Sprintln(err))
				}
			}
			// The result send is cancellable via the registry. Channel ops
			// <!/>! INSIDE the block ARE ctx-aware (they select on the
			// block's own ExecContext scope, same as here) — cancelling a
			// go-block blocked on a take/put does interrupt it, surfacing
			// the Cancelled condition through childEc.Invoke's err above.
			select {
			case ret <- v:
			case <-ctx.Done():
				return
			}
			close(ret)
		})
		return ret, nil
	})

	scopeOpen := vm.NewCtxNativeFn("scope-open", func(ec *vm.ExecContext, vs []vm.Value) (vm.Value, error) {
		if len(vs) != 0 {
			return vm.NIL, fmt.Errorf("scope-open expects 0 arguments")
		}
		// Open a child of this execution's scope and install it on ec for the
		// with-scope body's dynamic extent; scope-close! restores the prior one.
		return vm.OpenChildEC(ec), nil
	})

	// scope-cancelled? reports whether a scope's cancellation context is done.
	// With no argument it inspects the calling execution's current scope. Lisp
	// code cannot otherwise observe cancellation: blocking natives such as
	// sleep return early and silently when their scope is cancelled, so a
	// coordinator loop parked on sleep has no way to tell "woke up" from
	// "was cancelled" without this predicate.
	scopeCancelled := vm.NewCtxNativeFn("scope-cancelled?", func(ec *vm.ExecContext, vs []vm.Value) (vm.Value, error) {
		var s *vm.Scope
		switch len(vs) {
		case 0:
			s = ec.Scope()
		case 1:
			var ok bool
			s, ok = vs[0].(*vm.Scope)
			if !ok {
				return vm.NIL, fmt.Errorf("scope-cancelled? expected a scope")
			}
		default:
			return vm.NIL, fmt.Errorf("scope-cancelled? expects 0 or 1 arguments")
		}
		if s.Context().Err() != nil {
			return vm.TRUE, nil
		}
		return vm.FALSE, nil
	})

	chanput := vm.NewCtxNativeFn(">!", func(ec *vm.ExecContext, vs []vm.Value) (vm.Value, error) {
		if len(vs) != 2 {
			return vm.NIL, fmt.Errorf("wrong number of arguments %d", len(vs))
		}
		if vs[1] == vm.NIL {
			return vm.NIL, fmt.Errorf(">! can't put nil on chan")
		}
		if pc, ok := asPromiseChan(vs[0]); ok {
			pc.put(vs[1])
			return vm.TRUE, nil
		}
		ch, ok := vs[0].(vm.Chan)
		if !ok {
			return vm.NIL, fmt.Errorf(">! expected Chan")
		}
		// putWithPolicy (async.go) honors dropping/sliding buffers, returns
		// false on a closed channel (core.async parity — no panic), and
		// selects on the registry context so a put parked on a full/unread
		// channel — e.g. inside a (go ...) block — is released by a
		// CancelAll/Drain on shutdown instead of leaking the goroutine.
		// Cancellation raises the Cancelled condition (issue #920) rather
		// than returning a nil the caller can't tell apart from "not
		// accepted".
		accepted, cancelled := putWithPolicy(ec.Context(), ch, vs[1])
		if cancelled {
			return vm.NIL, vm.NewThrownError(vm.NewCancelled(ec.Context().Err()))
		}
		if accepted {
			return vm.TRUE, nil
		}
		return vm.FALSE, nil
	})

	changet := vm.NewCtxNativeFn("<!", func(ec *vm.ExecContext, vs []vm.Value) (vm.Value, error) {
		if len(vs) != 1 {
			return vm.NIL, fmt.Errorf("wrong number of arguments %d", len(vs))
		}
		if pc, ok := asPromiseChan(vs[0]); ok {
			v, cancelled := pc.take(ec.Context())
			if cancelled {
				return vm.NIL, vm.NewThrownError(vm.NewCancelled(ec.Context().Err()))
			}
			return v, nil
		}
		ch, ok := vs[0].(vm.Chan)
		if !ok {
			return vm.NIL, fmt.Errorf("<! expected Chan")
		}
		// Select on the registry context so a take parked on an empty
		// channel — e.g. inside a (go ...) block — is released by a
		// CancelAll/Drain on shutdown instead of leaking the goroutine. A
		// closed channel still yields nil (not an error); cancellation
		// raises the Cancelled condition (issue #920).
		select {
		case v, ok := <-ch:
			if !ok {
				return vm.NIL, nil // closed — not an error
			}
			return v, nil
		case <-ec.Context().Done():
			return vm.NIL, vm.NewThrownError(vm.NewCancelled(ec.Context().Err()))
		}
	})

	lines, _ := vm.NativeFnType.Wrap(func(vs []vm.Value) (vm.Value, error) {
		if len(vs) != 1 {
			return vm.NIL, fmt.Errorf("wrong number of arguments %d", len(vs))
		}
		s, ok := vs[0].(vm.String)
		if !ok {
			return vm.NIL, fmt.Errorf("lines expected String")
		}
		ss := strings.Split(string(s), "\n")
		av := make([]vm.Value, len(ss))
		for i := range ss {
			av[i] = vm.String(ss[i])
		}
		return vm.ArrayVector(av), nil
	})

	parseInt, _ := vm.NativeFnType.Wrap(func(vs []vm.Value) (vm.Value, error) {
		if len(vs) != 1 {
			return vm.NIL, fmt.Errorf("wrong number of arguments %d", len(vs))
		}
		s, ok := vs[0].(vm.String)
		if !ok {
			return vm.NIL, fmt.Errorf("parse-int expected String")
		}
		// ParseInt(..., 64), not Atoi: Go's int is 32 bits on TinyGo's wasm
		// target, where Atoi reported valid 64-bit literals as unparseable.
		i, err := strconv.ParseInt(string(s), 10, 64)
		if err != nil {
			return vm.NIL, nil // Clojure returns nil for unparseable
		}
		return vm.MakeInt64(i), nil
	})

	// compareValues delegates to the vm package's DefaultCompare
	compareValues := vm.DefaultCompare

	// comparef is defined later (~line 4585); the earlier definition
	// that lived here was unused — the later one shadowed it.

	sort := vm.NewCtxNativeFn("sort", func(ec *vm.ExecContext, vs []vm.Value) (vm.Value, error) {
		if len(vs) < 1 || len(vs) > 2 {
			return vm.NIL, fmt.Errorf("wrong number of arguments %d", len(vs))
		}
		var comp vm.Comparator
		var coll vm.Collection
		var ok bool
		if len(vs) == 2 {
			compFn, ok := vm.AsFn(vs[0])
			if !ok {
				return vm.NIL, fmt.Errorf("sort expected a comparator function")
			}
			comp = fnComparator(ec.Bind(compFn))
			coll, ok = vs[1].(vm.Collection)
			if !ok {
				return vm.NIL, fmt.Errorf("sort expected a Collection")
			}
		} else {
			comp = nil // use default compare
			coll, ok = vs[0].(vm.Collection)
			if !ok {
				return vm.NIL, fmt.Errorf("sort expected a Collection")
			}
		}
		// Stop at the end of the seq as well as at RawCount: a
		// String's RawCount is bytes but its Seq yields runes, so
		// multibyte content overran the seq (nil deref).
		n := coll.RawCount()
		temp := make([]vm.Value, 0, n)
		seq := coll.(vm.Sequable).Seq()
		for i := 0; i < n && !vm.SeqIsEmpty(seq); i++ {
			temp = append(temp, seq.First())
			seq = seq.Next()
		}
		var err error
		sort.SliceStable(temp, func(i, j int) bool {
			if err != nil {
				return false
			}
			if comp != nil {
				var c int
				c, err = comp(temp[i], temp[j])
				if err != nil {
					return false
				}
				return c < 0
			}
			// Default: general compare
			var c int
			c, err = compareValues(temp[i], temp[j])
			if err != nil {
				return false
			}
			return c < 0
		})
		if err != nil {
			return vm.NIL, err
		}

		return vm.ListType.Box(temp)
	})

	// split is the raw primitive under clojure.string/split (string.lg), which
	// adds Java Pattern.split's limit-zero rule. The optional third argument is
	// Go's SplitN count: n > 0 yields at most n fields with the last holding the
	// remainder, n < 0 yields every field. Both match Java for the same sign.
	split, _ := vm.NativeFnType.Wrap(func(vs []vm.Value) (vm.Value, error) {
		if len(vs) < 1 || len(vs) > 3 {
			return vm.NIL, fmt.Errorf("wrong number of arguments %d", len(vs))
		}
		s, ok := vs[0].(vm.String)
		if !ok {
			return vm.NIL, fmt.Errorf("split expected String")
		}
		n := -1
		if len(vs) == 3 {
			lim, ok := vs[2].(vm.Int)
			if !ok {
				return vm.NIL, fmt.Errorf("split expected Int limit")
			}
			n = int(lim)
		}
		var frags []string
		if len(vs) >= 2 {
			switch delim := vs[1].(type) {
			case vm.String:
				frags = strings.SplitN(string(s), string(delim), n)
			case *vm.Regex:
				frags = delim.Split(string(s), n)
			default:
				return vm.NIL, fmt.Errorf("split expected String or Regex")
			}
		} else {
			frags = strings.Split(string(s), "")
		}
		var ret vm.Seq = vm.EmptyList
		l := len(frags)
		for i := range frags {
			ret = ret.Cons(vm.String(frags[l-i-1]))
		}
		return ret, nil
	})

	strReplaceFirst, _ := vm.NativeFnType.Wrap(func(vs []vm.Value) (vm.Value, error) {
		if len(vs) != 3 {
			return vm.NIL, fmt.Errorf("wrong number of arguments %d", len(vs))
		}
		s, ok := vs[0].(vm.String)
		if !ok {
			return vm.NIL, fmt.Errorf("str-replace-first expected String")
		}
		// Function replacement (clojure.string/replace-first semantics).
		if fn, isFn := vs[2].(vm.Fn); isFn {
			switch m := vs[1].(type) {
			case *vm.Regex:
				out, err := m.ReplaceFirstFunc(string(s), strReplaceCallback(fn))
				if err != nil {
					return vm.NIL, err
				}
				return vm.String(out), nil
			case vm.String:
				return literalReplaceFn(string(m), string(s), fn, true)
			default:
				return vm.NIL, fmt.Errorf("str-replace-first expected String or Regex")
			}
		}
		r, ok := vs[2].(vm.String)
		if !ok {
			return vm.NIL, fmt.Errorf("str-replace-first expected String")
		}
		switch vs[1].(type) {
		case vm.String:
			return vm.String(strings.Replace(string(s), string(vs[1].(vm.String)), string(r), 1)), nil
		case *vm.Regex:
			out, err := vs[1].(*vm.Regex).ReplaceFirst(string(s), string(r))
			if err != nil {
				return vm.NIL, err
			}
			return vm.String(out), nil
		default:
			return vm.NIL, fmt.Errorf("str-replace-first expected String or Regex")
		}
	})

	intf, _ := vm.NativeFnType.Wrap(func(vs []vm.Value) (vm.Value, error) {
		if len(vs) != 1 {
			return vm.NIL, fmt.Errorf("wrong number of arguments %d", len(vs))
		}
		const minInt32 = -2147483648
		const maxInt32 = 2147483647
		coerce := func(f float64) (vm.Value, error) {
			if f < minInt32 || f > maxInt32 {
				return vm.NIL, fmt.Errorf("%s can't be coerced to int", vs[0])
			}
			return vm.MakeInt64(int64(math.Trunc(f))), nil
		}
		switch v := vs[0].(type) {
		case vm.Int:
			if v < minInt32 || v > maxInt32 {
				return vm.NIL, fmt.Errorf("%s can't be coerced to int", vs[0])
			}
			return v, nil
		case vm.Float:
			return coerce(float64(v))
		case vm.Char:
			return vm.Int(int(v)), nil
		case *vm.BigInt:
			if !v.Val().IsInt64() {
				return vm.NIL, fmt.Errorf("%s can't be coerced to int", vs[0])
			}
			i := v.Val().Int64()
			if i < minInt32 || i > maxInt32 {
				return vm.NIL, fmt.Errorf("%s can't be coerced to int", vs[0])
			}
			return vm.MakeInt64(int64(i)), nil
		case *vm.BigDecimal:
			f, _ := v.Val().Float64()
			return coerce(f)
		case *vm.Ratio:
			f, _ := v.Val().Float64()
			return coerce(f)
		case vm.Boolean:
			if bool(v) {
				return vm.MakeInt(1), nil
			}
			return vm.MakeInt(0), nil
		default:
			return vm.NIL, fmt.Errorf("%s can't be coerced to int", vs[0])
		}
	})

	// String utility builtins (for string namespace)
	trimf, _ := vm.NativeFnType.Wrap(func(vs []vm.Value) (vm.Value, error) {
		if len(vs) != 1 {
			return vm.NIL, fmt.Errorf("wrong number of arguments %d", len(vs))
		}
		s, ok := vs[0].(vm.String)
		if !ok {
			return vm.NIL, fmt.Errorf("trim expected String")
		}
		return vm.String(strings.TrimSpace(string(s))), nil
	})

	trimlf, _ := vm.NativeFnType.Wrap(func(vs []vm.Value) (vm.Value, error) {
		if len(vs) != 1 {
			return vm.NIL, fmt.Errorf("wrong number of arguments %d", len(vs))
		}
		s, ok := vs[0].(vm.String)
		if !ok {
			return vm.NIL, fmt.Errorf("triml expected String")
		}
		return vm.String(strings.TrimLeft(string(s), " \t\n\r")), nil
	})

	trimrf, _ := vm.NativeFnType.Wrap(func(vs []vm.Value) (vm.Value, error) {
		if len(vs) != 1 {
			return vm.NIL, fmt.Errorf("wrong number of arguments %d", len(vs))
		}
		s, ok := vs[0].(vm.String)
		if !ok {
			return vm.NIL, fmt.Errorf("trimr expected String")
		}
		return vm.String(strings.TrimRight(string(s), " \t\n\r")), nil
	})

	lowerCase, _ := vm.NativeFnType.Wrap(func(vs []vm.Value) (vm.Value, error) {
		if len(vs) != 1 {
			return vm.NIL, fmt.Errorf("wrong number of arguments %d", len(vs))
		}
		s, ok := vs[0].(vm.String)
		if !ok {
			return vm.NIL, fmt.Errorf("lower-case expected String")
		}
		return vm.String(strings.ToLower(string(s))), nil
	})

	// Bootstrap closure for upper-case; will be replaced at runtime by
	// RegisterGeneratedPrimitives to use the native UpperCase function.
	upperCase, _ := vm.NativeFnType.Wrap(func(vs []vm.Value) (vm.Value, error) {
		if len(vs) != 1 {
			return vm.NIL, fmt.Errorf("wrong number of arguments %d", len(vs))
		}
		s, ok := vs[0].(vm.String)
		if !ok {
			return vm.NIL, fmt.Errorf("upper-case expected String")
		}
		return vm.String(strings.ToUpper(string(s))), nil
	})

	startsWith, _ := vm.NativeFnType.Wrap(func(vs []vm.Value) (vm.Value, error) {
		if len(vs) != 2 {
			return vm.NIL, fmt.Errorf("wrong number of arguments %d", len(vs))
		}
		s, ok := vs[0].(vm.String)
		if !ok {
			return vm.NIL, fmt.Errorf("starts-with? expected String")
		}
		p, ok := vs[1].(vm.String)
		if !ok {
			return vm.NIL, fmt.Errorf("starts-with? expected String prefix")
		}
		return vm.Boolean(strings.HasPrefix(string(s), string(p))), nil
	})

	endsWith, _ := vm.NativeFnType.Wrap(func(vs []vm.Value) (vm.Value, error) {
		if len(vs) != 2 {
			return vm.NIL, fmt.Errorf("wrong number of arguments %d", len(vs))
		}
		s, ok := vs[0].(vm.String)
		if !ok {
			return vm.NIL, fmt.Errorf("ends-with? expected String")
		}
		p, ok := vs[1].(vm.String)
		if !ok {
			return vm.NIL, fmt.Errorf("ends-with? expected String suffix")
		}
		return vm.Boolean(strings.HasSuffix(string(s), string(p))), nil
	})

	includesStr, _ := vm.NativeFnType.Wrap(func(vs []vm.Value) (vm.Value, error) {
		if len(vs) != 2 {
			return vm.NIL, fmt.Errorf("wrong number of arguments %d", len(vs))
		}
		s, ok := vs[0].(vm.String)
		if !ok {
			return vm.NIL, fmt.Errorf("includes? expected String")
		}
		p, ok := vs[1].(vm.String)
		if !ok {
			return vm.NIL, fmt.Errorf("includes? expected String substr")
		}
		return vm.Boolean(strings.Contains(string(s), string(p))), nil
	})

	// subs: substring (character-indexed, not byte-indexed)
	subs, _ := vm.NativeFnType.Wrap(func(vs []vm.Value) (vm.Value, error) {
		if len(vs) < 2 || len(vs) > 3 {
			return vm.NIL, fmt.Errorf("wrong number of arguments %d", len(vs))
		}
		s, ok := vs[0].(vm.String)
		if !ok {
			return vm.NIL, fmt.Errorf("subs expected String")
		}
		start, ok := vs[1].(vm.Int)
		if !ok {
			return vm.NIL, fmt.Errorf("subs expected Int start")
		}
		si := int(start)
		if si < 0 {
			return vm.NIL, fmt.Errorf("string index out of range")
		}
		hasEnd := len(vs) == 3
		ei := 0
		if hasEnd {
			end, ok := vs[2].(vm.Int)
			if !ok {
				return vm.NIL, fmt.Errorf("subs expected Int end")
			}
			ei = int(end)
			if ei < si {
				return vm.NIL, fmt.Errorf("string index out of range")
			}
		}
		// subs is character-indexed, but a substring needs byte offsets. Walk
		// the string to map the start/end rune indices to byte offsets instead
		// of materializing []rune(s) for the whole string on every call — subs
		// is hot in parsers, and the full conversion dominated allocation.
		// Stop as soon as both offsets are known (i.e. at max(si, ei) runes).
		str := string(s)
		byteStart, byteEnd := -1, -1
		ri, bo := 0, 0
		for {
			if ri == si {
				byteStart = bo
			}
			if hasEnd && ri == ei {
				byteEnd = bo
			}
			if byteStart >= 0 && (!hasEnd || byteEnd >= 0) {
				break
			}
			if bo >= len(str) {
				break
			}
			_, size := utf8.DecodeRuneInString(str[bo:])
			bo += size
			ri++
		}
		if byteStart < 0 {
			return vm.NIL, fmt.Errorf("string index out of range") // si past end
		}
		if !hasEnd {
			byteEnd = len(str)
		} else if byteEnd < 0 {
			return vm.NIL, fmt.Errorf("string index out of range") // ei past end
		}
		return vm.String(str[byteStart:byteEnd]), nil
	})

	// format: sprintf-style string formatting

	// rand: returns a random float between 0 (inclusive) and 1 (exclusive)
	// or between 0 and n

	// rand-int: returns a random integer between 0 (inclusive) and n (exclusive)

	// random-uuid: generate a random UUID v4
	randomUUID, _ := vm.NativeFnType.Wrap(func(vs []vm.Value) (vm.Value, error) {
		var buf [16]byte
		_, err := crand.Read(buf[:])
		if err != nil {
			return vm.NIL, fmt.Errorf("random-uuid: %w", err)
		}
		buf[6] = (buf[6] & 0x0f) | 0x40 // version 4
		buf[8] = (buf[8] & 0x3f) | 0x80 // variant 10
		s := fmt.Sprintf("%08x-%04x-%04x-%04x-%012x",
			buf[0:4], buf[4:6], buf[6:8], buf[8:10], buf[10:16])
		return vm.NewUUID(s), nil
	})

	// rand-nth: returns a random element from a collection

	// shuffle: returns a random permutation of a collection as a vector

	// set-rand-seed!: seed the shared RNG so rand / rand-int / rand-nth /
	// shuffle / math/random produce a reproducible sequence. Returns nil. The
	// bang marks the process-wide mutation. For tests, benchmarks, and bug
	// repros — NOT a gameplay-determinism mechanism (use explicit state for
	// that). Reproducible only when rand calls happen in a deterministic order.

	// transient: create a transient (mutable) version of a persistent collection

	// persistent!: freeze a transient back to a persistent collection

	// conj!: mutating conj on a transient

	// assoc!: mutating assoc on a transient

	// disj!: mutating disj on a transient set

	// dissoc!: mutating dissoc on a transient map

	// make-record-type: create a RecordType with name and field keywords

	// make-record: create a Record from a RecordType and a map

	// record?: check if a value is a Record

	// make-deftype: create a DType (deftype class) with a name and field symbols.

	// make-deftype-instance: construct an instance of a DType from positional field values.

	// set-field!: mutate a deftype instance field in place (backs ^:mutable).
	// (set-field! instance 'field-name value) -> value

	// defprotocol*: create a protocol (called by defprotocol macro)

	// extend-type*: extend a protocol for a type (called by extend-type macro)

	// make-protocol-fn: create a ProtocolFn for dispatch

	// -set-invokable-protocol!: wire the VM's "invokable value" support to the
	// IFn protocol + its -invoke fn (called once from core after defining IFn).
	// Thereafter any value whose type satisfies IFn can be called like a fn.

	// -set-deref-protocol!: wire the VM's "derefable value" support to the
	// IDeref protocol + its -deref fn (called once from core after defining
	// IDeref). Thereafter any value whose type satisfies IDeref works with @/deref.

	// satisfies?: check if a value's type implements a protocol

	// defmulti*: create a multimethod (called by defmulti macro)

	// defmethod*: add a method to a multimethod (called by defmethod macro)

	// methods: return the method map of a multimethod
	methods, _ := vm.NativeFnType.Wrap(func(vs []vm.Value) (vm.Value, error) {
		if len(vs) != 1 {
			return vm.NIL, fmt.Errorf("wrong number of arguments %d", len(vs))
		}
		mf, ok := vs[0].(*vm.MultiFn)
		if !ok {
			return vm.NIL, fmt.Errorf("methods expected MultiFn")
		}
		return mf.Methods(), nil
	})

	// pr-str: print readably to string (with quotes on strings)

	// prn: print readably + newline through *out*
	prn := vm.NewCtxNativeFn("prn", func(ec *vm.ExecContext, vs []vm.Value) (vm.Value, error) {
		s, err := prThroughToString(vs, true)
		if err != nil {
			return vm.NIL, err
		}
		return vm.NIL, WriteToOut(ec, string(s.(vm.String))+"\n")
	})

	// prn-str: print readably + newline to string

	// print-str: print human-readably to string (no quotes on strings)

	// println-str: print human-readably + newline to string

	// re-find: find first match of regex in string

	// re-matches: match entire string against regex

	// re-seq: return lazy seq of all matches

	// require loads a namespace by name (like Clojure's require function for REPL use)
	// Supports: (require 'foo), (require '[foo :as f]), (require '[foo :refer [a b]])

	// find-ns returns the namespace with the given name, or nil

	// all-ns returns a list of all loaded namespaces

	// the-ns returns the namespace for a symbol, throwing if not found

	// ns-name returns the name of a namespace as a symbol
	nsName, _ := vm.NativeFnType.Wrap(func(vs []vm.Value) (vm.Value, error) {
		if len(vs) != 1 {
			return vm.NIL, fmt.Errorf("wrong number of arguments %d", len(vs))
		}
		ns, ok := vs[0].(*vm.Namespace)
		if !ok {
			return vm.NIL, fmt.Errorf("ns-name expected Namespace")
		}
		return vm.Symbol(ns.Name()), nil
	})

	// ns-publics returns a map of symbol -> Var for the public (non-private)
	// interned vars of a namespace, given either the namespace or a symbol
	// naming it (matching Clojure, which passes its arg through the-ns).

	// find-var: (find-var 'ns/name) -> the interned var in that namespace, or
	// nil if the namespace or the name is not found. integrant's default
	// init-key resolves a component fn from a qualified keyword via
	// (some-> (find-var sym) var-get).

	// get-method: (get-method multifn dispatch-val) -> the method fn that value
	// would select (exact match, else the default method), or nil. integrant's
	// can-expand-key? uses it to test whether a key has an expand-key method.

	// enumeration-seq: only reached by integrant's JVM-only classpath scanners
	// (resources/load-hierarchy/load-annotations). let-go has no java.util
	// Enumeration, so this is a compile-only stub — it lets those :clj defns
	// load, and fails loudly if actually called.

	// lazy-seq* creates a LazySeq from a thunk function

	// push-binding!/pop-binding! resolve against the *active* ExecContext
	// (ec.Invoke routes it in), so a `binding` form inside an isolated child
	// context pushes onto that context, not the shared root.
	pushBinding := vm.NewCtxNativeFn("push-binding!", func(ec *vm.ExecContext, vs []vm.Value) (vm.Value, error) {
		if len(vs) != 2 {
			return vm.NIL, fmt.Errorf("wrong number of arguments %d", len(vs))
		}
		v, ok := vs[0].(*vm.Var)
		if !ok {
			return vm.NIL, fmt.Errorf("push-binding expected Var")
		}
		ec.PushBinding(v, vs[1])
		return vm.NIL, nil
	})

	popBinding := vm.NewCtxNativeFn("pop-binding!", func(ec *vm.ExecContext, vs []vm.Value) (vm.Value, error) {
		if len(vs) != 1 {
			return vm.NIL, fmt.Errorf("wrong number of arguments %d", len(vs))
		}
		v, ok := vs[0].(*vm.Var)
		if !ok {
			return vm.NIL, fmt.Errorf("pop-binding expected Var")
		}
		ec.PopBinding(v)
		return vm.NIL, nil
	})

	boundFnStar := vm.NewCtxNativeFn("bound-fn*", func(ec *vm.ExecContext, vs []vm.Value) (vm.Value, error) {
		if len(vs) != 1 {
			return vm.NIL, fmt.Errorf("bound-fn* expects 1 arg")
		}
		fn, ok := vs[0].(vm.Fn)
		if !ok {
			return vm.NIL, fmt.Errorf("bound-fn* expected Fn")
		}
		// Capture the caller's bindings (not the root's) so bound-fn closes
		// over the dynamic scope active where it was created.
		snap := ec.BindingSnapshot()
		if len(snap) == 0 {
			return fn, nil
		}
		wrapped := vm.NewCtxNativeFn("", func(callEc *vm.ExecContext, args []vm.Value) (vm.Value, error) {
			// Overlay the captured vars on top of whatever's live in the
			// calling context, rather than replacing the whole dynamic scope
			// with a context seeded from `snap` alone: a var captured at
			// creation freezes to its creation-time value for this call, but
			// a var that was NOT captured (because nothing bound it at
			// creation time) keeps tracking the caller's current binding.
			//
			// This matters because "nothing was bound at creation" is a rare
			// case in practice — *file* (bound for the whole duration of
			// loading any file) is essentially always present in `snap`, so
			// building the call's context from `snap` alone used to freeze
			// every OTHER dynamic var (e.g. a test's `(binding [*x* 55]
			// ...)`) to its root value on every bound-fn call, even though
			// *x* itself was never part of what bound-fn captured.
			//
			// callEc.Child() — NOT callEc itself — is what gets the overlay:
			// callEc may be shared across concurrent callers (pmapv binds one
			// ec and hands it to every worker goroutine, unlike future*/go*
			// which each get a private child), so pushing/popping directly on
			// callEc's binding stack would let one worker's pop remove
			// another worker's still-live frame (pops are LIFO per var, not
			// per goroutine). Child() takes an immediate snapshot of
			// callEc's bindings into a brand-new, private stack, so the push
			// below can only ever be observed by this one invocation.
			//
			// Child() also carries callEc's structured-concurrency scope
			// forward (it copies src.scope — see ExecContext.Child in
			// pkg/vm/exec_context.go), so the call runs under the
			// *invoking* execution's scope rather than escaping to the
			// root scope: the same property upstream's bound-fn* fix
			// (scope ownership) needed an explicit SetScope call for.
			child := callEc.Child()
			for v, stack := range snap {
				for _, val := range stack {
					child.PushBinding(v, val)
				}
			}
			return child.Invoke(fn, args)
		})
		return wrapped, nil
	})

	metaf, _ := vm.NativeFnType.Wrap(func(vs []vm.Value) (vm.Value, error) {
		if len(vs) != 1 {
			return vm.NIL, fmt.Errorf("wrong number of arguments %d", len(vs))
		}
		if vs[0] == vm.NIL {
			return vm.NIL, nil
		}
		var m vm.Value = vm.NIL
		if mv, ok := vs[0].(interface{ Meta() vm.Value }); ok {
			m = mv.Meta()
		}
		// Reader-recorded position for list/cons forms (spec 4.2). Explicit
		// metadata wins on key collision; position only fills gaps.
		switch vs[0].(type) {
		case *vm.List, *vm.Cons:
			if info := vm.FormSource.Get(vs[0]); info != nil {
				pos := vm.EmptyPersistentMap.
					Assoc(vm.Keyword("line"), vm.MakeInt(info.Line+1)).(*vm.PersistentMap).
					Assoc(vm.Keyword("column"), vm.MakeInt(info.Column+1)).(*vm.PersistentMap)
				if m == vm.NIL {
					return pos, nil
				}
				if pm, ok := m.(*vm.PersistentMap); ok {
					merged := pos
					seq := pm.Seq()
					for seq != nil && seq != vm.EmptyList {
						if k, v, ok := vm.MapEntryKV(seq.First()); ok {
							merged = merged.Assoc(k, v).(*vm.PersistentMap)
						}
						seq = seq.Next()
					}
					return merged, nil
				}
			}
		}
		return m, nil
	})

	// throw

	// ex-info

	// ex-message

	// ex-data

	// ex-cause

	// transformer-seq* — (transformer-seq* xform coll) → lazy seq
	// Lazily pulls elements from coll through the transducer xform.
	// Uses a buffer-based approach: each source element may produce 0, 1, or many outputs.
	transformerSeq, _ := vm.NativeFnType.Wrap(func(vs []vm.Value) (vm.Value, error) {
		if len(vs) != 2 {
			return vm.NIL, fmt.Errorf("transformer-seq* expects 2 args")
		}
		xformFn, ok := vm.AsFn(vs[0])
		if !ok {
			return vm.NIL, fmt.Errorf("transformer-seq* expected xform Fn")
		}

		src, err := seqOf(vs[1])
		if err != nil {
			return vm.NIL, err
		}
		if src == nil {
			return vm.EmptyList, nil
		}

		// Shared mutable state
		type tstate struct {
			src     vm.Seq
			buf     []vm.Value // output items waiting to be yielded
			xf      vm.Fn      // the xform'd reducing fn
			done    bool       // completion called
			stopped bool       // early termination via reduced
		}

		// The base reducing fn just appends to the buffer.
		// We pass a pointer to the state's buf so the rf can append.
		st := &tstate{src: src}

		bufRf, _ := vm.NativeFnType.Wrap(func(args []vm.Value) (vm.Value, error) {
			switch len(args) {
			case 0:
				return vm.NIL, nil // init
			case 1:
				return args[0], nil // completion — identity
			case 2:
				// step: accumulate the output item
				st.buf = append(st.buf, args[1])
				return args[0], nil // return accumulator unchanged
			}
			return vm.NIL, nil
		})

		xfResult, err := xformFn.Invoke([]vm.Value{bufRf})
		if err != nil {
			return vm.NIL, err
		}
		xf, ok := xfResult.(vm.Fn)
		if !ok {
			return vm.NIL, fmt.Errorf("xform did not return a function")
		}
		st.xf = xf

		// Pull from source through xform until buf has items or source is exhausted
		fillBuf := func() {
			for len(st.buf) == 0 && st.src != nil && !st.stopped {
				item := st.src.First()
				st.src = st.src.Next()

				result, err := st.xf.Invoke([]vm.Value{vm.NIL, item})
				if err != nil {
					st.stopped = true
					return
				}

				if vm.IsReduced(result) {
					st.stopped = true
					st.src = nil
				}
			}

			// Source exhausted or stopped — call completion to flush
			if (st.src == nil || st.stopped) && !st.done {
				st.done = true
				st.xf.Invoke([]vm.Value{vm.NIL}) // completion arity
			}
		}

		// Build lazy seq that drains the buffer
		var buildSeq func() *vm.LazySeq
		buildSeq = func() *vm.LazySeq {
			thunk, _ := vm.NativeFnType.Wrap(func(_ []vm.Value) (vm.Value, error) {
				// Drain buffer first
				if len(st.buf) > 0 {
					item := st.buf[0]
					st.buf = st.buf[1:]
					return vm.NewCons(item, buildSeq()), nil
				}
				// Buffer empty — pull more from source
				fillBuf()
				if len(st.buf) == 0 {
					return nil, nil // done
				}
				item := st.buf[0]
				st.buf = st.buf[1:]
				return vm.NewCons(item, buildSeq()), nil
			})
			return vm.NewLazySeq(thunk.(vm.Fn))
		}

		return buildSeq(), nil
	})

	// delay — (delay body) is a macro in core.lg, but we need delay* as the constructor

	// force — deref a delay (or return value if not a delay)

	// delay? — test if value is a Delay

	// realized? — test if a Delay, Promise, Future, or LazySeq has been realized

	// volatile! — create a volatile mutable box

	// vreset! — set volatile value

	// vswap! — apply fn to volatile value: (vswap! vol f args...)
	vswap := vm.NewCtxNativeFn("vswap!", func(ec *vm.ExecContext, vs []vm.Value) (vm.Value, error) {
		if len(vs) < 2 {
			return vm.NIL, fmt.Errorf("vswap! expects at least 2 args")
		}
		v, ok := vs[0].(*vm.Volatile)
		if !ok {
			return vm.NIL, fmt.Errorf("vswap! expected Volatile")
		}
		fn, ok := vm.AsFn(vs[1])
		if !ok {
			return vm.NIL, fmt.Errorf("vswap! expected Fn")
		}
		args := make([]vm.Value, 1+len(vs)-2)
		args[0] = v.Deref()
		copy(args[1:], vs[2:])
		result, err := ec.Invoke(fn, args)
		if err != nil {
			return vm.NIL, err
		}
		return v.Reset(result), nil
	})

	// reduced — wrap a value to signal early termination

	// reduced? — test if value is Reduced

	// compare — generic comparison: -1, 0, 1
	comparef, _ := vm.NativeFnType.Wrap(func(vs []vm.Value) (vm.Value, error) {
		if len(vs) != 2 {
			return vm.NIL, fmt.Errorf("compare expects 2 args")
		}
		c, err := vm.DefaultCompare(vs[0], vs[1])
		if err != nil {
			return vm.NIL, err
		}
		return vm.MakeInt(c), nil
	})

	// print — print human-readably through *out*, no newline
	printf := vm.NewCtxNativeFn("print", func(ec *vm.ExecContext, vs []vm.Value) (vm.Value, error) {
		s, err := prThroughToString(vs, false)
		if err != nil {
			return vm.NIL, err
		}
		return vm.NIL, WriteToOut(ec, string(s.(vm.String)))
	})

	// pr — print readably through *out*, no newline
	prf := vm.NewCtxNativeFn("pr", func(ec *vm.ExecContext, vs []vm.Value) (vm.Value, error) {
		s, err := prThroughToString(vs, true)
		if err != nil {
			return vm.NIL, err
		}
		return vm.NIL, WriteToOut(ec, string(s.(vm.String)))
	})

	// println — print human-readably through *out* with newline
	printlnf := vm.NewCtxNativeFn("println", func(ec *vm.ExecContext, vs []vm.Value) (vm.Value, error) {
		s, err := prThroughToString(vs, false)
		if err != nil {
			return vm.NIL, err
		}
		return vm.NIL, WriteToOut(ec, string(s.(vm.String))+"\n")
	})

	// --- Bitwise ops ---

	// re-groups — find all submatch groups: (re-groups regex str) → vector of [match group1 group2 ...]

	// promise — create a promise

	// deliver — deliver a value to a promise

	// future — run body in a goroutine, return a promise that delivers the result
	// (future* thunk) — internal, macro wraps body
	futureStar := vm.NewCtxNativeFn("future*", func(ec *vm.ExecContext, vs []vm.Value) (vm.Value, error) {
		if len(vs) != 1 {
			return vm.NIL, fmt.Errorf("future* expects 1 arg (thunk fn)")
		}
		fn, ok := vs[0].(vm.Fn)
		if !ok {
			return vm.NIL, fmt.Errorf("future* expected Fn")
		}
		// Each future runs under its own child context, seeded from a snapshot
		// of the spawning context's current bindings. Capturing the caller's ec
		// (not the root) means a future spawned inside another future inherits
		// the enclosing dynamic bindings; concurrent futures still cannot see or
		// clobber each other's, since each gets an independent child stack.
		child := ec.Child()
		p := vm.NewPromise()
		ec.Scope().Go(func(ctx context.Context) {
			v, err := child.Invoke(fn, nil)
			if err != nil {
				p.Deliver(vm.NIL)
			} else {
				p.Deliver(v)
			}
		})
		return p, nil
	})

	// add-tap / remove-tap / tap> — debug tap queue (synchronous)

	// add-watch — (add-watch atom-or-var key fn)

	// remove-watch — (remove-watch atom-or-var key)

	// alter-meta! — (alter-meta! ref f & args)
	alterMeta := vm.NewCtxNativeFn("alter-meta!", func(ec *vm.ExecContext, vs []vm.Value) (vm.Value, error) {
		if len(vs) < 2 {
			return vm.NIL, fmt.Errorf("alter-meta! expects at least 2 args")
		}
		fn, ok := vm.AsFn(vs[1])
		if !ok {
			return vm.NIL, fmt.Errorf("alter-meta! expected Fn")
		}
		fn = ec.Bind(fn)
		switch ref := vs[0].(type) {
		case *vm.Atom:
			return ref.AlterMeta(fn, vs[2:])
		case *vm.Var:
			return ref.AlterMeta(fn, vs[2:])
		case *vm.Namespace:
			rest := vs[2:]
			var out vm.Value
			err := ref.AlterMeta(func(cur vm.Value) (vm.Value, error) {
				allArgs := append([]vm.Value{cur}, rest...)
				v, err := fn.Invoke(allArgs)
				if err != nil {
					return nil, err
				}
				out = v
				return v, nil
			})
			if err != nil {
				return vm.NIL, err
			}
			return out, nil
		default:
			return vm.NIL, fmt.Errorf("alter-meta! expected Atom or Var")
		}
	})

	// subvec — (subvec v start) or (subvec v start end)

	// fn? — test if value is callable
	isFn, _ := vm.NativeFnType.Wrap(func(vs []vm.Value) (vm.Value, error) {
		if len(vs) != 1 {
			return vm.FALSE, nil
		}
		// fn? returns true only for actual functions, not all IFn implementors
		// (keywords, maps, sets, vectors are invokable but are not fn?)
		switch vs[0].(type) {
		case *vm.NativeFn, *vm.Func, *vm.Closure, *vm.MultiArityFn, *vm.MultiFn, *vm.MetaFn:
			return vm.TRUE, nil
		default:
			return vm.FALSE, nil
		}
	})

	// double? — true only for float64 values; float? accepts float32 and float64.

	// instance? — type check (simplified: checks if type name matches)

	// ifn? — true if value implements Fn (invokable: functions, keywords, maps, sets, vectors)

	// identical? — reference/value identity

	// any? — returns true for everything (every value satisfies any?)

	// unreduced — unwrap Reduced, or return value as-is

	// ensure-reduced — if already Reduced, return as-is; otherwise wrap

	ns := vm.NewNamespace(NameCoreNS)

	// vars
	CurrentNS = ns.Def("*ns*", ns)
	ns.Def("*compiling-aot*", vm.FALSE)
	ns.Def("*in-wasm*", vm.FALSE)
	uncheckedMath := ns.Def("*unchecked-math*", vm.FALSE)
	uncheckedMath.SetDynamic()
	uncheckedMath.SetMeta(vm.NewPersistentMap([]vm.Value{
		vm.Keyword("dynamic"), vm.TRUE,
		vm.Keyword("doc"), vm.String("When truthy at compile time, + - * inc dec compile to their wrapping unchecked-* counterparts. Identity arities ((+) (*) (+ x) (* x)) are left alone, (- x) becomes unchecked-negate, and higher arities left-nest. Float arguments keep float arithmetic."),
	}))
	warnOnReflection := ns.Def("*warn-on-reflection*", vm.FALSE)
	warnOnReflection.SetDynamic()
	warnOnReflection.SetMeta(vm.NewPersistentMap([]vm.Value{
		vm.Keyword("dynamic"), vm.TRUE,
		vm.Keyword("doc"), vm.String("Warns once per source site when let-go misses a known static host/direct/native dispatch path; this is not JVM reflection."),
	}))
	// The user's command-line arguments — the positionals after the script —
	// as a seq of strings, or nil when there are none. Set by lg at startup
	// (see commandLineArgsValue in lg.go); os/args remains the full process
	// argv. nil is the correct default for core bootstrap, AOT compilation,
	// and the REPL.
	ns.Def("*command-line-args*", vm.NIL)
	ns.Def("Object", vm.AnyType)
	// True if the host terminal renders ANSI escape sequences. Defaults to
	// true; flipped to false on platforms that don't (e.g. plan9 / rio —
	// see term_plan9.go).
	ns.Def("*ansi?*", vm.TRUE)

	// Bootstrap no-op ns macro so source files can declare namespaces before core macro is loaded.
	// Expands (ns name ...) to (in-ns 'name), ignoring options.
	nsMacro, _ := vm.NativeFnType.Wrap(func(vs []vm.Value) (vm.Value, error) {
		if len(vs) < 1 {
			return vm.NIL, nil
		}
		nameSym, ok := vs[0].(vm.Symbol)
		if !ok {
			return vm.NIL, nil
		}
		quoteSym := vm.Symbol("quote")
		listOf := func(elems ...vm.Value) vm.Value {
			var s vm.Seq = vm.EmptyList
			for i := len(elems) - 1; i >= 0; i-- {
				s = s.Cons(elems[i])
			}
			return s
		}
		quoteOf := func(v vm.Value) vm.Value { return listOf(quoteSym, v) }

		// Expand to (do (in-ns 'name) <require/refer/alias forms…>). This is the
		// BOOTSTRAP ns macro — the full ns macro in core.lg supersedes it once
		// defined. Historically it only emitted (in-ns …) and silently dropped
		// :require, so a namespace loaded before core.lg's macro (i.e. core
		// itself) could not import dependencies. It now honors :require so
		// clojure.core can pull in its lg-specific primitives (let-go.types).
		// Other clauses (docstring, :refer-clojure, :gen-class) are ignored here;
		// the full macro handles them for everything loaded after core.
		forms := []vm.Value{
			vm.Symbol("do"),
			listOf(vm.Symbol("in-ns"), quoteOf(nameSym)),
		}
		for _, body := range vs[1:] {
			clause, err := vm.SeqToSlice(body)
			if err != nil || len(clause) == 0 || clause[0] != vm.Keyword("require") {
				continue
			}
			for _, spec := range clause[1:] {
				if lib, ok := spec.(vm.Symbol); ok {
					forms = append(forms, listOf(vm.Symbol("require"), quoteOf(lib)))
					continue
				}
				arr, ok := spec.(vm.ArrayVector)
				if !ok || len(arr) == 0 {
					continue
				}
				lib, ok := arr[0].(vm.Symbol)
				if !ok {
					continue
				}
				forms = append(forms, listOf(vm.Symbol("require"), quoteOf(lib)))
				for i := 1; i+1 < len(arr); i += 2 {
					opt, _ := arr[i].(vm.Keyword)
					val := arr[i+1]
					switch opt {
					case vm.Keyword("as"):
						if a, ok := val.(vm.Symbol); ok {
							forms = append(forms, listOf(vm.Symbol("alias"), quoteOf(a), quoteOf(lib)))
						}
					case vm.Keyword("refer"):
						if val == vm.Keyword("all") {
							forms = append(forms, listOf(vm.Symbol("use"), quoteOf(lib)))
						} else if syms, ok := val.(vm.ArrayVector); ok {
							quoted := make(vm.ArrayVector, len(syms))
							for j := range syms {
								quoted[j] = quoteOf(syms[j])
							}
							forms = append(forms, listOf(vm.Symbol("refer-list"), quoteOf(lib), quoted))
						}
					}
				}
			}
		}
		return listOf(forms...), nil
	})
	// Mark as macro
	_ = ns.Def("ns", nsMacro)
	(ns.Lookup("ns").(*vm.Var)).SetMacro()

	// primitive fns

	ns.Def("=", equals)
	ns.Def("not=", notEq)
	// The comparison binops are the real Clojure names and stay in clojure.core.
	// They ARE the primitives (previously core.lg aliased `(def > gt)`); their
	// lg-ism spellings gt/lt/ge/le move to let-go.core below. (purify-clojure-core ②)
	ns.Def(">", gt)
	ns.Def("<", lt)
	ns.Def(">=", ge)
	ns.Def("<=", le)

	// and/or are now macros in core.lg (short-circuiting)
	// ns.Def("and", and)
	// ns.Def("or", or)

	ns.Def("in-ns", inNs)
	ns.Def("name", name)
	ns.Def("namespace", namespace)

	ns.Def("vec", vec)
	ns.Def("list", list)
	ns.Def("hash-set", hashSet)

	ns.Def("seq", seq)
	ns.Def("seq?", isSeq)

	// basic predicates needed during early core bootstrap
	ns.Def("coll?", isColl)

	ns.Def("update", update)
	ns.Def("conj", conj)
	ns.Def("first", first)
	ns.Def("next", next)
	ns.Def("rest", rest)
	ns.Def("get", get)
	ns.Def("nth", nthf)

	ns.Def("map*", mapf)
	ns.Def("mapv", mapv)
	parMapV := vm.NewCtxNativeFn("pmapv", parallelMapV)
	ns.Def("pmapv", parMapV)
	// reduce is registered by RegisterGeneratedPrimitives from the //lg:native
	// Reduce/Reduce3 decls; a second hand-registration here would be silently
	// overwritten by it (the generated registrar drains last).
	ns.Def("some", some)

	ns.Def("println", printlnf)

	ns.Def("type", typef)

	ns.Def("apply*", apply)
	ns.Def("deref", deref)

	ns.Def("swap!", swap)
	ns.Def("swap-vals!", swapVals)

	// now/lines are lg-isms → let-go.core (see the lgCore block below).

	// parse-int is an lg-ism → let-go.core; parse-long is the Clojure name.
	ns.Def("parse-long", parseInt)

	ns.Def("compare", comparef)
	ns.Def("sort", sort)

	// async
	ns.Def("go*", gof)
	ns.Def(">!", chanput)
	ns.Def("<!", changet)
	ns.Def(">!!", chanput)
	ns.Def("<!!", changet)
	ns.Def("scope-open", scopeOpen)
	ns.Def("scope-cancelled?", scopeCancelled)

	ns.Def("int", intf)
	ns.Def("byte", intf)
	ns.Def("short", intf)

	ns.Def("str", str)
	ns.Def("split", split)
	// str-replace-first is an lg-ism → let-go.core (lgCore block below).
	// namespace utilities
	ns.Def("trim", trimf)
	ns.Def("triml", trimlf)
	ns.Def("trimr", trimrf)
	// upper-case is registered into clojure.string by RegisterGeneratedPrimitives
	ns.Def("lower-case", lowerCase)
	ns.Def("upper-case", upperCase)
	ns.Def("starts-with?", startsWith)
	ns.Def("ends-with?", endsWith)
	ns.Def("includes?", includesStr)
	ns.Def("subs", subs)
	ns.Def("random-uuid", randomUUID)
	installHierarchyBuiltins(ns)

	// Comparable: the extensible ordering protocol (Clojure-compat). compare,
	// sort, and sorted-set all funnel through vm.DefaultCompare, so wiring the
	// protocol into its fallback hook makes all three dispatch to user types —
	// matching Clojure, where compare uses Comparable and sort/sorted-set use
	// compare. Dispatch is on the first arg only (Clojure's a.compareTo(b)).
	// Created here (mirroring io's IReadable in ions.go) so the same *vm.Protocol
	// object is shared by extend-type* (which mutates it) and the hook.
	comparableProto := vm.NewProtocol("Comparable", []vm.Symbol{"compare-to"})
	vm.ComparableFallback = func(a, b vm.Value) (int, bool, error) {
		impl, ok := comparableProto.Lookup(vm.Symbol("compare-to"), a)
		if !ok {
			return 0, false, nil
		}
		r, err := impl.Invoke([]vm.Value{a, b})
		if err != nil {
			return 0, true, err
		}
		n, ok := r.(vm.Int)
		if !ok {
			return 0, true, fmt.Errorf("compare-to must return an integer, got %s", r.Type().Name())
		}
		switch {
		case n < 0:
			return -1, true, nil
		case n > 0:
			return 1, true, nil
		default:
			return 0, true, nil
		}
	}
	ns.Def("Comparable", comparableProto)
	ns.Def("compare-to", vm.NewProtocolFn(comparableProto, "compare-to"))
	ns.Def("methods", methods)
	ns.Def("-print-method-default", printMethodDefault)
	ns.Def("prn", prn)
	ns.Def("ns-name", nsName)

	ns.Def("meta", metaf)
	ns.Def("push-binding!", pushBinding)
	ns.Def("pop-binding!", popBinding)
	ns.Def("bound-fn*", boundFnStar)

	ns.Def("vswap!", vswap)
	// bigint — coerce to BigInt

	// bigint?/big-int? — test if value is BigInt. Clojure core does not expose
	// a BigInt-specific predicate; big-int? is useful for compatibility suites.
	isBigInt, _ := vm.NativeFnType.Wrap(func(vs []vm.Value) (vm.Value, error) {
		if len(vs) != 1 {
			return vm.FALSE, nil
		}
		return vm.Boolean(vm.IsBigInt(vs[0])), nil
	})

	// bigint?/big-int? are lg-isms → let-go.types (lgTypes block below).

	// ratio? — test if value is Ratio

	// decimal? — test if value is BigDecimal

	// sorted? — test if value is a sorted collection

	// map? — test if value is a map (hash or sorted)

	// set? — test if value is a set (hash or sorted)

	// map-entry? — test if value is a key/value pair from a map

	// lazy-seq? — test if value is a thunk-backed lazy seq. LazySeq.Type()
	// reports ListType for print/seq compatibility, so user-side type
	// checks can't reach the underlying Go type; this predicate does.

	// reversible? — test if value supports rseq

	// rseq — reverse seq for sorted collections and vectors

	// numerator — return numerator of a Ratio

	// denominator — return denominator of a Ratio

	// bigdec — coerce to BigDecimal

	// rationalize — convert to Ratio

	ns.Def("transformer-seq*", transformerSeq)
	ns.Def("compare", comparef)
	ns.Def("fn?", isFn)
	ns.Def("future*", futureStar)
	ns.Def("alter-meta!", alterMeta)
	ns.Def("print", printf)
	// flush — flush *out*, the way term/flush does.
	ns.Def("flush", vm.NewCtxNativeFn("flush", func(ec *vm.ExecContext, vs []vm.Value) (vm.Value, error) {
		if len(vs) != 0 {
			return vm.NIL, fmt.Errorf("flush expects no args")
		}
		return vm.NIL, flushOut(ec)
	}))
	ns.Def("pr", prf)

	// quot — integer division (truncated toward zero)

	// rem — remainder of truncated division (sign follows dividend)

	// hash — returns the hash code of a value

	// parse-double — parse string to float

	// parse-boolean — parse "true"/"false" to boolean

	// NaN? — test if value is NaN

	// infinite? — test if value is +/-Inf

	// boolean? — test if value is boolean

	// char? — test if value is char

	// var? — test if value is a var

	// string/index-of — find first rune index of substring/char
	indexOf, _ := vm.NativeFnType.Wrap(func(vs []vm.Value) (vm.Value, error) {
		if len(vs) < 2 || len(vs) > 3 {
			return vm.NIL, fmt.Errorf("wrong number of arguments %d", len(vs))
		}
		s, ok := vs[0].(vm.String)
		if !ok {
			return vm.NIL, fmt.Errorf("index-of expected String as first arg")
		}
		var needle string
		switch v := vs[1].(type) {
		case vm.String:
			needle = string(v)
		case vm.Char:
			needle = string(rune(v))
		default:
			return vm.NIL, fmt.Errorf("index-of expected String or Char as second arg")
		}
		start := 0
		if len(vs) == 3 {
			from, ok := vs[2].(vm.Int)
			if !ok {
				return vm.NIL, fmt.Errorf("index-of expected Int as third arg")
			}
			start = int(from)
		}
		str := string(s)
		if !vm.ByteSearchable(needle) {
			strRunes := []rune(str)
			if start < 0 || start > len(strRunes) {
				return vm.NIL, nil
			}
			idx := runeIndex(strRunes[start:], []rune(needle))
			if idx == -1 {
				return vm.NIL, nil
			}
			return vm.MakeInt(idx + start), nil
		}
		// Search bytes from start's byte offset and count runes up to the
		// hit, instead of converting the whole string to []rune per call.
		bstart, ok := vm.RuneOffset(str, start)
		if !ok {
			return vm.NIL, nil
		}
		idx := strings.Index(str[bstart:], needle)
		if idx == -1 {
			return vm.NIL, nil
		}
		return vm.MakeInt(start + utf8.RuneCountInString(str[bstart:bstart+idx])), nil
	})
	ns.Def("index-of", indexOf)

	// string/last-index-of — find last rune index of substring/char
	lastIndexOf, _ := vm.NativeFnType.Wrap(func(vs []vm.Value) (vm.Value, error) {
		if len(vs) < 2 || len(vs) > 3 {
			return vm.NIL, fmt.Errorf("wrong number of arguments %d", len(vs))
		}
		s, ok := vs[0].(vm.String)
		if !ok {
			return vm.NIL, fmt.Errorf("last-index-of expected String as first arg")
		}
		var needle string
		switch v := vs[1].(type) {
		case vm.String:
			needle = string(v)
		case vm.Char:
			needle = string(rune(v))
		default:
			return vm.NIL, fmt.Errorf("last-index-of expected String or Char as second arg")
		}
		end := -1 // rune index the match must end by; -1 means the whole string
		if len(vs) == 3 {
			from, ok := vs[2].(vm.Int)
			if !ok {
				return vm.NIL, fmt.Errorf("last-index-of expected Int as third arg")
			}
			// Nothing is found before index 0, as in Clojure. The empty
			// needle at from -1 keeps let-go's existing 0 (Java returns -1).
			if from < 0 {
				if needle == "" && from == -1 {
					return vm.MakeInt(0), nil
				}
				return vm.NIL, nil
			}
			end = int(from) + 1
		}
		str := string(s)
		if !vm.ByteSearchable(needle) {
			strRunes := []rune(str)
			if end < 0 || end > len(strRunes) {
				end = len(strRunes)
			}
			idx := runeLastIndex(strRunes[:end], []rune(needle))
			if idx == -1 {
				return vm.NIL, nil
			}
			return vm.MakeInt(idx), nil
		}
		bend := len(str)
		if end >= 0 {
			if bo, ok := vm.RuneOffset(str, end); ok {
				bend = bo
			}
		}
		idx := strings.LastIndex(str[:bend], needle)
		if idx == -1 {
			return vm.NIL, nil
		}
		return vm.MakeInt(utf8.RuneCountInString(str[:idx])), nil
	})
	ns.Def("last-index-of", lastIndexOf)

	// --- Array operations ---

	// Helper: build a typed array from size or seq

	intArrayf, _ := vm.NativeFnType.Wrap(func(vs []vm.Value) (vm.Value, error) {
		return buildArray(vm.ArrayInt, vs)
	})
	ns.Def("int-array", intArrayf)
	ns.Def("long-array", intArrayf)

	doubleArrayf, _ := vm.NativeFnType.Wrap(func(vs []vm.Value) (vm.Value, error) {
		return buildArray(vm.ArrayFloat, vs)
	})
	ns.Def("double-array", doubleArrayf)
	ns.Def("float-array", doubleArrayf)

	// make-array — (make-array type size)

	// aget — (aget arr idx) or (aget arr idx idx2 ...)

	// aset — (aset arr idx val)

	// alength — (alength arr)

	// aclone — (aclone arr)

	// to-array — (to-array coll) creates object-array from seq
	toArrayf, _ := vm.NativeFnType.Wrap(func(vs []vm.Value) (vm.Value, error) {
		if len(vs) != 1 {
			return vm.NIL, fmt.Errorf("wrong number of arguments %d", len(vs))
		}
		s, serr := seqOf(vs[0])
		if serr != nil {
			return vm.NIL, serr
		}
		if s == nil {
			return vm.NewObjectArray(0), nil
		}
		var vals []vm.Value
		for ; s != nil; s = s.Next() {
			vals = append(vals, s.First())
		}
		return vm.NewObjectArrayFrom(vals), nil
	})
	ns.Def("to-array", toArrayf)

	// into-array — (into-array seq) or (into-array type seq)
	intoArrayf, _ := vm.NativeFnType.Wrap(func(vs []vm.Value) (vm.Value, error) {
		if len(vs) == 1 {
			return toArrayf.(*vm.NativeFn).Invoke(vs)
		}
		if len(vs) != 2 {
			return vm.NIL, fmt.Errorf("wrong number of arguments %d", len(vs))
		}
		kw, ok := vs[0].(vm.Keyword)
		if !ok {
			// If not a keyword, just make object-array from second arg
			return buildArray(vm.ArrayObject, vs[1:])
		}
		switch string(kw) {
		case "byte":
			return buildArray(vm.ArrayByte, vs[1:])
		case "int", "long":
			return buildArray(vm.ArrayInt, vs[1:])
		case "double", "float":
			return buildArray(vm.ArrayFloat, vs[1:])
		case "object":
			return buildArray(vm.ArrayObject, vs[1:])
		}
		return vm.NIL, fmt.Errorf("unknown array type: %s", kw)
	})
	ns.Def("into-array", intoArrayf)

	// bytes — coerce string to byte-array

	// base64-encode — (base64-encode x) → standard padded base64 String. x is a
	// String or byte-array; pairs with the byte-array sinks and read-bytes.
	b64encodef, _ := vm.NativeFnType.Wrap(func(vs []vm.Value) (vm.Value, error) {
		if len(vs) != 1 {
			return vm.NIL, fmt.Errorf("wrong number of arguments %d", len(vs))
		}
		data, ok := asBytes(vs[0])
		if !ok {
			return vm.NIL, fmt.Errorf("base64-encode expects String or byte-array, got %s", vs[0].Type().Name())
		}
		return vm.String(base64.StdEncoding.EncodeToString(data)), nil
	})
	// base64-* are lg-isms → let-go.core (lgCore block below).

	// base64-decode — (base64-decode s) → byte-array of the decoded bytes.
	b64decodef, _ := vm.NativeFnType.Wrap(func(vs []vm.Value) (vm.Value, error) {
		if len(vs) != 1 {
			return vm.NIL, fmt.Errorf("wrong number of arguments %d", len(vs))
		}
		s, ok := vs[0].(vm.String)
		if !ok {
			return vm.NIL, fmt.Errorf("base64-decode expects String")
		}
		data, derr := base64.StdEncoding.DecodeString(string(s))
		if derr != nil {
			return vm.NIL, fmt.Errorf("base64-decode: %w", derr)
		}
		return vm.NewByteArrayFrom(data), nil
	})
	// base64-decode → let-go.core.

	// base64url-encode — (base64url-encode x) → URL-safe base64 String, no
	// padding (RFC 4648 §5, the "base64url"/JWT alphabet). Unlike base64-encode,
	// the output is safe in URL query params, env vars, and filenames: it uses
	// -_ instead of +/ and omits = padding, so it needs no percent-encoding.
	b64urlencodef, _ := vm.NativeFnType.Wrap(func(vs []vm.Value) (vm.Value, error) {
		if len(vs) != 1 {
			return vm.NIL, fmt.Errorf("wrong number of arguments %d", len(vs))
		}
		data, ok := asBytes(vs[0])
		if !ok {
			return vm.NIL, fmt.Errorf("base64url-encode expects String or byte-array, got %s", vs[0].Type().Name())
		}
		return vm.String(base64.RawURLEncoding.EncodeToString(data)), nil
	})
	// base64url-encode → let-go.core.

	// base64url-decode — (base64url-decode s) → byte-array. Inverse of
	// base64url-encode; decodes URL-safe base64 with or without padding.
	b64urldecodef, _ := vm.NativeFnType.Wrap(func(vs []vm.Value) (vm.Value, error) {
		if len(vs) != 1 {
			return vm.NIL, fmt.Errorf("wrong number of arguments %d", len(vs))
		}
		s, ok := vs[0].(vm.String)
		if !ok {
			return vm.NIL, fmt.Errorf("base64url-decode expects String")
		}
		data, derr := decodeBase64URL(string(s))
		if derr != nil {
			return vm.NIL, fmt.Errorf("base64url-decode: %w", derr)
		}
		return vm.NewByteArrayFrom(data), nil
	})
	// base64url-decode → let-go.core.

	// ints — coerce seq to int-array
	intsf, _ := vm.NativeFnType.Wrap(func(vs []vm.Value) (vm.Value, error) {
		if len(vs) != 1 {
			return vm.NIL, fmt.Errorf("wrong number of arguments %d", len(vs))
		}
		if a, ok := vs[0].(*vm.TypedArray); ok && a.Kind() == vm.ArrayInt {
			return a, nil
		}
		return buildArray(vm.ArrayInt, vs)
	})
	ns.Def("ints", intsf)
	ns.Def("longs", intsf)

	// doubles — coerce seq to double-array

	// array? — type predicate
	isArrayf, _ := vm.NativeFnType.Wrap(func(vs []vm.Value) (vm.Value, error) {
		if len(vs) != 1 {
			return vm.FALSE, nil
		}
		_, ok := vs[0].(*vm.TypedArray)
		return vm.Boolean(ok), nil
	})
	// array? is an lg-ism → let-go.types (lgTypes block below).

	// bytes?: true iff the value is a byte-kind TypedArray (backing []byte).
	// array? doesn't distinguish element kind, and a TypedArray's Kind() is
	// not reachable from .lg, so this lives in Go alongside array?.

	// alter-var-root — alter a var's root binding via (f root & args).
	// Reads/writes the root, bypassing any current dynamic binding.
	// TODO: the read/apply/write is not atomic. let-go evaluates synchronously
	// today, so contention does not arise. If concurrent evaluation is added,
	// centralize the read/apply/write under Var-level synchronization.
	alterVarRoot := vm.NewCtxNativeFn("alter-var-root", func(ec *vm.ExecContext, vs []vm.Value) (vm.Value, error) {
		if len(vs) < 2 {
			return vm.NIL, fmt.Errorf("alter-var-root expects at least 2 args")
		}
		v, ok := vs[0].(*vm.Var)
		if !ok {
			return vm.NIL, fmt.Errorf("alter-var-root expects a Var")
		}
		fn, ok := vm.AsFn(vs[1])
		if !ok {
			return vm.NIL, fmt.Errorf("alter-var-root expects a function")
		}
		result, err := v.AlterRootArgs(ec.Bind(fn), vs[2:])
		if err != nil {
			return vm.NIL, err
		}
		return result, nil
	})
	ns.Def("alter-var-root", alterVarRoot)

	// var-get — get the value of a Var

	// bound? — true when the var has a bound value: a root binding or an active
	// dynamic binding (matching Clojure). Distinguishes a forward-declared/
	// compiler-interned var from one that has actually been set, which `defonce`
	// relies on.

	// -copy-form-source! carries reader source metadata across macro and IR
	// rewrites which necessarily allocate a fresh list. It is intentionally a
	// core implementation detail: ordinary metadata cannot represent the
	// side-table spans retained by FormSource.

	warnReflection := vm.NewCtxNativeFn("-warn-reflection!", func(ec *vm.ExecContext, vs []vm.Value) (vm.Value, error) {
		if len(vs) != 3 {
			return vm.NIL, fmt.Errorf("-warn-reflection! expects source, kind, and reason")
		}
		kind := strings.TrimPrefix(vs[1].String(), ":")
		reason := strings.Trim(vs[2].String(), "\"")
		emitReflectionWarningValue(ec, vs[0], kind, reason)
		return vm.NIL, nil
	})
	ns.Def("-warn-reflection!", warnReflection)

	// macroexpand — expand a macro form once
	macroexpandf := vm.NewCtxNativeFn("macroexpand", func(ec *vm.ExecContext, vs []vm.Value) (vm.Value, error) {
		if len(vs) != 1 {
			return vm.NIL, fmt.Errorf("macroexpand expects 1 arg")
		}
		form := vs[0]
		// Accept *vm.List or any other vm.Seq (Cons, LazySeq). The cond
		// macro expands one step into (if ... (cons 'cond rest)); the
		// inner (cons 'cond ...) is a *vm.Cons, so the old *vm.List-only
		// check left it unexpanded.
		s, err := seqOf(form)
		if err != nil || s == nil {
			return form, nil
		}
		first := s.First()
		if first == nil {
			return form, nil
		}
		sym, ok := first.(vm.Symbol)
		if !ok {
			return form, nil
		}
		// Resolve the symbol to a var
		symStr := string(sym)
		var resolved *vm.Var
		if strings.Contains(symStr, "/") {
			parts := strings.SplitN(symStr, "/", 2)
			// Resolve the namespace part. Honor PER-NAMESPACE aliases of the
			// current ns first (mirrors the compiler): `(require '[gogen :as g])`
			// registers `g` on the requiring ns, NOT the global alias table — so a
			// global-only lookup leaves aliased macro calls like `g/gquote`
			// unexpanded, which is exactly what stalled expand-all in the IR
			// pipeline. Fall back to the global alias map / direct ns name.
			var rns *vm.Namespace
			if cur, ok := CurrentNS.Deref().(*vm.Namespace); ok && cur != nil {
				rns = cur.ResolveAlias(vm.Symbol(parts[0]))
			}
			if rns == nil {
				nsMu.RLock()
				rns = nsRegistry[resolveNSAlias(parts[0])]
				nsMu.RUnlock()
			}
			if rns != nil {
				if v := rns.Lookup(vm.Symbol(parts[1])); v != vm.NIL {
					resolved, _ = v.(*vm.Var)
				}
			}
		} else {
			// Unqualified: resolve through the CURRENT namespace first — Clojure
			// resolves the leading symbol via *ns*, whose mappings include the
			// core refers, so a macro defined in the current ns expands. Fall
			// back to clojure.core directly so core macros still expand when *ns*
			// doesn't refer core (e.g. during bootstrap). The IsMacro gate below
			// keeps non-macro vars (a plain `(def x 5)`) untouched, as in Clojure.
			if cur, ok := CurrentNS.Deref().(*vm.Namespace); ok && cur != nil {
				if v := cur.Lookup(vm.Symbol(symStr)); v != vm.NIL {
					resolved, _ = v.(*vm.Var)
				}
			}
			if resolved == nil && CoreNS != nil {
				if v := CoreNS.Lookup(vm.Symbol(symStr)); v != vm.NIL {
					resolved, _ = v.(*vm.Var)
				}
			}
		}
		if resolved == nil || !resolved.IsMacro() {
			return form, nil
		}
		// Call the macro with the form's args
		args := make([]vm.Value, 0)
		for n := s.Next(); n != nil; n = n.Next() {
			args = append(args, n.First())
		}
		macroFn, ok := resolved.Deref().(vm.Fn)
		if !ok {
			return form, nil
		}
		// Bind *macro-form* through the INVOKING ExecContext, not the var's
		// own PushBinding: the latter writes the root context's binding
		// stack, which a non-root context (a future's, say) never reads, so
		// &form came back nil inside `@(future (macroexpand ...))`
		// (mparrett, #863). ec.PushBinding/PopBinding target the context the
		// macro is actually invoked on, so &form is visible in child
		// contexts too.
		if CoreNS != nil {
			if mf := CoreNS.LookupLocal(vm.Symbol("*macro-form*")); mf != nil {
				ec.PushBinding(mf, form)
				defer ec.PopBinding(mf)
			}
		}
		expanded, err := ec.Invoke(macroFn, args)
		if info := vm.FormSource.Get(form); err == nil && info != nil {
			vm.FormSource.Set(expanded, *info)
		}
		return expanded, err
	})
	ns.Def("macroexpand", macroexpandf)

	// macroexpand-1 — same as macroexpand for now
	ns.Def("macroexpand-1", macroexpandf)

	// chunk->fn — wrap a *vm.CodeChunk (as produced by
	// ir.passes.pipeline/compile-form) into a *vm.Func with the given
	// arity and variadic flag. Used by the IR-compile path of the defn
	// macro so the embedded function value flows back into the standard
	// compile pipeline as a constant.

	// make-multi-arity — combine a list of *Func/*Closure values into a
	// *MultiArityFn. Used by the IR pipeline to assemble multi-arity
	// functions at compile time.

	// with-arity — (with-arity f arity variadic?) wraps callable f in a native
	// that DECLARES the given arity. ir.direct's invokers are necessarily
	// (fn [& as] …) — the only shape able to receive an arbitrary call — which
	// reports Arity() -1/variadic and so reads to MakeMultiArity as a rest-arm.
	// Every arm of a multi-arity fn then collapses into ma.rest, leaving ma.fns
	// empty and dispatch broken. Re-declaring the arity here keeps the shape
	// the dispatcher needs without constraining how f is built.
	withArityFn, _ := vm.NativeFnType.Wrap(func(vs []vm.Value) (vm.Value, error) {
		if len(vs) != 3 {
			return vm.NIL, fmt.Errorf("with-arity expects 3 args (fn arity variadic?)")
		}
		target, ok := vs[0].(vm.Fn)
		if !ok {
			return vm.NIL, fmt.Errorf("with-arity expects a fn, got %s", vs[0].Type().Name())
		}
		arity, ok := vs[1].(vm.Int)
		if !ok {
			return vm.NIL, fmt.Errorf("with-arity expects an int arity, got %s", vs[1].Type().Name())
		}
		name := ""
		if named, ok := vs[0].(fmt.Stringer); ok {
			name = named.String()
		}
		return vm.NewArityNativeFn(name, int(arity), vm.IsTruthy(vs[2]),
			func(ec *vm.ExecContext, args []vm.Value) (vm.Value, error) {
				return ec.Invoke(target, args)
			}), nil
	})
	ns.Def("with-arity", withArityFn)

	// alloc-slots — (alloc-slots n) returns a transient vector of n nils.
	//
	// The obvious spelling, (transient (vec (repeat n nil))), routes through a
	// LAZY seq: `repeat` yields a cons per element, `vec` walks it, and the
	// transient then copies. In ir.direct's evaluator that runs once per CALL
	// to size the value table, making (*Repeat).Next one of the largest single
	// allocation sites in the interpreter (~8% of all objects on fib). A
	// sized make([]Value, n) does the same job with one allocation.
	allocSlotsFn, _ := vm.NativeFnType.Wrap(func(vs []vm.Value) (vm.Value, error) {
		if len(vs) != 1 {
			return vm.NIL, fmt.Errorf("alloc-slots expects 1 arg (count)")
		}
		n, ok := vs[0].(vm.Int)
		if !ok {
			return vm.NIL, fmt.Errorf("alloc-slots expects an int, got %s", vs[0].Type().Name())
		}
		if n < 0 {
			return vm.NIL, fmt.Errorf("alloc-slots expects a non-negative count, got %d", int(n))
		}
		return vm.NewTransientVectorOfNils(int(n)), nil
	})
	ns.Def("alloc-slots", allocSlotsFn)

	// sleep — sleep for n milliseconds
	sleepf := vm.NewCtxNativeFn("sleep", func(ec *vm.ExecContext, vs []vm.Value) (vm.Value, error) {
		if len(vs) != 1 {
			return vm.NIL, fmt.Errorf("sleep expects 1 arg")
		}
		var d time.Duration
		switch v := vs[0].(type) {
		case vm.Int:
			d = time.Duration(int64(v)) * time.Millisecond
		case vm.Float:
			d = time.Duration(int64(v)) * time.Millisecond
		default:
			return vm.NIL, fmt.Errorf("sleep expects a number")
		}
		// Cancellable sleep: return early if the VM goroutine registry's
		// context is cancelled (e.g. a Drain between bench iterations or
		// process shutdown), so a `(future (sleep 10000))` doesn't pin
		// its goroutine — and the Consts pool it captured — for the full
		// duration. Matches Clojure where an interrupted sleep aborts —
		// surfaced as the Cancelled condition (issue #920) through the
		// error slot this native already has, rather than a silent nil.
		t := time.NewTimer(d)
		defer t.Stop()
		select {
		case <-t.C:
		case <-ec.Context().Done():
			return vm.NIL, vm.NewThrownError(vm.NewCancelled(ec.Context().Err()))
		}
		return vm.NIL, nil
	})
	ns.Def("sleep", sleepf)

	// intern — intern a var in a namespace

	// apply-def-meta! — apply def metadata (and the :dynamic / :private flags it
	// implies) to a Var, mirroring the bytecode defCompiler. Used by the IR
	// build-def lowering, which interns the var at build time and so must apply
	// its meta then, just as defCompiler does at compile time.

	// create-ns — create or return existing namespace

	// pop! — pop from a transient vector

	// with-out-str* — capture *out* output as string. Binding-based capture
	// (no process-global os.Stdout swap). Rebinds *out* to a bytes.Buffer-
	// backed IOHandle for the thunk's scope; restores via defer so a
	// panicking thunk doesn't leak the binding.
	//
	// Concurrency caveat: with-out-str* is a non-context native — it rebinds
	// *out* via outVar.PushBinding (which targets RootExecContext) and runs
	// the thunk through plain Invoke, so it operates on the ROOT binding stack
	// regardless of the calling goroutine. Concurrent with-out-str calls on
	// different goroutines therefore DO NOT isolate captures from each other —
	// their push/pop interleavings can route one goroutine's println into
	// another's buffer. This is no worse than the previous os.Stdout swap (same
	// global-state race), but no better. Real isolation would require making
	// with-out-str* a CtxNativeFn that pushes *out* on the caller's child ec.
	withOutStrf := vm.NewCtxNativeFn("with-out-str*", func(ec *vm.ExecContext, vs []vm.Value) (vm.Value, error) {
		if len(vs) != 1 {
			return vm.NIL, fmt.Errorf("with-out-str* expects 1 arg (a thunk)")
		}
		fn, ok := vs[0].(vm.Fn)
		if !ok {
			return vm.NIL, fmt.Errorf("with-out-str* expects a function")
		}
		outVar := lookupNSCached(NameCoreNS).LookupLocal(vm.Symbol("*out*"))
		if outVar == nil {
			return vm.NIL, fmt.Errorf("with-out-str*: *out* not installed")
		}
		buf := &bytes.Buffer{}
		handle := vm.NewBoxed(NewWriterHandle("with-out-str*", buf))
		// Bind *out* in the CALLER's context (not the var root): inside a
		// child context the thunk must see this binding, and a concurrent
		// root-context printer must NOT.
		ec.PushBinding(outVar, handle)
		defer ec.PopBinding(outVar)
		_, callErr := ec.Invoke(fn, nil)
		if callErr != nil {
			return vm.NIL, callErr
		}
		return vm.String(buf.String()), nil
	})
	ns.Def("with-out-str*", withOutStrf)

	// uuid? — type predicate for UUID

	// inst? — type predicate for Instant

	// parse-uuid — parse a string into a UUID

	// == — numeric equality across numeric categories.

	// IR namespace primitives — declared in pkg/ir/ir_bridge.lg,
	// generated into pkg/rt/ir_bridge_generated.go via 'make generate-ir-bridge'.
	// Creates a real `ir` namespace (registered globally via RegisterNS)
	// so namespaced Lisp refs like `(ir/new-fn ...)` resolve.
	// See docs/superpowers/specs/2026-05-22-defgostruct.md.
	installIRBridgeBuiltins()

	// IO builtins (open, close!, read-line, write!, etc.)
	installIOBuiltins(ns)

	CoreNS = ns
	vm.SetCoreNamespace(ns)

	RegisterNS(ns)
	installClojureCompatAliases(ns)

	// let-go.core: home for lg-specific extras that are not part of the portable
	// Clojure surface (clojure ∪ bb). Auto-refer'd alongside clojure.core by
	// RegisterNS, so unqualified use keeps resolving while clojure.core stays a
	// faithful Clojure surface. (purify-clojure-core ②)
	lgCore := vm.NewNamespace(NameLetGoCoreNS)
	// Comparison-helper aliases (Clojure uses > < >= <=):
	lgCore.Def("gt", gt)
	lgCore.Def("lt", lt)
	lgCore.Def("ge", ge)
	lgCore.Def("le", le)
	// Misc lg-specific extras (not in clojure ∪ bb):
	lgCore.Def("now", now)
	lgCore.Def("parse-int", parseInt)
	lgCore.Def("lines", lines)
	lgCore.Def("str-replace-first", strReplaceFirst)
	lgCore.Def("base64-encode", b64encodef)
	lgCore.Def("base64-decode", b64decodef)
	lgCore.Def("base64url-encode", b64urlencodef)
	lgCore.Def("base64url-decode", b64urldecodef)
	installLoadBundle(lgCore)

	// let-go.types: focused home for lg-specific type predicates (visible, but
	// not part of the portable Clojure surface). The .lg-defined ones (range?)
	// live in pkg/rt/core/let-go/types.lg. (purify-clojure-core ②)
	lgTypes := vm.NewNamespace(NameLetGoTypesNS)
	lgTypes.Def("array?", isArrayf)
	lgTypes.Def("bigint?", isBigInt)
	lgTypes.Def("big-int?", isBigInt)

	// Register both as auto-refer'd resolution baselines BEFORE RegisterNS so the
	// cross-refers (each baseline refers its siblings) resolve.
	registerBaselineNS(lgCore)
	registerBaselineNS(lgTypes)
	RegisterNS(lgCore)  // refers CoreNS + sibling baselines into lgCore
	RegisterNS(lgTypes) // refers CoreNS + sibling baselines into lgTypes
}

// runeIndex returns the index of needle in runes, or -1 if not found.
func runeIndex(runes, needle []rune) int {
	if len(needle) == 0 {
		return 0
	}
	if len(needle) > len(runes) {
		return -1
	}
outer:
	for i := 0; i <= len(runes)-len(needle); i++ {
		for j := range needle {
			if runes[i+j] != needle[j] {
				continue outer
			}
		}
		return i
	}
	return -1
}

// runeLastIndex returns the last index of needle in runes, or -1 if not found.
func runeLastIndex(runes, needle []rune) int {
	if len(needle) == 0 {
		return len(runes)
	}
	if len(needle) > len(runes) {
		return -1
	}
outer:
	for i := len(runes) - len(needle); i >= 0; i-- {
		for j := range needle {
			if runes[i+j] != needle[j] {
				continue outer
			}
		}
		return i
	}
	return -1
}

func installClojureCompatAliases(ns *vm.Namespace) {
	type compatObject struct{}

	ns.Def("java.lang.Byte", vm.IntType)
	ns.Def("java.lang.Short", vm.IntType)
	ns.Def("java.lang.Integer", vm.IntType)
	ns.Def("java.lang.Long", vm.IntType)
	ns.Def("java.lang.Float", vm.FloatType)
	ns.Def("java.lang.Double", vm.FloatType)
	ns.Def("java.lang.Boolean", vm.BooleanType)
	ns.Def("java.lang.Object", vm.AnyType)
	ns.Def("java.math.BigDecimal", vm.BigDecimalType)
	ns.Def("java.util.UUID", vm.UUIDType)

	ns.Def("clojure.lang.BigInt", vm.BigIntType)
	ns.Def("clojure.lang.Ratio", vm.RatioType)
	ns.Def("clojure.lang.BigDecimal", vm.BigDecimalType)
	ns.Def("clojure.lang.Atom", vm.AtomType)
	ns.Def("clojure.lang.IAtom", vm.AtomType)
	ns.Def("clojure.lang.PersistentHashSet", vm.SetType)
	ns.Def("clojure.lang.IPending", vm.PromiseType)
	// A real queue type: (type q) and (instance? clojure.lang.PersistentQueue q)
	// both resolve through QueueType, like the other concrete clojure.lang.*
	// classes above. Interface-marker ancestry is wired in directTypeParents.
	ns.Def("clojure.lang.PersistentQueue", vm.QueueType)
	ns.Def("clojure.lang.Keyword", vm.KeywordType)
	ns.Def("clojure.lang.Symbol", vm.SymbolType)
	// let-go's own concrete types, so core predicates compare (type x) to a
	// type object instead of its printed name.
	ns.Def("let-go.lang.ArrayVector", vm.ArrayVectorType)
	ns.Def("let-go.lang.PersistentVector", vm.PersistentVectorType)
	ns.Def("let-go.lang.TransientMap", vm.TransientMapType)
	ns.Def("let-go.lang.Array", vm.TypedArrayType)
	ns.Def("clojure.lang.IPersistentVector", vm.NewTypeUnion(
		"clojure.lang.IPersistentVector",
		vm.ArrayVectorType,
		vm.PersistentVectorType,
	))
	ns.Def("clojure.lang.IPersistentMap", vm.NewTypeUnion(
		"clojure.lang.IPersistentMap",
		vm.MapType,
		vm.PersistentMapType,
		vm.SortedMapType,
	))

	for _, name := range []string{
		"clojure.lang.Associative",
		"clojure.lang.Counted",
		"clojure.lang.Indexed",
		"clojure.lang.Seqable",
		"clojure.lang.IPersistentCollection",
		"clojure.lang.IReduce",
		"clojure.lang.IEditableCollection",
	} {
		ns.Def(name, vm.Symbol(name))
	}
	ns.Def("IReduce", vm.Symbol("clojure.lang.IReduce"))
	ns.Def("String", vm.StringType)
	ns.Def("Boolean", vm.BooleanType)
	ns.Def("Integer.", ns.Lookup("int").(*vm.Var).Deref())
	ns.Def("->Integer", ns.Lookup("int").(*vm.Var).Deref())

	objectCtor, err := vm.NativeFnType.Wrap(func(vs []vm.Value) (vm.Value, error) {
		return vm.NewBoxed(&compatObject{}), nil
	})
	if err != nil {
		panic(err)
	}
	ns.Def("Object.", objectCtor)
	ns.Def("->Object", objectCtor)

	booleanCtor, err := vm.NativeFnType.Wrap(func(vs []vm.Value) (vm.Value, error) {
		return vm.FALSE, nil
	})
	if err != nil {
		panic(err)
	}
	ns.Def("Boolean.", booleanCtor)
	ns.Def("->Boolean", booleanCtor)

	longNS := DefNSBare("Long")
	longNS.Def("MAX_VALUE", longCompatValue(9223372036854775807))
	longNS.Def("MIN_VALUE", longCompatValue(-9223372036854775808))
	longNS.Def("TYPE", vm.IntType)

	doubleNS := DefNSBare("Double")
	doubleNS.Def("MAX_VALUE", vm.Float(1.7976931348623157e308))
	doubleNS.Def("MIN_VALUE", vm.Float(4.9e-324))
	doubleNS.Def("TYPE", vm.FloatType)

	longNS.Def("bitCount", mustWrap(func(vs []vm.Value) (vm.Value, error) {
		if len(vs) != 1 {
			return vm.NIL, fmt.Errorf("bitCount expects 1 arg")
		}
		a, ok := vm.ToInt64(vs[0])
		if !ok {
			return vm.NIL, fmt.Errorf("bitCount expected integer, got %s", vs[0].Type().Name())
		}
		return vm.MakeInt(bits.OnesCount64(uint64(int64(a)))), nil
	}))
	longNS.Def("reverse", mustWrap(func(vs []vm.Value) (vm.Value, error) {
		if len(vs) != 1 {
			return vm.NIL, fmt.Errorf("reverse expects 1 arg")
		}
		a, ok := vm.ToInt64(vs[0])
		if !ok {
			return vm.NIL, fmt.Errorf("reverse expected integer, got %s", vs[0].Type().Name())
		}
		return longCompatValue(int64(bits.Reverse64(uint64(int64(a))))), nil
	}))

	integerNS := DefNSBare("Integer")
	integerNS.Def("TYPE", vm.IntType)
	integerNS.Def("MAX_VALUE", vm.MakeInt(2147483647))
	integerNS.Def("MIN_VALUE", vm.MakeInt(-2147483648))

	doubleNS.Def("POSITIVE_INFINITY", vm.Float(math.Inf(1)))
	doubleNS.Def("NEGATIVE_INFINITY", vm.Float(math.Inf(-1)))
	doubleNS.Def("NaN", vm.Float(math.NaN()))
	// NaN is not equal to itself, so a predicate is the only usable way to
	// test for it; shipping Double/NaN without Double/isNaN would be a trap.
	doubleNS.Def("isNaN", mustWrap(func(vs []vm.Value) (vm.Value, error) {
		if len(vs) != 1 {
			return vm.NIL, fmt.Errorf("isNaN expects 1 arg")
		}
		f, ok := vm.ToFloat(vs[0])
		if !ok {
			return vm.NIL, fmt.Errorf("isNaN expected number, got %s", vs[0].Type().Name())
		}
		return vm.Boolean(math.IsNaN(float64(f))), nil
	}))

	byteNS := DefNSBare("Byte")
	byteNS.Def("MAX_VALUE", vm.MakeInt(127))
	byteNS.Def("MIN_VALUE", vm.MakeInt(-128))

	characterNS := DefNSBare("Character")
	installCharacterStatics(characterNS)

	installMathStatics()

	booleanNS := DefNSBare("Boolean")
	booleanNS.Def("TYPE", vm.BooleanType)

	mapEntryNS := DefNSBare("clojure.lang.MapEntry")
	create, err := vm.NativeFnType.Wrap(func(vs []vm.Value) (vm.Value, error) {
		if len(vs) != 2 {
			return vm.NIL, fmt.Errorf("MapEntry/create expects 2 args")
		}
		return vm.MapEntry{Key: vs[0], Value: vs[1]}, nil
	})
	if err != nil {
		panic(err)
	}
	mapEntryNS.Def("create", create)

	// Interop-constructor sugar: (clojure.lang.MapEntry. k v) desugars to
	// (->clojure.lang.MapEntry k v) in the compiler. medley's map-entry uses
	// this form on its :default branch. Mirror the Integer./->Integer aliases.
	ns.Def("->clojure.lang.MapEntry", create)
	ns.Def("clojure.lang.MapEntry.", create)

	// clojure.lang.PersistentQueue/EMPTY — the canonical empty queue. let-go now
	// has a real vm.PersistentQueue, so (into EMPTY coll) / conj / peek / pop
	// behave as a proper FIFO (unblocks weavejester/dependency's topo-sort and
	// medley's queue/queue?).
	DefNSBare("clojure.lang.PersistentQueue").Def("EMPTY", vm.EmptyPersistentQueue)

	// The compile-only Exception. stub (#451) is superseded by the real
	// java.lang.* constructors registered in installExceptionClasses below.

	// (clojure.lang.RT/baseLoader). integrant's JVM-only classpath scanners
	// (resources/load-hierarchy/load-annotations) call it to get a classloader
	// for (.getResources ...). let-go has no classloader, so this is a
	// compile-only stub: it lets those :clj defns load and returns a marker, so
	// the subsequent .getResources / enumeration-seq fail cleanly if invoked.
	baseLoaderStub, err := vm.NativeFnType.Wrap(func(vs []vm.Value) (vm.Value, error) {
		return vm.Symbol("clojure.lang.RT/baseLoader"), nil
	})
	if err != nil {
		panic(err)
	}
	DefNSBare("clojure.lang.RT").Def("baseLoader", baseLoaderStub)

	// java.lang.* exception classes, bare aliases, and constructors.
	// Throwable is the class value vm.ClassThrowable (it was a bare symbol
	// marker before the hierarchy existed); (instance? Throwable ex) now
	// resolves through the ValueType-ancestor branch of instance?.
	installExceptionClasses(ns)

	// java.util.UUID statics. java.util.UUID is already a
	// bare class alias to vm.UUIDType above; a same-named DefNSBare namespace for
	// the statics is fine and has precedent in Boolean (bare + DefNSBare coexist).
	// Both fns are REAL: fromString reuses vm.ParseUUID; randomUUID reuses the
	// existing random-uuid builtin by value (mirrors the Integer./int alias). So
	// m/uuid and m/random-uuid genuinely work.
	uuidNS := DefNSBare("java.util.UUID")
	uuidFromString, err := vm.NativeFnType.Wrap(func(vs []vm.Value) (vm.Value, error) {
		if len(vs) != 1 {
			return vm.NIL, fmt.Errorf("java.util.UUID/fromString expects 1 arg")
		}
		s, ok := vs[0].(vm.String)
		if !ok {
			return vm.NIL, fmt.Errorf("java.util.UUID/fromString expects a string, got %s", vs[0].Type().Name())
		}
		u := vm.ParseUUID(string(s))
		if u == nil {
			return vm.NIL, fmt.Errorf("java.util.UUID/fromString: invalid UUID string %q", string(s))
		}
		return u, nil
	})
	if err != nil {
		panic(err)
	}
	uuidNS.Def("fromString", uuidFromString)
	uuidNS.Def("randomUUID", ns.Lookup("random-uuid").(*vm.Var).Deref())

	// java.util.regex.Pattern bare in (instance? ... #"x").
	// let-go already models regexes as vm.RegexType, so aliasing the JVM class to
	// it makes m/regexp? genuinely work.
	ns.Def("java.util.regex.Pattern", vm.RegexType)

	installJVMStatics(ns)
	installCoreCompatFns(ns)
	installJVMStubs(ns)

	// Mutable JVM collection shims (see host_hashmap.go / host_arraydeque.go).
	installHostHashMap(ns)
	installHostArrayDeque(ns)
	installHostArrayList(ns)
	installHostStringBuilder(ns)

	// Last: the host-class namespaces the installers above filled get their
	// clojure.core refers only now (see defStaticNS).
	referStaticNamespaces()
}

func longCompatValue(v int64) vm.Value { return vm.MakeInt64(v) }

func strValue(v vm.Value) string {
	if v == vm.NIL {
		return ""
	}
	switch x := v.(type) {
	case vm.String:
		return string(x)
	case vm.Char:
		return string(rune(x))
	case vm.Float:
		f := float64(x)
		if math.IsInf(f, 1) {
			return "Infinity"
		}
		if math.IsInf(f, -1) {
			return "-Infinity"
		}
	case *vm.BigInt:
		return x.Val().String()
	case *vm.BigDecimal:
		s := x.String()
		return strings.TrimSuffix(s, "M")
	}
	return v.String()
}

// --- lifted native helpers (see cmd/hoist-natives -helpers) ---

func asChunked(v vm.Value, op string) (vm.IChunkedSeq, error) {
	s, err := seqOf(v)
	if err != nil {
		return nil, fmt.Errorf("%s: not a sequence", op)
	}
	cs, ok := vm.AsChunkedSeq(s)
	if !ok {
		return nil, fmt.Errorf("%s: not a chunked seq", op)
	}
	return cs, nil
}

func buildArray(kind vm.ArrayKind, vs []vm.Value) (vm.Value, error) {
	if len(vs) == 0 || len(vs) > 2 {
		return vm.NIL, fmt.Errorf("wrong number of arguments %d", len(vs))
	}

	if n, ok := vs[0].(vm.Int); ok {
		size := int(n)
		if size < 0 {
			return vm.NIL, fmt.Errorf("negative array size: %d", size)
		}
		var arr *vm.TypedArray
		switch kind {
		case vm.ArrayByte:
			arr = vm.NewByteArray(size)
		case vm.ArrayInt:
			arr = vm.NewIntArray(size)
		case vm.ArrayFloat:
			arr = vm.NewFloatArray(size)
		case vm.ArrayObject:
			arr = vm.NewObjectArray(size)
		}
		if len(vs) == 2 {
			for i := range size {
				if err := arr.Set(i, vs[1]); err != nil {
					return vm.NIL, err
				}
			}
		}
		return arr, nil
	}

	s, serr := seqOf(vs[0])
	if serr != nil {
		return vm.NIL, serr
	}
	var vals []vm.Value
	for ; s != nil; s = s.Next() {
		vals = append(vals, s.First())
	}
	var arr *vm.TypedArray
	switch kind {
	case vm.ArrayByte:
		data := make([]byte, len(vals))
		for i, v := range vals {
			n, ok := v.(vm.Int)
			if !ok {
				return vm.NIL, fmt.Errorf("byte-array element must be Int, got %s", v.Type().Name())
			}
			data[i] = byte(n)
		}
		arr = vm.NewByteArrayFrom(data)
	case vm.ArrayInt:
		data := make([]int64, len(vals))
		for i, v := range vals {
			switch n := v.(type) {
			case vm.Int:
				data[i] = int64(n)
			default:
				return vm.NIL, fmt.Errorf("int-array element must be Int, got %s", v.Type().Name())
			}
		}
		arr = vm.NewIntArrayFrom(data)
	case vm.ArrayFloat:
		data := make([]float64, len(vals))
		for i, v := range vals {
			f, ok := vm.ToFloat(v)
			if !ok {
				return vm.NIL, fmt.Errorf("double-array element must be numeric, got %s", v.Type().Name())
			}
			data[i] = f
		}
		arr = vm.NewFloatArrayFrom(data)
	case vm.ArrayObject:
		arr = vm.NewObjectArrayFrom(vals)
	}
	return arr, nil
}

// --- hoisted native primitives (see cmd/hoist-natives) ---

//lg:native
//lg:name +
func CorePlus(vs ...vm.Value) (vm.Value, error) {
	if len(vs) == 0 {
		return vm.MakeInt(0), nil
	}
	if len(vs) == 1 {
		return vs[0], nil
	}
	acc := vs[0]
	for i := 1; i < len(vs); i++ {
		var err error
		acc, err = vm.NumAdd(acc, vs[i])
		if err != nil {
			return vm.NIL, err
		}
	}
	return acc, nil
}

//lg:native
//lg:name *
func CoreMul(vs ...vm.Value) (vm.Value, error) {
	if len(vs) == 0 {
		return vm.MakeInt(1), nil
	}
	if len(vs) == 1 {
		return vs[0], nil
	}
	acc := vs[0]
	for i := 1; i < len(vs); i++ {
		var err error
		acc, err = vm.NumMul(acc, vs[i])
		if err != nil {
			return vm.NIL, err
		}
	}
	return acc, nil
}

//lg:native
//lg:name -
func CoreSub(vs ...vm.Value) (vm.Value, error) {
	if len(vs) < 1 {
		return vm.NIL, fmt.Errorf("wrong number of arguments %d", len(vs))
	}
	if len(vs) == 1 {
		return vm.NumNeg(vs[0])
	}
	acc := vs[0]
	for i := 1; i < len(vs); i++ {
		var err error
		acc, err = vm.NumSub(acc, vs[i])
		if err != nil {
			return vm.NIL, err
		}
	}
	return acc, nil
}

//lg:native
//lg:name /
func CoreDiv(vs ...vm.Value) (vm.Value, error) {
	if len(vs) < 1 {
		return vm.NIL, fmt.Errorf("wrong number of arguments %d", len(vs))
	}
	if len(vs) == 1 {
		return vm.NumDiv(vm.MakeInt(1), vs[0])
	}
	acc := vs[0]
	for i := 1; i < len(vs); i++ {
		var err error
		acc, err = vm.NumDiv(acc, vs[i])
		if err != nil {
			return vm.NIL, err
		}
	}
	return acc, nil
}

//lg:native
//lg:name +'
func CorePlusP(vs ...vm.Value) (vm.Value, error) {
	if len(vs) == 0 {
		return vm.MakeInt(0), nil
	}
	if len(vs) == 1 {
		return vs[0], nil
	}
	acc := vs[0]
	for i := 1; i < len(vs); i++ {
		var err error
		acc, err = vm.NumAddP(acc, vs[i])
		if err != nil {
			return vm.NIL, err
		}
	}
	return acc, nil
}

//lg:native
//lg:name *'
func CoreMulP(vs ...vm.Value) (vm.Value, error) {
	if len(vs) == 0 {
		return vm.MakeInt(1), nil
	}
	if len(vs) == 1 {
		return vs[0], nil
	}
	acc := vs[0]
	for i := 1; i < len(vs); i++ {
		var err error
		acc, err = vm.NumMulP(acc, vs[i])
		if err != nil {
			return vm.NIL, err
		}
	}
	return acc, nil
}

//lg:native
//lg:name -'
func CoreSubP(vs ...vm.Value) (vm.Value, error) {
	if len(vs) < 1 {
		return vm.NIL, fmt.Errorf("wrong number of arguments %d", len(vs))
	}
	if len(vs) == 1 {
		return vm.NumNegP(vs[0])
	}
	acc := vs[0]
	for i := 1; i < len(vs); i++ {
		var err error
		acc, err = vm.NumSubP(acc, vs[i])
		if err != nil {
			return vm.NIL, err
		}
	}
	return acc, nil
}

//lg:native
//lg:name unchecked-add
func CoreUncheckedAdd(vs ...vm.Value) (vm.Value, error) {
	if len(vs) != 2 {
		return vm.NIL, fmt.Errorf("wrong number of arguments %d", len(vs))
	}
	return vm.NumUncheckedAdd(vs[0], vs[1])
}

//lg:native
//lg:name unchecked-subtract
func CoreUncheckedSubtract(vs ...vm.Value) (vm.Value, error) {
	if len(vs) != 2 {
		return vm.NIL, fmt.Errorf("wrong number of arguments %d", len(vs))
	}
	return vm.NumUncheckedSubtract(vs[0], vs[1])
}

//lg:native
//lg:name unchecked-multiply
func CoreUncheckedMultiply(vs ...vm.Value) (vm.Value, error) {
	if len(vs) != 2 {
		return vm.NIL, fmt.Errorf("wrong number of arguments %d", len(vs))
	}
	return vm.NumUncheckedMultiply(vs[0], vs[1])
}

//lg:native
//lg:name unchecked-negate
func CoreUncheckedNegate(vs ...vm.Value) (vm.Value, error) {
	if len(vs) != 1 {
		return vm.NIL, fmt.Errorf("wrong number of arguments %d", len(vs))
	}
	// Only int64 wraps. Anything else goes through the numeric tower so
	// floats, ratios, bigints and bigdecimals keep their own arithmetic.
	if _, isInt := vs[0].(vm.Int); !isInt {
		return vm.NumNeg(vs[0])
	}
	a, ok := vm.ToInt64(vs[0])
	if !ok {
		return vm.NIL, fmt.Errorf("unchecked-negate expected integer, got %s", vs[0].Type().Name())
	}

	return vm.MakeInt64(-int64(a)), nil
}

//lg:native
//lg:name unchecked-divide-int
func CoreUncheckedDivideInt(vs ...vm.Value) (vm.Value, error) {
	if len(vs) != 2 {
		return vm.NIL, fmt.Errorf("wrong number of arguments %d", len(vs))
	}
	a, ok := vm.ToInt64(vs[0])
	if !ok {
		return vm.NIL, fmt.Errorf("unchecked-divide-int expected integer, got %s", vs[0].Type().Name())
	}
	b, ok := vm.ToInt64(vs[1])
	if !ok {
		return vm.NIL, fmt.Errorf("unchecked-divide-int expected integer, got %s", vs[1].Type().Name())
	}
	if b == 0 {
		return vm.NIL, fmt.Errorf("divide by zero")
	}

	if int64(a) == math.MinInt64 && int64(b) == -1 {
		return vm.NIL, fmt.Errorf("integer overflow")
	}
	return vm.MakeInt64(int64(a) / int64(b)), nil
}

//lg:native
//lg:name unchecked-long
func CoreUncheckedLong(vs ...vm.Value) (vm.Value, error) {
	if len(vs) != 1 {
		return vm.NIL, fmt.Errorf("wrong number of arguments %d", len(vs))
	}
	switch v := vs[0].(type) {
	case vm.Int:
		return v, nil
	case *vm.BigInt:

		mask := new(big.Int).Lsh(big.NewInt(1), 64)
		lo := new(big.Int).Mod(v.Val(), mask)
		return vm.MakeInt64(int64(lo.Uint64())), nil
	case vm.Float:
		return vm.MakeInt64(int64(float64(v))), nil
	case vm.Char:
		// Java widens char to int; Clojure's unchecked-* inherit that.
		return vm.MakeInt(int(rune(v))), nil
	default:
		return vm.NIL, fmt.Errorf("unchecked-long expected integer or float, got %s", vs[0].Type().Name())
	}
}

//lg:native
//lg:name unchecked-int
func CoreUncheckedInt(vs ...vm.Value) (vm.Value, error) {
	if len(vs) != 1 {
		return vm.NIL, fmt.Errorf("wrong number of arguments %d", len(vs))
	}
	switch v := vs[0].(type) {
	case vm.Int:
		return vm.MakeInt(int(int32(int64(v)))), nil
	case *vm.BigInt:

		mask := new(big.Int).Lsh(big.NewInt(1), 64)
		lo := new(big.Int).Mod(v.Val(), mask)
		return vm.MakeInt(int(int32(lo.Uint64()))), nil
	case vm.Float:
		return vm.MakeInt(int(int32(float64(v)))), nil
	case vm.Char:
		// Java widens char to int; Clojure's unchecked-* inherit that.
		return vm.MakeInt(int(int32(rune(v)))), nil
	default:
		return vm.NIL, fmt.Errorf("unchecked-int expected integer or float, got %s", vs[0].Type().Name())
	}
}

//lg:native
//lg:name unchecked-short
func CoreUncheckedShort(vs ...vm.Value) (vm.Value, error) {
	if len(vs) != 1 {
		return vm.NIL, fmt.Errorf("wrong number of arguments %d", len(vs))
	}
	switch v := vs[0].(type) {
	case vm.Int:
		return vm.MakeInt(int(int16(int64(v)))), nil
	case *vm.BigInt:

		mask := new(big.Int).Lsh(big.NewInt(1), 64)
		lo := new(big.Int).Mod(v.Val(), mask)
		return vm.MakeInt(int(int16(lo.Uint64()))), nil
	case vm.Float:
		return vm.MakeInt(int(int16(float64(v)))), nil
	case vm.Char:
		// Java widens char to int; Clojure's unchecked-* inherit that.
		return vm.MakeInt(int(int16(rune(v)))), nil
	default:
		return vm.NIL, fmt.Errorf("unchecked-short expected integer or float, got %s", vs[0].Type().Name())
	}
}

//lg:native
//lg:name unchecked-byte
func CoreUncheckedByte(vs ...vm.Value) (vm.Value, error) {
	if len(vs) != 1 {
		return vm.NIL, fmt.Errorf("wrong number of arguments %d", len(vs))
	}
	switch v := vs[0].(type) {
	case vm.Int:
		return vm.MakeInt(int(int8(int64(v)))), nil
	case *vm.BigInt:

		mask := new(big.Int).Lsh(big.NewInt(1), 64)
		lo := new(big.Int).Mod(v.Val(), mask)
		return vm.MakeInt(int(int8(lo.Uint64()))), nil
	case vm.Float:
		return vm.MakeInt(int(int8(float64(v)))), nil
	case vm.Char:
		// Java widens char to int; Clojure's unchecked-* inherit that.
		return vm.MakeInt(int(int8(rune(v)))), nil
	default:
		return vm.NIL, fmt.Errorf("unchecked-byte expected integer or float, got %s", vs[0].Type().Name())
	}
}

//lg:native
//lg:name unchecked-char
func CoreUncheckedChar(vs ...vm.Value) (vm.Value, error) {
	if len(vs) != 1 {
		return vm.NIL, fmt.Errorf("wrong number of arguments %d", len(vs))
	}
	switch v := vs[0].(type) {
	case vm.Int:
		return vm.Char(rune(uint16(int64(v)))), nil
	case *vm.BigInt:

		mask := new(big.Int).Lsh(big.NewInt(1), 64)
		lo := new(big.Int).Mod(v.Val(), mask)
		return vm.Char(rune(uint16(lo.Uint64()))), nil
	case vm.Float:
		return vm.Char(rune(uint16(int64(float64(v))))), nil
	default:
		return vm.NIL, fmt.Errorf("unchecked-char expected integer or float, got %s", vs[0].Type().Name())
	}
}

//lg:native
//lg:name unchecked-double
func CoreUncheckedDouble(vs ...vm.Value) (vm.Value, error) {
	if len(vs) != 1 {
		return vm.NIL, fmt.Errorf("wrong number of arguments %d", len(vs))
	}
	switch v := vs[0].(type) {
	case vm.Int:
		return vm.Float(float64(int64(v))), nil
	case *vm.BigInt:

		f, _ := new(big.Float).SetInt(v.Val()).Float64()
		return vm.Float(f), nil
	case vm.Float:
		return v, nil
	default:
		return vm.NIL, fmt.Errorf("unchecked-double expected numeric, got %s", vs[0].Type().Name())
	}
}

//lg:native
//lg:name unchecked-float
func CoreUncheckedFloat(vs ...vm.Value) (vm.Value, error) {
	if len(vs) != 1 {
		return vm.NIL, fmt.Errorf("wrong number of arguments %d", len(vs))
	}
	switch v := vs[0].(type) {
	case vm.Int:

		return vm.Float(float64(float32(int64(v)))), nil
	case *vm.BigInt:
		f, _ := new(big.Float).SetInt(v.Val()).Float64()
		return vm.Float(float64(float32(f))), nil
	case vm.Float:
		return vm.Float(float64(float32(float64(v)))), nil
	default:
		return vm.NIL, fmt.Errorf("unchecked-float expected numeric, got %s", vs[0].Type().Name())
	}
}

//lg:native
//lg:name mod
func CoreMod(vs ...vm.Value) (vm.Value, error) {
	if len(vs) != 2 {
		return vm.NIL, fmt.Errorf("wrong number of arguments %d", len(vs))
	}
	return vm.NumMod(vs[0], vs[1])
}

//lg:native
//lg:name abs
func CoreAbs(vs ...vm.Value) (vm.Value, error) {
	if len(vs) != 1 {
		return vm.NIL, fmt.Errorf("wrong number of arguments %d", len(vs))
	}
	return vm.NumAbs(vs[0])
}

//lg:native
//lg:name not
func CoreNot(vs ...vm.Value) (vm.Value, error) {
	if len(vs) != 1 {
		return vm.NIL, fmt.Errorf("wrong number of arguments %d", len(vs))
	}
	return builtins.Not(vs[0])
}

//lg:native
//lg:name complement
func CoreComplement(vs ...vm.Value) (vm.Value, error) {
	if len(vs) != 1 {
		return vm.NIL, fmt.Errorf("wrong number of arguments %d", len(vs))
	}
	f, ok := vm.AsFn(vs[0])
	if !ok {
		return vm.NIL, fmt.Errorf("complement expected Fn")
	}

	wrapped := vm.NewCtxNativeFn("complemented-fn", func(cec *vm.ExecContext, args []vm.Value) (vm.Value, error) {
		v, err := cec.Invoke(f, args)
		if err != nil {
			return vm.NIL, err
		}
		return vm.Boolean(!vm.IsTruthy(v)), nil
	})
	return wrapped, nil
}

//lg:native
//lg:name set-macro!
func CoreSetMacro(vs ...vm.Value) (vm.Value, error) {
	if len(vs) != 1 {
		return vm.NIL, fmt.Errorf("wrong number of arguments %d", len(vs))
	}
	m := vs[0].(*vm.Var)
	m.SetMacro()
	// Var.IsMacro() (pkg/vm/var.go) stays the authoritative runtime flag the
	// compiler gates macroexpansion on, but Clojure code expects `:macro` in
	// the var's *metadata* too (clojure.test's function? checks `(:macro
	// (meta v))` to reject a macro head, matching real Clojure vars). Keep
	// both in sync here rather than leave meta silently missing the key.
	m.SetMeta(assocIdentityMeta(m.Meta(), vm.Keyword("macro"), vm.Boolean(true)))
	return m, nil
}

//lg:native
//lg:name gensym
func CoreGensym(vs ...vm.Value) (vm.Value, error) {
	prefix := "G__"
	if len(vs) == 1 {
		arg, ok := vs[0].(vm.String)
		if !ok {
			return vm.NIL, fmt.Errorf("gensym expected String")
		}
		prefix = string(arg)
	}
	return vm.Symbol(fmt.Sprintf("%s%d", prefix, nextID())), nil
}

//lg:native
//lg:name vector
func CoreVector(vs ...vm.Value) (vm.Value, error) {
	return builtins.Vector(vs...)
}

//lg:native
//lg:name hash-map
func CoreHashMap(vs ...vm.Value) (vm.Value, error) {
	if len(vs)%2 != 0 {
		return vm.NIL, fmt.Errorf("hash-map requires an even number of arguments, got %d", len(vs))
	}
	return vm.NewMap(vs), nil
}

//lg:native
//lg:name array-map
func CoreArrayMap(vs ...vm.Value) (vm.Value, error) {
	if len(vs)%2 != 0 {
		return vm.NIL, fmt.Errorf("array-map requires an even number of arguments, got %d", len(vs))
	}
	return vm.NewArrayMap(vs), nil
}

//lg:native
//lg:name sorted-map
func CoreSortedMap(vs ...vm.Value) (vm.Value, error) {
	if len(vs)%2 != 0 {
		return vm.NIL, fmt.Errorf("sorted-map requires even number of arguments, got %d", len(vs))
	}
	return vm.NewSortedMap(nil, vs), nil
}

//lg:native
//lg:name sorted-set
func CoreSortedSet(vs ...vm.Value) (vm.Value, error) {
	return vm.NewSortedSet(nil, vs), nil
}

//lg:native
//lg:name sorted-map-by
func CoreSortedMapBy(vs ...vm.Value) (vm.Value, error) {
	if len(vs) < 1 {
		return vm.NIL, fmt.Errorf("sorted-map-by requires a comparator")
	}
	comp, ok := vm.AsFn(vs[0])
	if !ok {
		return vm.NIL, fmt.Errorf("sorted-map-by first arg must be a function")
	}
	kvs := vs[1:]
	if len(kvs)%2 != 0 {
		return vm.NIL, fmt.Errorf("sorted-map-by requires even number of key-value arguments")
	}
	return vm.NewSortedMapBy(vs[0], fnComparator(comp), kvs), nil
}

//lg:native
//lg:name sorted-set-by
func CoreSortedSetBy(vs ...vm.Value) (vm.Value, error) {
	if len(vs) < 1 {
		return vm.NIL, fmt.Errorf("sorted-set-by requires a comparator")
	}
	comp, ok := vm.AsFn(vs[0])
	if !ok {
		return vm.NIL, fmt.Errorf("sorted-set-by first arg must be a function")
	}
	return vm.NewSortedSetBy(vs[0], fnComparator(comp), vs[1:]), nil
}

//lg:native
//lg:name chunk-first
func CoreChunkFirst(vs ...vm.Value) (vm.Value, error) {
	if len(vs) != 1 {
		return vm.NIL, fmt.Errorf("chunk-first: wrong number of arguments %d", len(vs))
	}
	cs, err := asChunked(vs[0], "chunk-first")
	if err != nil {
		return vm.NIL, err
	}
	return cs.ChunkedFirst().(vm.Value), nil
}

//lg:native
//lg:name chunk-rest
func CoreChunkRest(vs ...vm.Value) (vm.Value, error) {
	if len(vs) != 1 {
		return vm.NIL, fmt.Errorf("chunk-rest: wrong number of arguments %d", len(vs))
	}
	cs, err := asChunked(vs[0], "chunk-rest")
	if err != nil {
		return vm.NIL, err
	}
	m := cs.ChunkedMore()
	if m == nil {
		return vm.EmptyList, nil
	}
	return m.(vm.Value), nil
}

//lg:native
//lg:name chunk-next
func CoreChunkNext(vs ...vm.Value) (vm.Value, error) {
	if len(vs) != 1 {
		return vm.NIL, fmt.Errorf("chunk-next: wrong number of arguments %d", len(vs))
	}
	cs, err := asChunked(vs[0], "chunk-next")
	if err != nil {
		return vm.NIL, err
	}
	n := cs.ChunkedNext()
	if n == nil {
		return vm.NIL, nil
	}
	return n.(vm.Value), nil
}

//lg:native
//lg:name chunk-cons
func CoreChunkConsF(vs ...vm.Value) (vm.Value, error) {
	if len(vs) != 2 {
		return vm.NIL, fmt.Errorf("chunk-cons: wrong number of arguments %d", len(vs))
	}
	chunk, ok := vs[0].(vm.IChunk)
	if !ok {
		return vm.NIL, fmt.Errorf("chunk-cons: first arg must be a chunk")
	}
	var tail vm.Seq
	if vs[1] != vm.NIL {
		s, err := seqOf(vs[1])
		if err != nil {
			return vm.NIL, fmt.Errorf("chunk-cons: second arg must be a seq or nil")
		}
		tail = s
	}
	out := vm.ConsChunk(chunk, tail)
	if out == nil {
		return vm.EmptyList, nil
	}
	return out.(vm.Value), nil
}

//lg:native
//lg:name chunked-seq?
func CoreChunkedSeqP(vs ...vm.Value) (vm.Value, error) {
	if len(vs) != 1 {
		return vm.NIL, fmt.Errorf("chunked-seq?: wrong number of arguments %d", len(vs))
	}
	if vs[0] == vm.NIL {
		return vm.FALSE, nil
	}
	s, err := seqOf(vs[0])
	if err != nil || s == nil {
		return vm.FALSE, nil
	}
	_, ok := vm.AsChunkedSeq(s)
	return vm.Boolean(ok), nil
}

//lg:native
//lg:name chunk-buffer
func CoreChunkBufferF(vs ...vm.Value) (vm.Value, error) {
	if len(vs) != 1 {
		return vm.NIL, fmt.Errorf("chunk-buffer: wrong number of arguments %d", len(vs))
	}
	n, ok := vs[0].(vm.Int)
	if !ok {
		return vm.NIL, fmt.Errorf("chunk-buffer: arg must be Int")
	}
	return vm.NewChunkBuffer(int(n)), nil
}

//lg:native
//lg:name chunk-append
func CoreChunkAppendF(vs ...vm.Value) (vm.Value, error) {
	if len(vs) != 2 {
		return vm.NIL, fmt.Errorf("chunk-append: wrong number of arguments %d", len(vs))
	}
	b, ok := vs[0].(*vm.ChunkBuffer)
	if !ok {
		return vm.NIL, fmt.Errorf("chunk-append: first arg must be a chunk-buffer")
	}
	b.Append(vs[1])
	return b, nil
}

//lg:native
//lg:name chunk
func CoreChunkF(vs ...vm.Value) (vm.Value, error) {
	if len(vs) != 1 {
		return vm.NIL, fmt.Errorf("chunk: wrong number of arguments %d", len(vs))
	}
	b, ok := vs[0].(*vm.ChunkBuffer)
	if !ok {
		return vm.NIL, fmt.Errorf("chunk: arg must be a chunk-buffer")
	}
	return b.Chunk().(vm.Value), nil
}

//lg:native
//lg:name range
func CoreRangef(vs ...vm.Value) (vm.Value, error) {
	if len(vs) == 0 {

		return vm.NewInfiniteRange(0, 1), nil
	}
	if len(vs) > 3 {
		return vm.NIL, fmt.Errorf("wrong number of arguments %d", len(vs))
	}
	var start, end, step vm.Int
	step = 1
	var err error
	var endArg vm.Value
	switch len(vs) {
	case 1:
		endArg = vs[0]
	case 2:
		endArg = vs[1]
		if start, err = rangeInt(vs[0], "start"); err != nil {
			return vm.NIL, err
		}
	case 3:
		endArg = vs[1]
		if start, err = rangeInt(vs[0], "start"); err != nil {
			return vm.NIL, err
		}
		if step, err = rangeInt(vs[2], "step"); err != nil {
			return vm.NIL, err
		}
	}

	if f, ok := endArg.(vm.Float); ok {
		if math.IsInf(float64(f), 0) {
			if (f > 0 && step > 0) || (f < 0 && step < 0) {
				return vm.NewInfiniteRange(int(start), int(step)), nil
			}
			return vm.NewRange(0, 0, 1), nil
		}
		if step > 0 {
			endArg = vm.Int(math.Ceil(float64(f)))
		} else {
			endArg = vm.Int(math.Floor(float64(f)))
		}
	}
	if end, err = rangeInt(endArg, "end"); err != nil {
		return vm.NIL, err
	}
	return vm.NewRange(start, end, step), nil
}

//lg:native
//lg:name keyword
func CoreKeyword(vs ...vm.Value) (vm.Value, error) {
	if len(vs) < 1 || len(vs) > 2 {
		return vm.NIL, fmt.Errorf("wrong number of arguments %d", len(vs))
	}
	if len(vs) == 2 {
		// (keyword ns name) — both must be strings (or nil ns)
		var nsStr, nameStr string
		if vs[0] != vm.NIL {
			switch n := vs[0].(type) {
			case vm.String:
				nsStr = string(n)
			default:
				return vm.NIL, fmt.Errorf("keyword namespace must be a string, got %s", vs[0].Type())
			}
		}
		switch n := vs[1].(type) {
		case vm.String:
			nameStr = string(n)
		default:
			return vm.NIL, fmt.Errorf("keyword name must be a string, got %s", vs[1].Type())
		}
		if nsStr == "" && vs[0] == vm.NIL {
			return vm.Keyword(nameStr), nil
		}
		return vm.Keyword(nsStr + "/" + nameStr), nil
	}
	if vs[0] == vm.NIL {
		return vm.NIL, nil
	}
	if k, ok := vs[0].(vm.Keyword); ok {
		return k, nil
	}
	if k, ok := vs[0].(vm.Symbol); ok {
		return vm.Keyword(k), nil
	}
	if k, ok := vs[0].(vm.String); ok {
		return vm.Keyword(k), nil
	}
	return vm.NIL, fmt.Errorf("keyword expects keyword, symbol, or string, got %s", vs[0].Type())
}

//lg:native
//lg:name symbol
func CoreSymbolf(vs ...vm.Value) (vm.Value, error) {
	if len(vs) < 1 || len(vs) > 2 {
		return vm.NIL, fmt.Errorf("wrong number of arguments %d", len(vs))
	}
	toStr := func(v vm.Value) (string, bool) {
		switch s := v.(type) {
		case vm.String:
			return string(s), true
		case vm.Symbol:
			return string(s), true
		case vm.Keyword:
			return string(s), true
		default:
			return "", false
		}
	}
	if len(vs) == 1 {
		if vs[0] == vm.NIL {
			return vm.NIL, fmt.Errorf("symbol expected String, Symbol, Keyword, or Var")
		}
		if v, ok := vs[0].(*vm.Var); ok {
			return vm.Symbol(externalNSName(v.NS()) + "/" + v.VarName()), nil
		}
		if s, ok := toStr(vs[0]); ok {
			return vm.Symbol(s), nil
		}
		return vm.NIL, fmt.Errorf("symbol expected String or Symbol")
	}
	nsStr := ""
	if vs[0] != vm.NIL {
		ns, ok := vs[0].(vm.String)
		if !ok {
			return vm.NIL, fmt.Errorf("symbol expected String namespace")
		}
		nsStr = string(ns)
	}
	name, ok := vs[1].(vm.String)
	if !ok {
		return vm.NIL, fmt.Errorf("symbol expected String name")
	}
	nameStr := string(name)
	if nsStr == "" && vs[0] == vm.NIL {
		return vm.Symbol(nameStr), nil
	}
	return vm.Symbol(nsStr + "/" + nameStr), nil
}

//lg:native
//lg:name assoc
func CoreAssoc(vs ...vm.Value) (vm.Value, error) {
	if len(vs) < 3 || len(vs)%2 == 0 {
		return vm.NIL, fmt.Errorf("wrong number of arguments %d", len(vs))
	}
	coll, ok := vs[0].(vm.Associative)
	if !ok {
		return vm.NIL, fmt.Errorf("assoc expected Associative")
	}
	ret := coll
	for i := 1; i < len(vs); i += 2 {
		ret = ret.Assoc(vs[i], vs[i+1])
		if ret == vm.NIL {
			return vm.NIL, fmt.Errorf("assoc failed for key %s", vs[i].String())
		}
	}
	return ret, nil
}

//lg:native
//lg:name dissoc
func CoreDissoc(vs ...vm.Value) (vm.Value, error) {
	if len(vs) == 0 {
		return vm.NIL, fmt.Errorf("wrong number of arguments 0")
	}
	if len(vs) == 1 {
		return vs[0], nil
	}
	coll, ok := vs[0].(vm.Associative)
	if !ok {
		return vm.NIL, fmt.Errorf("dissoc expected Associative")
	}
	ret := coll
	for i := 1; i < len(vs); i++ {
		ret = ret.Dissoc(vs[i])
		if vs[0] != vm.NIL && ret == vm.NIL {
			return vm.NIL, fmt.Errorf("dissoc failed for key %s", vs[i].String())
		}
	}
	return ret, nil
}

//lg:native
//lg:name cons
func CoreCons(vs ...vm.Value) (vm.Value, error) {
	if len(vs) != 2 {
		return vm.NIL, fmt.Errorf("wrong number of arguments %d", len(vs))
	}
	return builtins.Cons(vs[0], vs[1])
}

//lg:native
//lg:name disj
func CoreDisj(vs ...vm.Value) (vm.Value, error) {
	if len(vs) < 1 {
		return vm.NIL, fmt.Errorf("wrong number of arguments %d", len(vs))
	}
	if vs[0] == vm.NIL {
		return vm.NIL, nil
	}
	if len(vs) == 1 {
		return vs[0], nil
	}
	switch s := vs[0].(type) {
	case *vm.PersistentSet:
		result := s
		for _, v := range vs[1:] {
			result = result.Disj(v)
		}
		return result, nil
	case *vm.SortedSet:
		result := s
		for _, v := range vs[1:] {
			result = result.Disj(v)
		}
		return result, nil
	case vm.Set:
		for _, v := range vs[1:] {
			s = s.Disj(v)
		}
		return s, nil
	default:
		return vm.NIL, fmt.Errorf("disj expected Set")
	}
}

//lg:native
//lg:name contains?
func CoreContains(vs ...vm.Value) (vm.Value, error) {
	if len(vs) != 2 {
		return vm.NIL, fmt.Errorf("wrong number of arguments %d", len(vs))
	}
	return builtins.Contains(vs[0], vs[1])
}

//lg:native
//lg:name second
func CoreSecond(vs ...vm.Value) (vm.Value, error) {
	if len(vs) != 1 {
		return vm.NIL, fmt.Errorf("wrong number of arguments %d", len(vs))
	}
	if vs[0] == vm.NIL {
		return vm.NIL, nil
	}

	if av, ok := vs[0].(vm.ArrayVector); ok {
		if len(av) < 2 {
			return vm.NIL, nil
		}
		return av[1], nil
	}
	seq, err := seqOf(vs[0])
	if err != nil {
		return vm.NIL, fmt.Errorf("second expected Seq")
	}
	if seq == nil {
		return vm.NIL, nil
	}
	n := seq.Next()
	if n == nil {
		return vm.NIL, nil
	}
	return n.First(), nil
}

//lg:native
//lg:name list?
func CoreIsList(vs ...vm.Value) (vm.Value, error) {
	if len(vs) != 1 {
		return vm.NIL, fmt.Errorf("wrong number of arguments %d", len(vs))
	}
	_, ok := vs[0].(*vm.List)
	return vm.Boolean(ok), nil
}

//lg:native
//lg:name empty
func CoreEmpty(vs ...vm.Value) (vm.Value, error) {
	if len(vs) != 1 {
		return vm.NIL, fmt.Errorf("wrong number of arguments %d", len(vs))
	}
	if vs[0] == vm.NIL || vs[0].Type() == vm.StringType {
		return vm.NIL, nil
	}
	if _, ok := vs[0].(*vm.InfiniteRange); ok {
		return vm.EmptyList, nil
	}
	if _, ok := vs[0].(*vm.Record); ok {
		return vm.NIL, fmt.Errorf("empty is not supported on records")
	}
	coll, ok := vs[0].(vm.Collection)
	if !ok {
		return vm.NIL, nil
	}
	return coll.Empty(), nil
}

//lg:native
//lg:name key
func CoreKeyf(vs ...vm.Value) (vm.Value, error) {
	if len(vs) != 1 {
		return vm.NIL, fmt.Errorf("wrong number of arguments %d", len(vs))
	}
	if e, ok := vs[0].(vm.MapEntry); ok {
		return e.Key, nil
	}
	return vm.NIL, fmt.Errorf("key expects map entry")
}

//lg:native
//lg:name val
func CoreValf(vs ...vm.Value) (vm.Value, error) {
	if len(vs) != 1 {
		return vm.NIL, fmt.Errorf("wrong number of arguments %d", len(vs))
	}
	if e, ok := vs[0].(vm.MapEntry); ok {
		return e.Value, nil
	}
	return vm.NIL, fmt.Errorf("val expects map entry")
}

//lg:native
//lg:name count
func CoreCount(vs ...vm.Value) (vm.Value, error) {
	if len(vs) != 1 {
		return vm.NIL, fmt.Errorf("wrong number of arguments %d", len(vs))
	}
	if vs[0] == vm.NIL {
		return vm.MakeInt(0), nil
	}
	if s, ok := vs[0].(vm.String); ok {
		return vm.MakeInt(len([]rune(string(s)))), nil
	}
	seq, ok := vs[0].(vm.Counted)
	if !ok {
		return vm.NIL, fmt.Errorf("count expected Counted")
	}
	return seq.Count(), nil
}

//lg:native
//lg:name exclude-in-current-ns
func CoreExcludeInCurrentNs(vs ...vm.Value) (vm.Value, error) {
	cns := CurrentNS.Deref().(*vm.Namespace)
	for _, v := range vs {
		sym, ok := v.(vm.Symbol)
		if !ok {
			return vm.NIL, fmt.Errorf("exclude-in-current-ns expected Symbol, got %s", v.Type().Name())
		}
		cns.Exclude(string(sym))
	}
	return vm.NIL, nil
}

//lg:native
//lg:name use
func CoreUse(vs ...vm.Value) (vm.Value, error) {
	if len(vs) < 1 {
		return vm.NIL, fmt.Errorf("wrong number of arguments %d", len(vs))
	}
	cns := CurrentNS.Deref().(*vm.Namespace)
	for i := range vs {
		s, ok := vs[i].(vm.Symbol)
		if !ok {
			return vm.NIL, fmt.Errorf("use expected Symbol")
		}
		cns.Refer(NS(string(s)), "", true)
	}
	return vm.NIL, nil
}

//lg:native
//lg:name alias
func CoreAliasf(vs ...vm.Value) (vm.Value, error) {
	if len(vs) != 2 {
		return vm.NIL, fmt.Errorf("wrong number of arguments %d", len(vs))
	}
	al, ok := vs[0].(vm.Symbol)
	if !ok {
		return vm.NIL, fmt.Errorf("alias expected Symbol")
	}
	nsSym, ok := vs[1].(vm.Symbol)
	if !ok {
		return vm.NIL, fmt.Errorf("alias expected Symbol")
	}
	cns := CurrentNS.Deref().(*vm.Namespace)
	target := NS(string(nsSym))
	cns.Alias(al, target)
	return vm.NIL, nil
}

//lg:native
//lg:name refer-list
func CoreReferList(vs ...vm.Value) (vm.Value, error) {
	if len(vs) != 2 {
		return vm.NIL, fmt.Errorf("wrong number of arguments %d", len(vs))
	}
	nsSym, ok := vs[0].(vm.Symbol)
	if !ok {
		return vm.NIL, fmt.Errorf("refer-list expected ns Symbol")
	}
	arr, ok := vs[1].(vm.ArrayVector)
	if !ok {
		return vm.NIL, fmt.Errorf("refer-list expected vector of Symbols")
	}
	syms := make([]vm.Symbol, 0, len(arr))
	for i := range arr {
		if s, ok := arr[i].(vm.Symbol); ok {
			syms = append(syms, s)
		}
	}
	cns := CurrentNS.Deref().(*vm.Namespace)
	target := NS(string(nsSym))

	vmSyms := make([]vm.Symbol, len(syms))
	copy(vmSyms, syms)
	cns.ReferList(target, vmSyms)
	return vm.NIL, nil
}

//lg:native
//lg:name .
func CoreMethodInvoke(vs ...vm.Value) (vm.Value, error) {
	if len(vs) < 2 {
		return vm.NIL, fmt.Errorf("wrong number of arguments %d", len(vs))
	}
	name, ok := vs[1].(vm.Symbol)
	if !ok {
		return vm.NIL, fmt.Errorf("method-invoke expected Symbol")
	}
	rec, ok := vs[0].(vm.Receiver)
	if !ok {
		return invokeMethodFallback(vs[0], name, vs[2:], fmt.Errorf("method-invoke expected Receiver"))
	}
	result, err := rec.InvokeMethod(name, vs[2:])
	if err == nil {
		return result, nil
	}
	// A thrown exception means the method exists and threw (an index out of
	// bounds, a bad number); only a plain error means it was not handled.
	var thrown *vm.ThrownError
	if errors.As(err, &thrown) {
		return vm.NIL, err
	}
	if shim, ok := rec.(vm.HostShim); ok {
		return invokeShimFallback(shim, name, vs[2:])
	}
	return invokeMethodFallback(rec, name, vs[2:], err)
}

// invokeShimFallback finishes a call a HostShim did not handle. Explicit
// host-method registrations and the java.lang.Object / Iterable methods every
// such class has still answer; anything else throws what Clojure's reflective
// call throws, never reaching a let-go fn of the same name (.get on a HashMap
// is not clojure.core/get).
func invokeShimFallback(shim vm.HostShim, name vm.Symbol, args []vm.Value) (vm.Value, error) {
	if fn, ok := lookupHostMethod(shim.Type(), name); ok {
		return fn.Invoke(append([]vm.Value{shim}, args...))
	}
	switch {
	case name == "toString" && len(args) == 0:
		return vm.String(strValue(shim)), nil
	case name == "hashCode" && len(args) == 0, name == "iterator" && len(args) == 0:
		if v, handled, err := hostCollectionMethod(shim, name, args); handled || err != nil {
			return v, err
		}
	}
	return vm.NIL, noMatchingMethod(shim.Type().Name(), string(name), args)
}

// noMatchingMethod is the IllegalArgumentException Clojure's reflective call
// throws when no method of that name takes the given args.
func noMatchingMethod(class, name string, args []vm.Value) error {
	types := make([]string, len(args))
	for i, a := range args {
		types[i] = a.Type().Name()
	}
	return vm.NewThrownError(vm.NewExInfoWithClass(vm.ClassIllegalArgument,
		fmt.Sprintf("No matching method %s found taking %d args (%s) for class %s",
			name, len(args), strings.Join(types, ", "), class), nil))
}

// throwHost wraps a JVM-classed failure raised inside a shim's method, so the
// caller sees a thrown exception of that class.
func throwHost(class *vm.ExceptionClass, format string, a ...any) error {
	return vm.NewThrownError(vm.NewExInfoWithClass(class, fmt.Sprintf(format, a...), nil))
}

//lg:native
//lg:name register-host-method!
func CoreRegisterHostMethod(vs ...vm.Value) (vm.Value, error) {
	if len(vs) != 3 {
		return vm.NIL, fmt.Errorf("register-host-method! expected 3 arguments, got %d", len(vs))
	}
	t, ok := vs[0].(vm.ValueType)
	if !ok {
		return vm.NIL, fmt.Errorf("register-host-method! expected a type, got %s", vs[0].Type().Name())
	}
	name, ok := vs[1].(vm.Symbol)
	if !ok {
		return vm.NIL, fmt.Errorf("register-host-method! expected a Symbol method name")
	}
	fn, ok := vs[2].(vm.Fn)
	if !ok {
		return vm.NIL, fmt.Errorf("register-host-method! expected a fn")
	}
	RegisterHostMethod(t, name, fn)
	return vm.NIL, nil
}

//lg:native
//lg:name register-host-class!
func CoreRegisterHostClass(vs ...vm.Value) (vm.Value, error) {
	if len(vs) != 2 {
		return vm.NIL, fmt.Errorf("register-host-class! expected 2 arguments, got %d", len(vs))
	}
	name, ok := vs[0].(vm.String)
	if !ok {
		return vm.NIL, fmt.Errorf("register-host-class! expected a String class name")
	}
	RegisterHostClass(string(name), vs[1])
	return vm.NIL, nil
}

//lg:native
//lg:name concat*
func CoreConcat(vs ...vm.Value) (vm.Value, error) {

	presize := 0
	for i := range vs {
		if av, ok := vs[i].(vm.ArrayVector); ok {
			presize += len(av)
		}
	}
	ret := make([]vm.Value, 0, presize)
	for i := range vs {
		if vs[i] == vm.NIL {
			continue
		}

		if av, ok := vs[i].(vm.ArrayVector); ok {
			ret = append(ret, av...)
			continue
		}
		vseq, err := seqOf(vs[i])
		if err != nil {
			return vm.NIL, fmt.Errorf("concat expected Seq")
		}
		ret = appendSeqValues(ret, forceSeq(vseq))
	}
	r, err := vm.ListType.Box(ret)
	if err != nil {
		return vm.NIL, fmt.Errorf("concat failed: %w", err)
	}
	return r, nil
}

//lg:native
//lg:name slurp
func CoreSlurp(vs ...vm.Value) (vm.Value, error) {
	if len(vs) != 1 {
		return vm.NIL, fmt.Errorf("wrong number of arguments %d", len(vs))
	}
	filename, ok := vs[0].(vm.String)
	if !ok {
		return vm.NIL, fmt.Errorf("slurp expected String")
	}
	data, err := os.ReadFile(string(filename))
	if err != nil {
		return vm.NIL, fmt.Errorf("slurp failed: %w", err)
	}
	return vm.String(data), nil
}

//lg:native
//lg:name spit
func CoreSpit(vs ...vm.Value) (vm.Value, error) {
	if len(vs) != 2 {
		return vm.NIL, fmt.Errorf("wrong number of arguments %d", len(vs))
	}
	filename, ok := vs[0].(vm.String)
	if !ok {
		return vm.NIL, fmt.Errorf("spit expected String")
	}
	contents, ok := asBytes(vs[1])
	if !ok {
		return vm.NIL, fmt.Errorf("spit expected String or byte-array")
	}
	err := os.WriteFile(string(filename), contents, 0644)
	if err != nil {
		return vm.NIL, fmt.Errorf("spit failed: %w", err)
	}
	return vm.NIL, nil
}

//lg:native
//lg:name atom
func CoreAtom(vs ...vm.Value) (vm.Value, error) {
	if len(vs) < 1 {
		return vm.NIL, fmt.Errorf("wrong number of arguments %d", len(vs))
	}
	if (len(vs)-1)%2 != 0 {
		return vm.NIL, fmt.Errorf("atom options must be key/value pairs")
	}
	var meta vm.Value
	var validator vm.Fn
	for i := 1; i < len(vs); i += 2 {
		switch vs[i] {
		case vm.Keyword("meta"):
			if vs[i+1] != vm.NIL && !isMapType(vs[i+1]) {
				return vm.NIL, fmt.Errorf("atom :meta must be nil or map")
			}
			meta = vs[i+1]
		case vm.Keyword("validator"):
			if vs[i+1] == vm.NIL {
				validator = nil
				continue
			}
			fn, ok := vm.AsFn(vs[i+1])
			if !ok {
				return vm.NIL, fmt.Errorf("atom :validator must be nil or function")
			}
			validator = fn
		}
	}
	return vm.NewAtomWithMetaValidator(vs[0], meta, validator)
}

//lg:native
//lg:name reset!
func CoreReset(vs ...vm.Value) (vm.Value, error) {
	if len(vs) != 2 {
		return vm.NIL, fmt.Errorf("wrong number of arguments %d", len(vs))
	}
	at, ok := vs[0].(*vm.Atom)
	if !ok {
		return vm.NIL, fmt.Errorf("reset expected Atom")
	}
	return at.Reset(vs[1])
}

//lg:native
//lg:name compare-and-set!
func CoreCompareAndSet(vs ...vm.Value) (vm.Value, error) {
	if len(vs) != 3 {
		return vm.NIL, fmt.Errorf("compare-and-set! expected 3 arguments, got %d", len(vs))
	}
	at, ok := vs[0].(*vm.Atom)
	if !ok {
		return vm.NIL, fmt.Errorf("compare-and-set! expected Atom")
	}
	swapped, err := at.CompareAndSet(vs[1], vs[2])
	if err != nil {
		return vm.NIL, err
	}
	if swapped {
		return vm.TRUE, nil
	}
	return vm.FALSE, nil
}

//lg:native
//lg:name reset-vals!
func CoreResetVals(vs ...vm.Value) (vm.Value, error) {
	if len(vs) != 2 {
		return vm.NIL, fmt.Errorf("wrong number of arguments %d", len(vs))
	}
	at, ok := vs[0].(*vm.Atom)
	if !ok {
		return vm.NIL, fmt.Errorf("reset-vals! expected Atom")
	}
	old := at.Deref()
	if _, err := at.Reset(vs[1]); err != nil {
		return vm.NIL, err
	}
	return vm.ArrayVector{old, vs[1]}, nil
}

//lg:native
//lg:name chan
func CoreChanf(vs ...vm.Value) (vm.Value, error) {
	if len(vs) != 0 {
		return vm.NIL, fmt.Errorf("wrong number of arguments %d", len(vs))
	}
	return make(vm.Chan), nil
}

//lg:native
//lg:name scope-close!
func CoreScopeClose(vs ...vm.Value) (vm.Value, error) {
	if len(vs) != 2 {
		return vm.NIL, fmt.Errorf("scope-close! expects 2 arguments (scope timeout-ms)")
	}
	s, ok := vs[0].(*vm.Scope)
	if !ok {
		return vm.NIL, fmt.Errorf("scope-close! expected a scope")
	}
	ms, ok := vs[1].(vm.Int)
	if !ok {
		return vm.NIL, fmt.Errorf("scope-close! expected an integer timeout-ms")
	}
	vm.CloseScoped(s, time.Duration(int64(ms))*time.Millisecond)
	return vm.NIL, nil
}

//lg:native
//lg:name scope-live
func CoreScopeLive(vs ...vm.Value) (vm.Value, error) {
	if len(vs) != 1 {
		return vm.NIL, fmt.Errorf("scope-live expects 1 argument")
	}
	s, ok := vs[0].(*vm.Scope)
	if !ok {
		return vm.NIL, fmt.Errorf("scope-live expected a scope")
	}
	return vm.Int(s.LiveTree()), nil
}

//lg:native
//lg:name scope?
func CoreScopeQmark(vs ...vm.Value) (vm.Value, error) {
	if len(vs) != 1 {
		return vm.NIL, fmt.Errorf("scope? expects 1 argument")
	}
	if _, ok := vs[0].(*vm.Scope); ok {
		return vm.TRUE, nil
	}
	return vm.FALSE, nil
}

//lg:native
//lg:name max
func CoreMax(vs ...vm.Value) (vm.Value, error) {
	if len(vs) < 1 {
		return vm.NIL, fmt.Errorf("wrong number of arguments %d", len(vs))
	}
	m := vs[0]
	if isNaNValue(m) {
		return m, nil
	}
	for i := 1; i < len(vs); i++ {
		if isNaNValue(vs[i]) {
			return vs[i], nil
		}
		gt, err := vm.NumGt(vs[i], m)
		if err != nil {
			return vm.NIL, err
		}
		if gt {
			m = vs[i]
		}
	}
	return m, nil
}

//lg:native
//lg:name min
func CoreMin(vs ...vm.Value) (vm.Value, error) {
	if len(vs) < 1 {
		return vm.NIL, fmt.Errorf("wrong number of arguments %d", len(vs))
	}
	m := vs[0]
	if isNaNValue(m) {
		return m, nil
	}
	for i := 1; i < len(vs); i++ {
		if isNaNValue(vs[i]) {
			return vs[i], nil
		}
		lt, err := vm.NumLt(vs[i], m)
		if err != nil {
			return vm.NIL, err
		}
		if lt {
			m = vs[i]
		}
	}
	return m, nil
}

//lg:native
//lg:name str-replace
func CoreStrReplace(vs ...vm.Value) (vm.Value, error) {
	if len(vs) != 3 {
		return vm.NIL, fmt.Errorf("wrong number of arguments %d", len(vs))
	}
	s, ok := vs[0].(vm.String)
	if !ok {
		return vm.NIL, fmt.Errorf("str-replace expected String")
	}

	if fn, isFn := vs[2].(vm.Fn); isFn {
		switch m := vs[1].(type) {
		case *vm.Regex:
			out, err := m.ReplaceAllFunc(string(s), strReplaceCallback(fn))
			if err != nil {
				return vm.NIL, err
			}
			return vm.String(out), nil
		case vm.String:
			return literalReplaceFn(string(m), string(s), fn, false)
		default:
			return vm.NIL, fmt.Errorf("str-replace expected String or Regex")
		}
	}
	r, ok := vs[2].(vm.String)
	if !ok {
		return vm.NIL, fmt.Errorf("str-replace expected String")
	}
	switch vs[1].(type) {
	case vm.String:
		return vm.String(strings.ReplaceAll(string(s), string(vs[1].(vm.String)), string(r))), nil
	case *vm.Regex:
		out, err := vs[1].(*vm.Regex).ReplaceAll(string(s), string(r))
		if err != nil {
			return vm.NIL, err
		}
		return vm.String(out), nil
	default:
		return vm.NIL, fmt.Errorf("str-replace expected String or Regex")
	}
}

//lg:native
//lg:name long
func CoreLongf(vs ...vm.Value) (vm.Value, error) {
	if len(vs) != 1 {
		return vm.NIL, fmt.Errorf("wrong number of arguments %d", len(vs))
	}
	const minInt64 = float64(-9223372036854775808)
	const maxInt64 = float64(9223372036854775807)
	coerce := func(f float64) (vm.Value, error) {
		if f < minInt64 || f > maxInt64 {
			return vm.NIL, fmt.Errorf("%s can't be coerced to long", vs[0])
		}
		return vm.Int(int64(math.Trunc(f))), nil
	}
	switch v := vs[0].(type) {
	case vm.Int:
		return v, nil
	case vm.Float:
		return coerce(float64(v))
	case vm.Char:
		return vm.Int(int(v)), nil
	case *vm.BigInt:
		if !v.Val().IsInt64() {
			return vm.NIL, fmt.Errorf("%s can't be coerced to long", vs[0])
		}
		return vm.Int(v.Val().Int64()), nil
	case *vm.BigDecimal:
		f, _ := v.Val().Float64()
		return coerce(f)
	case *vm.Ratio:
		f, _ := v.Val().Float64()
		return coerce(f)
	case vm.Boolean:
		if bool(v) {
			return vm.MakeInt(1), nil
		}
		return vm.MakeInt(0), nil
	default:
		return vm.NIL, fmt.Errorf("%s can't be coerced to long", vs[0])
	}
}

//lg:native
//lg:name float
func CoreFloatf(vs ...vm.Value) (vm.Value, error) {
	if len(vs) != 1 {
		return vm.NIL, fmt.Errorf("wrong number of arguments %d", len(vs))
	}
	f, ok := vm.ToFloat(vs[0])
	if !ok {
		return vm.NIL, fmt.Errorf("%s can't be coerced to float", vs[0])
	}
	if math.IsInf(f, 0) {
		return vm.NIL, fmt.Errorf("%s can't be coerced to float", vs[0])
	}
	f32 := float32(f)
	if math.IsInf(float64(f32), 0) {
		return vm.NIL, fmt.Errorf("%s can't be coerced to float", vs[0])
	}
	return vm.Float32(float64(f32)), nil
}

//lg:native
//lg:name double
func CoreDoublef(vs ...vm.Value) (vm.Value, error) {
	if len(vs) != 1 {
		return vm.NIL, fmt.Errorf("wrong number of arguments %d", len(vs))
	}
	f, ok := vm.ToFloat(vs[0])
	if !ok {
		return vm.NIL, fmt.Errorf("%s can't be coerced to double", vs[0])
	}
	return vm.Float(f), nil
}

//lg:native
//lg:name number?
func CoreIsNumber(vs ...vm.Value) (vm.Value, error) {
	if len(vs) != 1 {
		return vm.NIL, fmt.Errorf("wrong number of arguments %d", len(vs))
	}
	return vm.Boolean(vm.IsNumber(vs[0])), nil
}

//lg:native
//lg:name float?
func CoreIsFloat(vs ...vm.Value) (vm.Value, error) {
	if len(vs) != 1 {
		return vm.NIL, fmt.Errorf("wrong number of arguments %d", len(vs))
	}
	switch vs[0].(type) {
	case vm.Float, vm.Float32:
		return vm.TRUE, nil
	}
	ok := false
	return vm.Boolean(ok), nil
}

//lg:native
//lg:name int?
func CoreIsInt(vs ...vm.Value) (vm.Value, error) {
	if len(vs) != 1 {
		return vm.NIL, fmt.Errorf("wrong number of arguments %d", len(vs))
	}
	_, ok := vs[0].(vm.Int)
	return vm.Boolean(ok), nil
}

//lg:native
//lg:name char
func CoreChar(vs ...vm.Value) (vm.Value, error) {
	if len(vs) != 1 {
		return vm.NIL, fmt.Errorf("wrong number of arguments")
	}
	switch v := vs[0].(type) {
	case vm.Int:
		if int(v) < 0 || int(v) > 0x10FFFF {
			return vm.NIL, fmt.Errorf("value out of range for char: %d", v)
		}
		return vm.Char(rune(v)), nil
	case vm.Char:
		return v, nil
	case vm.String:
		runes := []rune(string(v))
		if len(runes) == 1 {
			return vm.Char(runes[0]), nil
		}
		return vm.NIL, fmt.Errorf("%s can't be coerced to char", vs[0])
	case *vm.BigInt:
		n := v.Unbox().(*big.Int).Int64()
		if n < 0 || n > 0x10FFFF {
			return vm.NIL, fmt.Errorf("value out of range for char: %d", n)
		}
		return vm.Char(rune(n)), nil
	default:
		return vm.NIL, fmt.Errorf("%s can't be coerced to char", vs[0])
	}
}

//lg:native
//lg:name re-pattern
func CoreRegex(vs ...vm.Value) (vm.Value, error) {
	if len(vs) != 1 {
		return vm.NIL, fmt.Errorf("wrong number of arguments %d", len(vs))
	}

	if r, ok := vs[0].(*vm.Regex); ok {
		return r, nil
	}
	if s, ok := vs[0].(vm.String); ok {
		return vm.NewRegex(string(s))
	}
	return vm.NIL, fmt.Errorf("regex expected String")
}

//lg:native
//lg:name peek
func CorePeek(vs ...vm.Value) (vm.Value, error) {
	if len(vs) != 1 {
		return vm.NIL, fmt.Errorf("wrong number of arguments %d", len(vs))
	}
	if vs[0] == vm.NIL {
		return vm.NIL, nil
	}
	vs = mapEntryAsVector(vs)
	switch v := vs[0].(type) {
	case vm.ArrayVector:
		if len(v) == 0 {
			return vm.NIL, nil
		}
		return v[len(v)-1], nil
	case vm.PersistentVector:
		if v.RawCount() == 0 {
			return vm.NIL, nil
		}
		return v.ValueAt(vm.Int(v.RawCount() - 1)), nil
	case *vm.List:
		if v == vm.EmptyList {
			return vm.NIL, nil
		}
		return v.First(), nil
	case *vm.PersistentQueue:
		return v.Peek(), nil
	default:
		return vm.NIL, fmt.Errorf("peek not supported on %s", vs[0].Type())
	}
}

//lg:native
//lg:name pop
func CorePop(vs ...vm.Value) (vm.Value, error) {
	if len(vs) != 1 {
		return vm.NIL, fmt.Errorf("wrong number of arguments %d", len(vs))
	}
	if vs[0] == vm.NIL {
		return vm.NIL, nil
	}
	vs = mapEntryAsVector(vs)
	switch vs[0].(type) {
	case vm.PersistentVector:
		v := vs[0].(vm.PersistentVector)
		if v.RawCount() < 1 {
			return vm.NIL, fmt.Errorf("can't pop empty vector")
		}

		return v.Pop(), nil
	case vm.ArrayVector:
		v := vs[0].(vm.ArrayVector)
		if v.RawCount() < 1 {
			return vm.NIL, fmt.Errorf("can't pop empty vector")
		}
		return vm.ArrayVector(v[0 : len(v)-1]), nil
	case vm.Seq:
		s := vs[0].(vm.Seq)

		if s == vm.EmptyList {
			return vm.NIL, fmt.Errorf("can't pop empty seq")
		}
		if c, ok := vs[0].(vm.Counted); ok && c.RawCount() == 0 {
			return vm.NIL, fmt.Errorf("can't pop empty seq")
		}
		return s.More(), nil
	case *vm.PersistentQueue:
		return vs[0].(*vm.PersistentQueue).Pop(), nil
	default:
		return vm.NIL, fmt.Errorf("pop expected Seq or Vec")
	}
}

//lg:native
//lg:name iterate
func CoreIterate(vs ...vm.Value) (vm.Value, error) {
	if len(vs) != 2 {
		return vm.NIL, fmt.Errorf("wrong number of arguments %d", len(vs))
	}
	f, ok := vm.AsFn(vs[0])
	if !ok {
		return vm.NIL, fmt.Errorf("iterate expected a function")
	}
	return vm.NewIterate(f, vs[1]), nil
}

//lg:native
//lg:name repeat
func CoreRepeat(vs ...vm.Value) (vm.Value, error) {
	if len(vs) < 1 || len(vs) > 2 {
		return vm.NIL, fmt.Errorf("wrong number of arguments %d", len(vs))
	}
	if len(vs) == 1 {
		return vm.NewRepeat(vs[0], -1), nil
	}
	if _, ok := vs[0].(vm.Boolean); ok {
		return vm.NIL, fmt.Errorf("repeat expected an Int")
	}
	ni, ok := vm.ToInt(vs[0])
	if !ok {
		return vm.NIL, fmt.Errorf("repeat expected an Int")
	}
	n := vm.Int(ni)
	if int(n) <= 0 {
		return vm.EmptyList, nil
	}
	return vm.NewRepeat(vs[1], int(n)), nil
}

//lg:native
//lg:name refer
func CoreRefer(vs ...vm.Value) (vm.Value, error) {
	if len(vs) < 2 || len(vs) > 3 {
		return vm.NIL, fmt.Errorf("wrong number of arguments %d", len(vs))
	}
	cns := CurrentNS.Deref().(*vm.Namespace)
	s, ok := vs[0].(vm.Symbol)
	if !ok {
		return vm.NIL, fmt.Errorf("refer expected Symbol")
	}
	alias := ""
	if len(vs) > 1 {
		if str, ok := vs[1].(vm.String); ok {
			alias = string(str)
		}
	}
	all := true
	if len(vs) > 2 {
		if b, ok := vs[2].(vm.Boolean); ok {
			all = bool(b)
		}
	}
	cns.Refer(NS(string(s)), alias, all)
	return vm.NIL, nil
}

// formatNewlines rewrites Java's %n (platform line separator) to \n, which
// Go's Sprintf has no verb for: left alone it renders as "%!n(MISSING)". A
// single pass copies %% as-is so %%n stays a literal %n. Runs before the
// argument scan and Sprintf both, so %n never consumes an argument.
func formatNewlines(s string) string {
	if !strings.Contains(s, "%n") {
		return s
	}
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); i++ {
		if s[i] == '%' && i+1 < len(s) {
			switch s[i+1] {
			case '%':
				b.WriteString("%%")
				i++
				continue
			case 'n':
				b.WriteByte('\n')
				i++
				continue
			}
		}
		b.WriteByte(s[i])
	}
	return b.String()
}

//lg:native
//lg:name format
func CoreFormatf(vs ...vm.Value) (vm.Value, error) {
	if len(vs) < 1 {
		return vm.NIL, fmt.Errorf("wrong number of arguments %d", len(vs))
	}
	fmtStr, ok := vs[0].(vm.String)
	if !ok {
		return vm.NIL, fmt.Errorf("format expected String")
	}
	fmts := formatNewlines(string(fmtStr))
	args := make([]any, len(vs)-1)

	vi := 0
	for fi := 0; fi < len(fmts) && vi < len(args); fi++ {
		if fmts[fi] != '%' {
			continue
		}
		fi++
		if fi >= len(fmts) {
			break
		}
		if fmts[fi] == '%' {
			continue
		}

		for fi < len(fmts) && (fmts[fi] == '-' || fmts[fi] == '+' || fmts[fi] == ' ' || fmts[fi] == '0' || fmts[fi] == '#' || (fmts[fi] >= '0' && fmts[fi] <= '9') || fmts[fi] == '.') {
			fi++
		}
		if fi >= len(fmts) {
			break
		}
		verb := fmts[fi]
		switch v := vs[vi+1].(type) {
		case vm.Int:
			if verb == 'f' || verb == 'e' || verb == 'g' || verb == 'E' || verb == 'G' {
				args[vi] = float64(v)
			} else {
				args[vi] = int(v)
			}
		case vm.Float:
			args[vi] = float64(v)
		case vm.String:
			args[vi] = string(v)
		case vm.Boolean:
			args[vi] = bool(v)
		default:
			args[vi] = vs[vi+1].Unbox()
		}
		vi++
	}
	// Java's Formatter ignores surplus arguments; Go would append an
	// "%!(EXTRA ...)" diagnostic for every slot the scan left unconsumed.
	return vm.String(fmt.Sprintf(fmts, args[:vi]...)), nil
}

//lg:native
//lg:name rand
func CoreRandf(vs ...vm.Value) (vm.Value, error) {
	if len(vs) == 0 {
		return vm.Float(rngFloat64()), nil
	}
	if len(vs) == 1 {
		if n, ok := vs[0].(vm.Int); ok {
			return vm.Float(rngFloat64() * float64(n)), nil
		}
		if n, ok := vs[0].(vm.Float); ok {
			return vm.Float(rngFloat64() * float64(n)), nil
		}
		return vm.NIL, fmt.Errorf("rand expected number")
	}
	return vm.NIL, fmt.Errorf("wrong number of arguments %d", len(vs))
}

//lg:native
//lg:name rand-int
func CoreRandInt(vs ...vm.Value) (vm.Value, error) {
	if len(vs) != 1 {
		return vm.NIL, fmt.Errorf("wrong number of arguments %d", len(vs))
	}
	n, ok := vs[0].(vm.Int)
	if !ok {
		return vm.NIL, fmt.Errorf("rand-int expected Int")
	}
	if int(n) <= 0 {
		return vm.MakeInt(0), nil
	}
	return vm.MakeInt(rngIntn(int(n))), nil
}

//lg:native
//lg:name rand-nth
func CoreRandNth(vs ...vm.Value) (vm.Value, error) {
	if len(vs) != 1 {
		return vm.NIL, fmt.Errorf("wrong number of arguments %d", len(vs))
	}
	if vs[0] == vm.NIL {
		return vm.NIL, nil
	}
	coll, ok := vs[0].(vm.Collection)
	if !ok {
		return vm.NIL, fmt.Errorf("rand-nth expected Collection")
	}
	n := coll.RawCount()
	if n == 0 {
		return vm.NIL, fmt.Errorf("rand-nth called on empty collection")
	}
	idx := rngIntn(n)
	if l, ok := vs[0].(vm.Lookup); ok {
		return l.ValueAt(vm.Int(idx)), nil
	}

	s, _ := seqOf(vs[0])
	for range idx {
		s = s.Next()
	}
	return s.First(), nil
}

//lg:native
//lg:name shuffle
func CoreShuffle(vs ...vm.Value) (vm.Value, error) {
	if len(vs) != 1 {
		return vm.NIL, fmt.Errorf("wrong number of arguments %d", len(vs))
	}
	if vs[0] == vm.NIL {
		return vm.NIL, fmt.Errorf("shuffle not supported on nil")
	}
	switch vs[0].(type) {
	case vm.String:
		return vm.NIL, fmt.Errorf("shuffle not supported on string")
	case *vm.PersistentMap, vm.Map, *vm.SortedMap:
		return vm.NIL, fmt.Errorf("shuffle not supported on map")
	}

	s, err := seqOf(vs[0])
	if err != nil {
		return vm.NIL, err
	}
	vals := appendSeqValues(nil, forceSeq(s))

	rngShuffle(len(vals), func(i, j int) {
		vals[i], vals[j] = vals[j], vals[i]
	})
	return vm.NewArrayVector(vals), nil
}

//lg:native
//lg:name set-rand-seed!
func CoreSetRandSeedFn(vs ...vm.Value) (vm.Value, error) {
	if len(vs) != 1 {
		return vm.NIL, fmt.Errorf("wrong number of arguments %d", len(vs))
	}
	n, ok := vs[0].(vm.Int)
	if !ok {
		return vm.NIL, fmt.Errorf("set-rand-seed! expected Int")
	}
	setRandSeed(int64(n))
	return vm.NIL, nil
}

//lg:native
//lg:name transient
func CoreTransientf(vs ...vm.Value) (vm.Value, error) {
	if len(vs) != 1 {
		return vm.NIL, fmt.Errorf("wrong number of arguments %d", len(vs))
	}
	vs = mapEntryAsVector(vs)
	switch v := vs[0].(type) {
	case *vm.PersistentMap:
		return vm.NewTransientMap(v), nil
	case *vm.PersistentSet:
		return vm.NewTransientSet(v), nil
	case vm.ArrayVector:
		return vm.NewTransientVector([]vm.Value(v)), nil
	case vm.PersistentVector:
		vals := v.Unbox().([]vm.Value)
		return vm.NewTransientVector(vals), nil
	default:
		return vm.NIL, fmt.Errorf("transient not supported on %s", vs[0].Type().Name())
	}
}

//lg:native
//lg:name persistent!
func CorePersistentf(vs ...vm.Value) (vm.Value, error) {
	if len(vs) != 1 {
		return vm.NIL, fmt.Errorf("wrong number of arguments %d", len(vs))
	}
	switch v := vs[0].(type) {
	case *vm.TransientMap:
		return v.Persistent()
	case *vm.TransientVector:
		return v.Persistent()
	case *vm.TransientSet:
		return v.Persistent()
	default:
		return vm.NIL, fmt.Errorf("persistent! not supported on %s", vs[0].Type().Name())
	}
}

//lg:native
//lg:name conj!
func CoreConjBang(vs ...vm.Value) (vm.Value, error) {
	if len(vs) == 0 {
		return vm.NewTransientVector(nil), nil
	}
	if len(vs) == 1 {
		return vs[0], nil
	}
	switch t := vs[0].(type) {
	case *vm.TransientMap:
		var err error
		for i := 1; i < len(vs); i++ {
			t, err = t.Conj(vs[i])
			if err != nil {
				return vm.NIL, err
			}
		}
		return t, nil
	case *vm.TransientVector:
		var err error
		for i := 1; i < len(vs); i++ {
			t, err = t.Conj(vs[i])
			if err != nil {
				return vm.NIL, err
			}
		}
		return t, nil
	case *vm.TransientSet:
		var err error
		for i := 1; i < len(vs); i++ {
			t, err = t.Conj(vs[i])
			if err != nil {
				return vm.NIL, err
			}
		}
		return t, nil
	default:
		return vm.NIL, fmt.Errorf("conj! not supported on %s", vs[0].Type().Name())
	}
}

//lg:native
//lg:name assoc!
func CoreAssocBang(vs ...vm.Value) (vm.Value, error) {
	if len(vs) < 2 {
		return vm.NIL, fmt.Errorf("wrong number of arguments %d", len(vs))
	}
	switch t := vs[0].(type) {
	case *vm.TransientMap:
		var err error
		for i := 1; i < len(vs); i += 2 {
			val := vm.Value(vm.NIL)
			if i+1 < len(vs) {
				val = vs[i+1]
			}
			t, err = t.Assoc(vs[i], val)
			if err != nil {
				return vm.NIL, err
			}
		}
		return t, nil
	case *vm.TransientVector:
		var err error
		for i := 1; i < len(vs); i += 2 {
			val := vm.Value(vm.NIL)
			if i+1 < len(vs) {
				val = vs[i+1]
			}
			t, err = t.Assoc(vs[i], val)
			if err != nil {
				return vm.NIL, err
			}
		}
		return t, nil
	default:
		return vm.NIL, fmt.Errorf("assoc! not supported on %s", vs[0].Type().Name())
	}
}

//lg:native
//lg:name disj!
func CoreDisjBang(vs ...vm.Value) (vm.Value, error) {
	if len(vs) < 2 {
		return vm.NIL, fmt.Errorf("wrong number of arguments %d", len(vs))
	}
	t, ok := vs[0].(*vm.TransientSet)
	if !ok {
		return vm.NIL, fmt.Errorf("disj! expected TransientSet")
	}
	var err error
	for i := 1; i < len(vs); i++ {
		t, err = t.Disj(vs[i])
		if err != nil {
			return vm.NIL, err
		}
	}
	return t, nil
}

//lg:native
//lg:name dissoc!
func CoreDissocBang(vs ...vm.Value) (vm.Value, error) {
	if len(vs) < 2 {
		return vm.NIL, fmt.Errorf("wrong number of arguments %d", len(vs))
	}
	t, ok := vs[0].(*vm.TransientMap)
	if !ok {
		return vm.NIL, fmt.Errorf("dissoc! expected TransientMap")
	}
	var err error
	for i := 1; i < len(vs); i++ {
		t, err = t.Dissoc(vs[i])
		if err != nil {
			return vm.NIL, err
		}
	}
	return t, nil
}

//lg:native
//lg:name make-record-type
func CoreMakeRecordType(vs ...vm.Value) (vm.Value, error) {
	ns, vs := typeDefiningNS(vs)
	if len(vs) < 1 {
		return vm.NIL, fmt.Errorf("wrong number of arguments %d", len(vs))
	}
	name, ok := vs[0].(vm.String)
	if !ok {
		return vm.NIL, fmt.Errorf("make-record-type expected String name")
	}
	fields := make([]vm.Keyword, len(vs)-1)
	for i := 1; i < len(vs); i++ {
		kw, ok := vs[i].(vm.Keyword)
		if !ok {
			return vm.NIL, fmt.Errorf("make-record-type expected Keyword fields")
		}
		fields[i-1] = kw
	}
	return vm.DefineRecordType(ns, string(name), fields), nil
}

// typeDefiningNS splits the optional leading namespace off make-record-type
// and make-deftype arguments: (ns-name type-name & fields), both strings, as
// defrecord and deftype emit, or (type-name & fields), which makes a type no
// compiled constant can name.
func typeDefiningNS(vs []vm.Value) (string, []vm.Value) {
	if len(vs) >= 2 {
		if ns, ok := vs[0].(vm.String); ok {
			if _, ok := vs[1].(vm.String); ok {
				return string(ns), vs[1:]
			}
		}
	}
	return "", vs
}

//lg:native
//lg:name make-record
func CoreMakeRecord(vs ...vm.Value) (vm.Value, error) {
	if len(vs) != 2 {
		return vm.NIL, fmt.Errorf("wrong number of arguments %d", len(vs))
	}
	rt, ok := vs[0].(*vm.RecordType)
	if !ok {
		return vm.NIL, fmt.Errorf("make-record expected RecordType")
	}
	m, ok := vs[1].(*vm.PersistentMap)
	if !ok {
		return vm.NIL, fmt.Errorf("make-record expected Map")
	}
	return vm.NewRecord(rt, m), nil
}

//lg:native
//lg:name record?
func CoreIsRecord(vs ...vm.Value) (vm.Value, error) {
	if len(vs) != 1 {
		return vm.NIL, fmt.Errorf("wrong number of arguments %d", len(vs))
	}
	_, ok := vs[0].(*vm.Record)
	return vm.Boolean(ok), nil
}

//lg:native
//lg:name make-deftype
func CoreMakeDType(vs ...vm.Value) (vm.Value, error) {
	ns, vs := typeDefiningNS(vs)
	if len(vs) < 1 {
		return vm.NIL, fmt.Errorf("wrong number of arguments %d", len(vs))
	}
	name, ok := vs[0].(vm.String)
	if !ok {
		return vm.NIL, fmt.Errorf("make-deftype expected String name")
	}
	fields := make([]vm.Symbol, len(vs)-1)
	for i := 1; i < len(vs); i++ {
		sym, ok := vs[i].(vm.Symbol)
		if !ok {
			return vm.NIL, fmt.Errorf("make-deftype expected Symbol fields")
		}
		fields[i-1] = sym
	}
	return vm.DefineDType(ns, string(name), fields), nil
}

//lg:native
//lg:name -set-deftype-to-string!
func CoreSetDTypeToString(vs ...vm.Value) (vm.Value, error) {
	if len(vs) != 2 {
		return vm.NIL, fmt.Errorf("wrong number of arguments %d", len(vs))
	}
	dt, ok := vs[0].(*vm.DType)
	if !ok {
		return vm.NIL, fmt.Errorf("-set-deftype-to-string! expected DType, got %s", vs[0].Type().Name())
	}
	fn, ok := vm.AsFn(vs[1])
	if !ok {
		return vm.NIL, fmt.Errorf("-set-deftype-to-string! expected a fn, got %s", vs[1].Type().Name())
	}
	dt.SetToString(fn)
	return vs[0], nil
}

//lg:native
//lg:name make-deftype-instance
func CoreMakeDTypeInstance(vs ...vm.Value) (vm.Value, error) {
	if len(vs) < 1 {
		return vm.NIL, fmt.Errorf("wrong number of arguments %d", len(vs))
	}
	dt, ok := vs[0].(*vm.DType)
	if !ok {
		return vm.NIL, fmt.Errorf("make-deftype-instance expected DType, got %s", vs[0].Type().Name())
	}

	fields := make([]vm.Value, len(vs)-1)
	copy(fields, vs[1:])
	return vm.NewDTypeInstance(dt, fields), nil
}

//lg:native
//lg:name set-field!
func CoreSetField(vs ...vm.Value) (vm.Value, error) {
	if len(vs) != 3 {
		return vm.NIL, fmt.Errorf("set-field! expected 3 arguments, got %d", len(vs))
	}
	inst, ok := vs[0].(*vm.DTypeInstance)
	if !ok {
		return vm.NIL, fmt.Errorf("set-field! expected a deftype instance, got %s", vs[0].Type().Name())
	}
	name, ok := vs[1].(vm.Symbol)
	if !ok {
		return vm.NIL, fmt.Errorf("set-field! expected a Symbol field name")
	}
	if err := inst.SetField(name, vs[2]); err != nil {
		return vm.NIL, err
	}
	return vs[2], nil
}

//lg:native
//lg:name defprotocol*
func CoreDefProtocol(vs ...vm.Value) (vm.Value, error) {
	if len(vs) < 1 {
		return vm.NIL, fmt.Errorf("wrong number of arguments %d", len(vs))
	}
	name, ok := vs[0].(vm.String)
	if !ok {
		return vm.NIL, fmt.Errorf("defprotocol* expected String name")
	}
	methods := make([]vm.Symbol, len(vs)-1)
	for i := 1; i < len(vs); i++ {
		s, ok := vs[i].(vm.Symbol)
		if !ok {
			return vm.NIL, fmt.Errorf("defprotocol* expected Symbol method names")
		}
		methods[i-1] = s
	}
	return vm.NewProtocol(string(name), methods), nil
}

//lg:native
//lg:name extend-type*
func CoreExtendType(vs ...vm.Value) (vm.Value, error) {
	if len(vs) != 3 {
		return vm.NIL, fmt.Errorf("wrong number of arguments %d", len(vs))
	}
	protocol, ok := vs[0].(*vm.Protocol)
	if !ok {
		return vm.NIL, fmt.Errorf("extend-type* expected Protocol")
	}
	implMap, ok := vs[2].(*vm.PersistentMap)
	if !ok {
		return vm.NIL, fmt.Errorf("extend-type* expected map of implementations")
	}

	if vs[1] == vm.NIL {
		protocol.ExtendNil(implMap)
		return vm.NIL, nil
	}
	if union, ok := vs[1].(*vm.TypeUnion); ok {

		for _, valueType := range union.Types() {
			protocol.ExtendViaUnion(valueType, implMap)
		}
		return vm.NIL, nil
	}
	vt, ok := vs[1].(vm.ValueType)
	if !ok {
		return vm.NIL, fmt.Errorf("extend-type* expected a type, got %s", vs[1].Type().Name())
	}
	protocol.Extend(vt, implMap)
	return vm.NIL, nil
}

//lg:native
//lg:name make-protocol-fn
func CoreMakeProtocolFn(vs ...vm.Value) (vm.Value, error) {
	if len(vs) != 2 {
		return vm.NIL, fmt.Errorf("wrong number of arguments %d", len(vs))
	}
	protocol, ok := vs[0].(*vm.Protocol)
	if !ok {
		return vm.NIL, fmt.Errorf("make-protocol-fn expected Protocol")
	}
	methodName, ok := vs[1].(vm.Symbol)
	if !ok {
		return vm.NIL, fmt.Errorf("make-protocol-fn expected Symbol")
	}
	return vm.NewProtocolFn(protocol, methodName), nil
}

//lg:native
//lg:name -set-invokable-protocol!
func CoreSetInvokableProtocol(vs ...vm.Value) (vm.Value, error) {
	if len(vs) != 2 {
		return vm.NIL, fmt.Errorf("-set-invokable-protocol! expects 2 args")
	}
	protocol, ok := vs[0].(*vm.Protocol)
	if !ok {
		return vm.NIL, fmt.Errorf("-set-invokable-protocol! expected a Protocol")
	}
	invokeFn, ok := vs[1].(vm.Fn)
	if !ok {
		return vm.NIL, fmt.Errorf("-set-invokable-protocol! expected the -invoke fn")
	}
	vm.IFnProtocol = protocol
	vm.IFnInvoke = invokeFn
	return vm.NIL, nil
}

//lg:native
//lg:name -set-deref-protocol!
func CoreSetDerefProtocol(vs ...vm.Value) (vm.Value, error) {
	if len(vs) != 2 {
		return vm.NIL, fmt.Errorf("-set-deref-protocol! expects 2 args")
	}
	protocol, ok := vs[0].(*vm.Protocol)
	if !ok {
		return vm.NIL, fmt.Errorf("-set-deref-protocol! expected a Protocol")
	}
	derefFn, ok := vs[1].(vm.Fn)
	if !ok {
		return vm.NIL, fmt.Errorf("-set-deref-protocol! expected the -deref fn")
	}
	vm.IDerefProtocol = protocol
	vm.IDerefDeref = derefFn
	return vm.NIL, nil
}

//lg:native
//lg:name satisfies?
func CoreSatisfies(vs ...vm.Value) (vm.Value, error) {
	if len(vs) != 2 {
		return vm.NIL, fmt.Errorf("wrong number of arguments %d", len(vs))
	}
	protocol, ok := vs[0].(*vm.Protocol)
	if !ok {
		return vm.NIL, fmt.Errorf("satisfies? expected Protocol")
	}
	return vm.Boolean(protocol.Satisfies(vs[1])), nil
}

//lg:native
//lg:name defmulti*
func CoreDefMulti(vs ...vm.Value) (vm.Value, error) {
	if len(vs) < 2 || len(vs) > 3 {
		return vm.NIL, fmt.Errorf("wrong number of arguments %d", len(vs))
	}
	name, ok := vs[0].(vm.String)
	if !ok {
		return vm.NIL, fmt.Errorf("defmulti* expected String name")
	}
	dispatchFn, ok := vs[1].(vm.Fn)
	if !ok {
		return vm.NIL, fmt.Errorf("defmulti* expected Fn")
	}
	var defaultVal vm.Value = vm.Keyword("default")
	if len(vs) == 3 {
		defaultVal = vs[2]
	}
	return vm.NewMultiFn(string(name), dispatchFn, defaultVal), nil
}

//lg:native
//lg:name defmethod*
func CoreDefMethod(vs ...vm.Value) (vm.Value, error) {
	if len(vs) != 3 {
		return vm.NIL, fmt.Errorf("wrong number of arguments %d", len(vs))
	}
	mf, ok := vs[0].(*vm.MultiFn)
	if !ok {
		return vm.NIL, fmt.Errorf("defmethod* expected MultiFn")
	}
	dispatchVal := vs[1]
	method, ok := vs[2].(vm.Fn)
	if !ok {
		return vm.NIL, fmt.Errorf("defmethod* expected Fn")
	}
	return mf.AddMethod(dispatchVal, method), nil
}

//lg:native
//lg:name pr-str
func CorePrStr(vs ...vm.Value) (vm.Value, error) {
	return prThroughToString(vs, true)
}

//lg:native
//lg:name prn-str
func CorePrnStr(vs ...vm.Value) (vm.Value, error) {
	s, err := prThroughToString(vs, true)
	if err != nil {
		return vm.NIL, err
	}
	return vm.String(string(s.(vm.String)) + "\n"), nil
}

//lg:native
//lg:name print-str
func CorePrintStr(vs ...vm.Value) (vm.Value, error) {
	return prThroughToString(vs, false)
}

//lg:native
//lg:name println-str
func CorePrintlnStr(vs ...vm.Value) (vm.Value, error) {
	s, err := prThroughToString(vs, false)
	if err != nil {
		return vm.NIL, err
	}
	return vm.String(string(s.(vm.String)) + "\n"), nil
}

//lg:native
//lg:name re-find
func CoreReFind(vs ...vm.Value) (vm.Value, error) {
	if len(vs) != 2 {
		return vm.NIL, fmt.Errorf("wrong number of arguments %d", len(vs))
	}
	re, ok := vs[0].(*vm.Regex)
	if !ok {
		return vm.NIL, fmt.Errorf("re-find expected Regex")
	}
	s, ok := vs[1].(vm.String)
	if !ok {
		return vm.NIL, fmt.Errorf("re-find expected String")
	}
	indices := re.FindStringSubmatchIndex(string(s))
	if indices == nil {
		return vm.NIL, nil
	}
	return regexSubmatchValue(string(s), indices), nil
}

//lg:native
//lg:name re-matches
func CoreReMatches(vs ...vm.Value) (vm.Value, error) {
	if len(vs) != 2 {
		return vm.NIL, fmt.Errorf("wrong number of arguments %d", len(vs))
	}
	re, ok := vs[0].(*vm.Regex)
	if !ok {
		return vm.NIL, fmt.Errorf("re-matches expected Regex")
	}
	s, ok := vs[1].(vm.String)
	if !ok {
		return vm.NIL, fmt.Errorf("re-matches expected String")
	}
	indices := re.FindStringSubmatchIndex(string(s))
	if indices == nil || indices[0] != 0 || indices[1] != len(s) {
		return vm.NIL, nil
	}
	return regexSubmatchValue(string(s), indices), nil
}

//lg:native
//lg:name re-seq
func CoreReSeq(vs ...vm.Value) (vm.Value, error) {
	if len(vs) != 2 {
		return vm.NIL, fmt.Errorf("wrong number of arguments %d", len(vs))
	}
	re, ok := vs[0].(*vm.Regex)
	if !ok {
		return vm.NIL, fmt.Errorf("re-seq expected Regex")
	}
	s, ok := vs[1].(vm.String)
	if !ok {
		return vm.NIL, fmt.Errorf("re-seq expected String")
	}

	all := re.FindAllStringSubmatchIndex(string(s), -1)
	if all == nil {
		return vm.NIL, nil
	}
	vals := make([]vm.Value, len(all))
	for i, indices := range all {
		vals[i] = regexSubmatchValue(string(s), indices)
	}
	return vm.ListType.Box(vals)
}

//lg:native
//lg:name require
func CoreRequiref(vs ...vm.Value) (vm.Value, error) {
	cns := CurrentNS.Deref().(*vm.Namespace)
	for _, v := range vs {
		switch arg := v.(type) {
		case vm.Symbol:
			if _, err := RequireNS(string(arg)); err != nil {
				return vm.NIL, err
			}
		case vm.ArrayVector:

			if arg.RawCount() < 1 {
				return vm.NIL, fmt.Errorf("require: empty vector")
			}
			nsName, ok := arg.ValueAt(vm.Int(0)).(vm.Symbol)
			if !ok {
				return vm.NIL, fmt.Errorf("require: first element must be a symbol")
			}
			target, err := RequireNS(string(nsName))
			if err != nil {
				return vm.NIL, err
			}

			for i := 1; i < arg.RawCount()-1; i += 2 {
				opt := arg.ValueAt(vm.Int(int64(i)))
				val := arg.ValueAt(vm.Int(int64(i + 1)))
				switch opt {
				case vm.Keyword("as"):
					if alias, ok := val.(vm.Symbol); ok {
						cns.Alias(alias, target)
					}
				case vm.Keyword("refer"):
					if val == vm.Keyword("all") {
						cns.Refer(target, "", true)
					} else if vec, ok := val.(vm.ArrayVector); ok {
						syms := make([]vm.Symbol, vec.RawCount())
						for j := 0; j < vec.RawCount(); j++ {
							syms[j] = vec.ValueAt(vm.Int(int64(j))).(vm.Symbol)
						}
						cns.ReferList(target, syms)
					}
				}
			}
		default:
			return vm.NIL, fmt.Errorf("require expected Symbol or Vector, got %s", v.Type().Name())
		}
	}
	return vm.NIL, nil
}

// resolveNSArg resolves a Symbol-or-Namespace argument (the common shape for
// ns-publics/ns-interns/ns-refers/ns-map/ns-aliases/ns-unmap) to a
// *vm.Namespace, applying resolveNSAlias so 'clojure.core-style aliases
// resolve to their canonical namespace (e.g. "core").
func resolveNSArg(v vm.Value) (*vm.Namespace, error) {
	switch a := v.(type) {
	case *vm.Namespace:
		return a, nil
	case vm.Symbol:
		nsMu.RLock()
		ns := nsRegistry[resolveNSAlias(string(a))]
		nsMu.RUnlock()
		if ns == nil {
			return nil, fmt.Errorf("no namespace: %s found", a)
		}
		return ns, nil
	default:
		return nil, fmt.Errorf("expected Symbol or Namespace, got %s", v.Type().Name())
	}
}

//lg:native
//lg:name find-ns
func CoreFindNs(vs ...vm.Value) (vm.Value, error) {
	if len(vs) != 1 {
		return vm.NIL, fmt.Errorf("wrong number of arguments %d", len(vs))
	}
	s, ok := vs[0].(vm.Symbol)
	if !ok {
		return vm.NIL, fmt.Errorf("find-ns expected Symbol")
	}
	nsMu.RLock()
	ns := nsRegistry[resolveNSAlias(string(s))]
	nsMu.RUnlock()
	if ns == nil {
		return vm.NIL, nil
	}
	return ns, nil
}

//lg:native
//lg:name resolve
func CoreResolvef(vs ...vm.Value) (vm.Value, error) {
	if len(vs) != 1 {
		return vm.NIL, fmt.Errorf("wrong number of arguments %d", len(vs))
	}
	sym, ok := vs[0].(vm.Symbol)
	if !ok {
		return vm.NIL, fmt.Errorf("resolve expected Symbol")
	}
	cns := CurrentNS.Deref().(*vm.Namespace)
	if v := cns.Lookup(sym); v != vm.NIL {
		return v, nil
	}
	return vm.NIL, nil
}

//lg:native
//lg:name all-ns
func CoreAllNs(vs ...vm.Value) (vm.Value, error) {
	nsMu.RLock()
	var nss []vm.Value
	for _, ns := range nsRegistry {
		nss = append(nss, ns)
	}
	nsMu.RUnlock()
	return vm.NewList(nss), nil
}

//lg:native
//lg:name the-ns
func CoreTheNs(vs ...vm.Value) (vm.Value, error) {
	if len(vs) != 1 {
		return vm.NIL, fmt.Errorf("wrong number of arguments %d", len(vs))
	}
	ns, err := resolveNSArg(vs[0])
	if err != nil {
		return vm.NIL, fmt.Errorf("the-ns: %w", err)
	}
	return ns, nil
}

//lg:native
//lg:name ns-publics
func CoreNsPublics(vs ...vm.Value) (vm.Value, error) {
	if len(vs) != 1 {
		return vm.NIL, fmt.Errorf("wrong number of arguments %d", len(vs))
	}
	ns, err := resolveNSArg(vs[0])
	if err != nil {
		return vm.NIL, fmt.Errorf("ns-publics: %w", err)
	}
	pubs := ns.PublicVars()
	kvs := make([]vm.Value, 0, len(pubs)*2)
	for sym, v := range pubs {
		kvs = append(kvs, sym, v)
	}
	return vm.NewMap(kvs), nil
}

//lg:native
//lg:name ns-interns
func CoreNsInterns(vs ...vm.Value) (vm.Value, error) {
	if len(vs) != 1 {
		return vm.NIL, fmt.Errorf("wrong number of arguments %d", len(vs))
	}
	ns, err := resolveNSArg(vs[0])
	if err != nil {
		return vm.NIL, fmt.Errorf("ns-interns: %w", err)
	}
	all := ns.AllVars()
	kvs := make([]vm.Value, 0, len(all)*2)
	for sym, v := range all {
		kvs = append(kvs, sym, v)
	}
	return vm.NewMap(kvs), nil
}

//lg:native
//lg:name ns-refers
func CoreNsRefers(vs ...vm.Value) (vm.Value, error) {
	if len(vs) != 1 {
		return vm.NIL, fmt.Errorf("wrong number of arguments %d", len(vs))
	}
	ns, err := resolveNSArg(vs[0])
	if err != nil {
		return vm.NIL, fmt.Errorf("ns-refers: %w", err)
	}
	refs := ns.ReferredVars()
	kvs := make([]vm.Value, 0, len(refs)*2)
	for sym, v := range refs {
		kvs = append(kvs, sym, v)
	}
	return vm.NewMap(kvs), nil
}

//lg:native
//lg:name ns-map
func CoreNsMap(vs ...vm.Value) (vm.Value, error) {
	if len(vs) != 1 {
		return vm.NIL, fmt.Errorf("wrong number of arguments %d", len(vs))
	}
	ns, err := resolveNSArg(vs[0])
	if err != nil {
		return vm.NIL, fmt.Errorf("ns-map: %w", err)
	}
	// Union of refers and own interns, own interns winning — a local def
	// shadows a same-named refer, matching Namespace.Lookup's precedence.
	merged := ns.ReferredVars()
	for sym, v := range ns.AllVars() {
		merged[sym] = v
	}
	kvs := make([]vm.Value, 0, len(merged)*2)
	for sym, v := range merged {
		kvs = append(kvs, sym, v)
	}
	return vm.NewMap(kvs), nil
}

//lg:native
//lg:name ns-aliases
func CoreNsAliases(vs ...vm.Value) (vm.Value, error) {
	if len(vs) != 1 {
		return vm.NIL, fmt.Errorf("wrong number of arguments %d", len(vs))
	}
	ns, err := resolveNSArg(vs[0])
	if err != nil {
		return vm.NIL, fmt.Errorf("ns-aliases: %w", err)
	}
	aliases := ns.AliasesSnapshot()
	kvs := make([]vm.Value, 0, len(aliases)*2)
	for sym, target := range aliases {
		kvs = append(kvs, sym, target)
	}
	return vm.NewMap(kvs), nil
}

//lg:native
//lg:name ns-unmap
func CoreNsUnmap(vs ...vm.Value) (vm.Value, error) {
	if len(vs) != 2 {
		return vm.NIL, fmt.Errorf("wrong number of arguments %d", len(vs))
	}
	ns, err := resolveNSArg(vs[0])
	if err != nil {
		return vm.NIL, fmt.Errorf("ns-unmap: %w", err)
	}
	sym, ok := vs[1].(vm.Symbol)
	if !ok {
		return vm.NIL, fmt.Errorf("ns-unmap expected Symbol as second argument")
	}
	ns.Unmap(sym)
	return vm.NIL, nil
}

//lg:native
//lg:name remove-ns
func CoreRemoveNs(vs ...vm.Value) (vm.Value, error) {
	if len(vs) != 1 {
		return vm.NIL, fmt.Errorf("wrong number of arguments %d", len(vs))
	}
	sym, ok := vs[0].(vm.Symbol)
	if !ok {
		return vm.NIL, fmt.Errorf("remove-ns expected Symbol")
	}
	if resolveNSAlias(string(sym)) == "core" {
		return vm.NIL, fmt.Errorf("cannot remove clojure.core namespace")
	}
	RemoveNS(string(sym))
	return vm.NIL, nil
}

//lg:native
//lg:name find-var
func CoreFindVar(vs ...vm.Value) (vm.Value, error) {
	if len(vs) != 1 {
		return vm.NIL, fmt.Errorf("wrong number of arguments %d", len(vs))
	}
	sym, ok := vs[0].(vm.Symbol)
	if !ok {
		return vm.NIL, fmt.Errorf("find-var expected a symbol")
	}
	nsV, nameV := sym.Namespaced()
	nsSym, ok1 := nsV.(vm.Symbol)
	nameSym, ok2 := nameV.(vm.Symbol)
	if !ok1 || !ok2 {
		return vm.NIL, fmt.Errorf("find-var expects a fully-qualified symbol: %s", sym)
	}
	nsMu.RLock()
	targetNS := nsRegistry[resolveNSAlias(string(nsSym))]
	nsMu.RUnlock()
	if targetNS == nil {
		return vm.NIL, nil
	}
	if v := targetNS.LookupLocal(nameSym); v != nil {
		return v, nil
	}
	return vm.NIL, nil
}

//lg:native
//lg:name get-method
func CoreGetMethod(vs ...vm.Value) (vm.Value, error) {
	if len(vs) != 2 {
		return vm.NIL, fmt.Errorf("wrong number of arguments %d", len(vs))
	}
	mf, ok := vs[0].(*vm.MultiFn)
	if !ok {
		return vm.NIL, fmt.Errorf("get-method expected a multimethod")
	}
	return mf.GetMethod(vs[1]), nil
}

//lg:native
//lg:name enumeration-seq
func CoreEnumerationSeq(vs ...vm.Value) (vm.Value, error) {
	return vm.NIL, fmt.Errorf("enumeration-seq is not supported under let-go (no java.util.Enumeration)")
}

//lg:native
//lg:name lazy-seq*
func CoreLazySeq(vs ...vm.Value) (vm.Value, error) {
	if len(vs) != 1 {
		return vm.NIL, fmt.Errorf("lazy-seq* expected 1 argument, got %d", len(vs))
	}
	fn, ok := vs[0].(vm.Fn)
	if !ok {
		return vm.NIL, fmt.Errorf("lazy-seq* expected a function")
	}
	return vm.NewLazySeq(fn), nil
}

//lg:native
//lg:name with-meta
func CoreWithMeta(vs ...vm.Value) (vm.Value, error) {
	if len(vs) != 2 {
		return vm.NIL, fmt.Errorf("wrong number of arguments %d", len(vs))
	}
	if vs[0] == vm.NIL {
		return vm.NIL, nil
	}
	m, ok := vs[0].(vm.IMeta)
	if ok {
		return m.WithMeta(vs[1]), nil
	}
	fn, ok := vs[0].(vm.Fn)
	if ok {
		return vm.NewMetaFn(fn, vs[1]), nil
	}

	return vs[0], nil
}

//lg:native
//lg:name throw
func CoreThrowf(vs ...vm.Value) (vm.Value, error) {
	if len(vs) != 1 {
		return vm.NIL, fmt.Errorf("wrong number of arguments %d", len(vs))
	}
	return vm.NIL, vm.NewThrownError(vs[0])
}

//lg:native
//lg:name ex-info
func CoreExInfo(vs ...vm.Value) (vm.Value, error) {
	if len(vs) < 2 || len(vs) > 3 {
		return vm.NIL, fmt.Errorf("wrong number of arguments %d", len(vs))
	}
	msg, ok := vs[0].(vm.String)
	if !ok {
		return vm.NIL, fmt.Errorf("ex-info expected String message")
	}
	data, ok := vs[1].(*vm.PersistentMap)
	if !ok {
		return vm.NIL, fmt.Errorf("ex-info expected Map data")
	}
	var cause error
	if len(vs) == 3 {
		if ei, ok := vs[2].(*vm.ExInfo); ok {
			cause = ei
		}
	}
	return vm.NewExInfo(string(msg), data, cause), nil
}

//lg:native
//lg:name ex-message
func CoreExMessage(vs ...vm.Value) (vm.Value, error) {
	if len(vs) != 1 {
		return vm.NIL, fmt.Errorf("wrong number of arguments")
	}
	if vs[0] == vm.NIL {
		return vm.NIL, nil
	}
	if ei, ok := vs[0].(*vm.ExInfo); ok {
		return vm.String(ei.Message()), nil
	}
	// let-go permits throwing any value; thrown-with-msg? matches on its
	// printed form. Documented deviation, spec Appendix A.
	return vm.String(strValue(vs[0])), nil
}

//lg:native
//lg:name ex-data
func CoreExData(vs ...vm.Value) (vm.Value, error) {
	if len(vs) != 1 {
		return vm.NIL, fmt.Errorf("wrong number of arguments")
	}
	if ei, ok := vs[0].(*vm.ExInfo); ok {

		if d := ei.Data(); d != nil {
			return d, nil
		}
	}
	return vm.NIL, nil
}

//lg:native
//lg:name ex-cause
func CoreExCause(vs ...vm.Value) (vm.Value, error) {
	if len(vs) != 1 {
		return vm.NIL, fmt.Errorf("wrong number of arguments")
	}
	if ei, ok := vs[0].(*vm.ExInfo); ok {
		return ei.CauseValue(), nil
	}
	return vm.NIL, nil
}

//lg:native
//lg:name delay*
func CoreDelayStar(vs ...vm.Value) (vm.Value, error) {
	if len(vs) != 1 {
		return vm.NIL, fmt.Errorf("delay* expects 1 arg (thunk fn)")
	}
	fn, ok := vs[0].(vm.Fn)
	if !ok {
		return vm.NIL, fmt.Errorf("delay* expected Fn")
	}
	return vm.NewDelay(fn), nil
}

//lg:native
//lg:name force
func CoreForce(vs ...vm.Value) (vm.Value, error) {
	if len(vs) != 1 {
		return vm.NIL, fmt.Errorf("force expects 1 arg")
	}
	if d, ok := vs[0].(*vm.Delay); ok {
		return d.Force()
	}
	return vs[0], nil
}

//lg:native
//lg:name delay?
func CoreIsDelay(vs ...vm.Value) (vm.Value, error) {
	if len(vs) != 1 {
		return vm.FALSE, nil
	}
	_, ok := vs[0].(*vm.Delay)
	return vm.Boolean(ok), nil
}

//lg:native
//lg:name realized?
func CoreIsRealized(vs ...vm.Value) (vm.Value, error) {
	if len(vs) != 1 {
		return vm.NIL, fmt.Errorf("wrong number of arguments %d", len(vs))
	}
	if d, ok := vs[0].(*vm.Delay); ok {
		return vm.Boolean(d.IsRealized()), nil
	}
	if p, ok := vs[0].(*vm.Promise); ok {
		return vm.Boolean(p.IsRealized()), nil
	}
	if s, ok := vs[0].(*vm.LazySeq); ok {
		return vm.Boolean(s.IsRealized()), nil
	}
	return vm.NIL, fmt.Errorf("realized? expected delay, promise, future, or lazy seq")
}

//lg:native
//lg:name volatile!
func CoreVolatilef(vs ...vm.Value) (vm.Value, error) {
	if len(vs) != 1 {
		return vm.NIL, fmt.Errorf("volatile! expects 1 arg")
	}
	return vm.NewVolatile(vs[0]), nil
}

//lg:native
//lg:name vreset!
func CoreVreset(vs ...vm.Value) (vm.Value, error) {
	if len(vs) != 2 {
		return vm.NIL, fmt.Errorf("vreset! expects 2 args")
	}
	v, ok := vs[0].(*vm.Volatile)
	if !ok {
		return vm.NIL, fmt.Errorf("vreset! expected Volatile")
	}
	return v.Reset(vs[1]), nil
}

//lg:native
//lg:name reduced
func CoreReducedf(vs ...vm.Value) (vm.Value, error) {
	if len(vs) != 1 {
		return vm.NIL, fmt.Errorf("reduced expects 1 arg")
	}
	return vm.NewReduced(vs[0]), nil
}

//lg:native
//lg:name reduced?
func CoreIsReducedf(vs ...vm.Value) (vm.Value, error) {
	if len(vs) != 1 {
		return vm.FALSE, nil
	}
	return vm.Boolean(vm.IsReduced(vs[0])), nil
}

//lg:native
//lg:name bit-and
func CoreBitAnd(vs ...vm.Value) (vm.Value, error) {
	if len(vs) != 2 {
		return vm.NIL, fmt.Errorf("bit-and expects 2 args")
	}
	a, ok := vs[0].(vm.Int)
	if !ok {
		return vm.NIL, fmt.Errorf("bit-and expected Int")
	}
	b, ok := vs[1].(vm.Int)
	if !ok {
		return vm.NIL, fmt.Errorf("bit-and expected Int")
	}
	return vm.MakeInt64(int64(a) & int64(b)), nil
}

//lg:native
//lg:name bit-or
func CoreBitOr(vs ...vm.Value) (vm.Value, error) {
	if len(vs) != 2 {
		return vm.NIL, fmt.Errorf("bit-or expects 2 args")
	}
	a, ok := vs[0].(vm.Int)
	if !ok {
		return vm.NIL, fmt.Errorf("bit-or expected Int")
	}
	b, ok := vs[1].(vm.Int)
	if !ok {
		return vm.NIL, fmt.Errorf("bit-or expected Int")
	}
	return vm.MakeInt64(int64(a) | int64(b)), nil
}

//lg:native
//lg:name bit-xor
func CoreBitXor(vs ...vm.Value) (vm.Value, error) {
	if len(vs) != 2 {
		return vm.NIL, fmt.Errorf("bit-xor expects 2 args")
	}
	a, ok := vs[0].(vm.Int)
	if !ok {
		return vm.NIL, fmt.Errorf("bit-xor expected Int")
	}
	b, ok := vs[1].(vm.Int)
	if !ok {
		return vm.NIL, fmt.Errorf("bit-xor expected Int")
	}
	return vm.MakeInt64(int64(a) ^ int64(b)), nil
}

//lg:native
//lg:name bit-not
func CoreBitNot(vs ...vm.Value) (vm.Value, error) {
	if len(vs) != 1 {
		return vm.NIL, fmt.Errorf("bit-not expects 1 arg")
	}
	a, ok := vs[0].(vm.Int)
	if !ok {
		return vm.NIL, fmt.Errorf("bit-not expected Int")
	}
	return vm.MakeInt64(^int64(a)), nil
}

//lg:native
//lg:name bit-shift-left
func CoreBitShiftLeft(vs ...vm.Value) (vm.Value, error) {
	if len(vs) != 2 {
		return vm.NIL, fmt.Errorf("bit-shift-left expects 2 args")
	}
	a, ok := vs[0].(vm.Int)
	if !ok {
		return vm.NIL, fmt.Errorf("bit-shift-left expected Int")
	}
	b, ok := vs[1].(vm.Int)
	if !ok {
		return vm.NIL, fmt.Errorf("bit-shift-left expected Int")
	}
	return vm.MakeInt64(int64(a) << uint(b)), nil
}

//lg:native
//lg:name bit-shift-right
func CoreBitShiftRight(vs ...vm.Value) (vm.Value, error) {
	if len(vs) != 2 {
		return vm.NIL, fmt.Errorf("bit-shift-right expects 2 args")
	}
	a, ok := vs[0].(vm.Int)
	if !ok {
		return vm.NIL, fmt.Errorf("bit-shift-right expected Int")
	}
	b, ok := vs[1].(vm.Int)
	if !ok {
		return vm.NIL, fmt.Errorf("bit-shift-right expected Int")
	}
	return vm.MakeInt64(int64(a) >> uint(b)), nil
}

//lg:native
//lg:name unsigned-bit-shift-right
func CoreUnsignedBitShiftRight(vs ...vm.Value) (vm.Value, error) {
	if len(vs) != 2 {
		return vm.NIL, fmt.Errorf("unsigned-bit-shift-right expects 2 args")
	}
	a, ok := vs[0].(vm.Int)
	if !ok {
		return vm.NIL, fmt.Errorf("unsigned-bit-shift-right expected Int")
	}
	b, ok := vs[1].(vm.Int)
	if !ok {
		return vm.NIL, fmt.Errorf("unsigned-bit-shift-right expected Int")
	}
	return vm.MakeInt64(int64(uint64(a) >> uint(b))), nil
}

//lg:native
//lg:name bit-test
func CoreBitTest(vs ...vm.Value) (vm.Value, error) {
	if len(vs) != 2 {
		return vm.NIL, fmt.Errorf("bit-test expects 2 args")
	}
	a, ok := vs[0].(vm.Int)
	if !ok {
		return vm.NIL, fmt.Errorf("bit-test expected Int")
	}
	b, ok := vs[1].(vm.Int)
	if !ok {
		return vm.NIL, fmt.Errorf("bit-test expected Int")
	}
	return vm.Boolean(int64(a)&(1<<uint(b)) != 0), nil
}

//lg:native
//lg:name bit-set
func CoreBitSet(vs ...vm.Value) (vm.Value, error) {
	if len(vs) != 2 {
		return vm.NIL, fmt.Errorf("bit-set expects 2 args")
	}
	a, ok := vs[0].(vm.Int)
	if !ok {
		return vm.NIL, fmt.Errorf("bit-set expected Int")
	}
	b, ok := vs[1].(vm.Int)
	if !ok {
		return vm.NIL, fmt.Errorf("bit-set expected Int")
	}
	return vm.MakeInt64(int64(a) | (1 << uint(b))), nil
}

//lg:native
//lg:name bit-clear
func CoreBitClear(vs ...vm.Value) (vm.Value, error) {
	if len(vs) != 2 {
		return vm.NIL, fmt.Errorf("bit-clear expects 2 args")
	}
	a, ok := vs[0].(vm.Int)
	if !ok {
		return vm.NIL, fmt.Errorf("bit-clear expected Int")
	}
	b, ok := vs[1].(vm.Int)
	if !ok {
		return vm.NIL, fmt.Errorf("bit-clear expected Int")
	}
	return vm.MakeInt64(int64(a) &^ (1 << uint(b))), nil
}

//lg:native
//lg:name bit-and-not
func CoreBitAndNot(vs ...vm.Value) (vm.Value, error) {
	if len(vs) != 2 {
		return vm.NIL, fmt.Errorf("bit-and-not expects 2 args")
	}
	a, ok := vs[0].(vm.Int)
	if !ok {
		return vm.NIL, fmt.Errorf("bit-and-not expected Int")
	}
	b, ok := vs[1].(vm.Int)
	if !ok {
		return vm.NIL, fmt.Errorf("bit-and-not expected Int")
	}
	return vm.MakeInt64(int64(a) &^ int64(b)), nil
}

//lg:native
//lg:name bit-flip
func CoreBitFlip(vs ...vm.Value) (vm.Value, error) {
	if len(vs) != 2 {
		return vm.NIL, fmt.Errorf("bit-flip expects 2 args")
	}
	a, ok := vs[0].(vm.Int)
	if !ok {
		return vm.NIL, fmt.Errorf("bit-flip expected Int")
	}
	b, ok := vs[1].(vm.Int)
	if !ok {
		return vm.NIL, fmt.Errorf("bit-flip expected Int")
	}
	return vm.MakeInt64(int64(a) ^ (1 << uint(b))), nil
}

//lg:native
//lg:name re-groups
func CoreReGroups(vs ...vm.Value) (vm.Value, error) {
	if len(vs) != 2 {
		return vm.NIL, fmt.Errorf("re-groups expects 2 args")
	}
	re, ok := vs[0].(*vm.Regex)
	if !ok {
		return vm.NIL, fmt.Errorf("re-groups expected Regex")
	}
	s, ok := vs[1].(vm.String)
	if !ok {
		return vm.NIL, fmt.Errorf("re-groups expected String")
	}
	all := re.FindAllStringSubmatchIndex(string(s), -1)
	if all == nil {
		return vm.NIL, nil
	}
	result := make([]vm.Value, len(all))
	for i, indices := range all {
		result[i] = regexSubmatchVector(string(s), indices)
	}
	return vm.NewArrayVector(result), nil
}

//lg:native
//lg:name promise
func CorePromisef(vs ...vm.Value) (vm.Value, error) {
	return vm.NewPromise(), nil
}

//lg:native
//lg:name deliver
func CoreDeliver(vs ...vm.Value) (vm.Value, error) {
	if len(vs) != 2 {
		return vm.NIL, fmt.Errorf("deliver expects 2 args")
	}
	p, ok := vs[0].(*vm.Promise)
	if !ok {
		return vm.NIL, fmt.Errorf("deliver expected Promise")
	}
	return p.Deliver(vs[1]), nil
}

//lg:native
//lg:name add-tap
func CoreAddTap(vs ...vm.Value) (vm.Value, error) {
	if len(vs) != 1 {
		return vm.NIL, fmt.Errorf("add-tap expects 1 arg")
	}
	fn, ok := vm.AsFn(vs[0])
	if !ok {
		return vm.NIL, fmt.Errorf("add-tap expected Fn")
	}
	tapsMu.Lock()
	taps = append(taps, fn)
	tapsMu.Unlock()
	return vm.NIL, nil
}

//lg:native
//lg:name remove-tap
func CoreRemoveTap(vs ...vm.Value) (vm.Value, error) {
	if len(vs) != 1 {
		return vm.NIL, fmt.Errorf("remove-tap expects 1 arg")
	}
	tapsMu.Lock()
	for i, t := range taps {
		if t == vs[0] {
			taps = append(taps[:i], taps[i+1:]...)
			break
		}
	}
	tapsMu.Unlock()
	return vm.NIL, nil
}

//lg:native
//lg:name tap>
func CoreTapBang(vs ...vm.Value) (vm.Value, error) {
	if len(vs) != 1 {
		return vm.NIL, fmt.Errorf("tap> expects 1 arg")
	}
	tapsMu.Lock()
	snap := make([]vm.Fn, len(taps))
	copy(snap, taps)
	tapsMu.Unlock()
	for _, t := range snap {
		_, _ = t.Invoke([]vm.Value{vs[0]})
	}
	return vm.TRUE, nil
}

//lg:native
//lg:name add-watch
func CoreAddWatch(vs ...vm.Value) (vm.Value, error) {
	if len(vs) != 3 {
		return vm.NIL, fmt.Errorf("add-watch expects 3 args")
	}
	fn, ok := vm.AsFn(vs[2])
	if !ok {
		return vm.NIL, fmt.Errorf("add-watch expected Fn")
	}
	switch ref := vs[0].(type) {
	case *vm.Atom:
		ref.AddWatch(vs[1], fn)
	case *vm.Var:
		ref.AddWatch(vs[1], fn)
	default:
		return vm.NIL, fmt.Errorf("add-watch expected Atom or Var")
	}
	return vs[0], nil
}

//lg:native
//lg:name remove-watch
func CoreRemoveWatch(vs ...vm.Value) (vm.Value, error) {
	if len(vs) != 2 {
		return vm.NIL, fmt.Errorf("remove-watch expects 2 args")
	}
	switch ref := vs[0].(type) {
	case *vm.Atom:
		ref.RemoveWatch(vs[1])
	case *vm.Var:
		ref.RemoveWatch(vs[1])
	default:
		return vm.NIL, fmt.Errorf("remove-watch expected Atom or Var")
	}
	return vs[0], nil
}

//lg:native
//lg:name get-validator
func CoreGetValidator(vs ...vm.Value) (vm.Value, error) {
	if len(vs) != 1 {
		return vm.NIL, fmt.Errorf("get-validator expects 1 arg")
	}
	a, ok := vs[0].(*vm.Atom)
	if !ok {
		return vm.NIL, fmt.Errorf("get-validator expected Atom")
	}
	return a.Validator(), nil
}

//lg:native
//lg:name subvec
func CoreSubvecf(vs ...vm.Value) (vm.Value, error) {
	if len(vs) < 2 || len(vs) > 3 {
		return vm.NIL, fmt.Errorf("subvec expects 2-3 args")
	}
	s, ok := vm.ToInt(vs[1])
	if !ok {
		return vm.NIL, fmt.Errorf("subvec expected Int start")
	}

	vs = mapEntryAsVector(vs)
	switch v := vs[0].(type) {
	case vm.ArrayVector:
		end := len(v)
		if len(vs) == 3 {
			e, ok := vm.ToInt(vs[2])
			if !ok {
				return vm.NIL, fmt.Errorf("subvec expected Int end")
			}
			end = e
		}
		if s < 0 || end > len(v) || s > end {
			return vm.NIL, fmt.Errorf("subvec: index out of bounds")
		}
		result := make([]vm.Value, end-s)
		copy(result, v[s:end])
		return vm.NewArrayVector(result), nil
	case vm.PersistentVector:
		end := int(v.Count().(vm.Int))
		if len(vs) == 3 {
			e, ok := vm.ToInt(vs[2])
			if !ok {
				return vm.NIL, fmt.Errorf("subvec expected Int end")
			}
			end = e
		}
		if s < 0 || end > int(v.Count().(vm.Int)) || s > end {
			return vm.NIL, fmt.Errorf("subvec: index out of bounds")
		}
		result := make([]vm.Value, end-s)
		for i := s; i < end; i++ {
			result[i-s] = v.ValueAt(vm.Int(i))
		}
		return vm.NewArrayVector(result), nil
	default:
		return vm.NIL, fmt.Errorf("subvec expected vector")
	}
}

//lg:native
//lg:name double?
func CoreIsDouble(vs ...vm.Value) (vm.Value, error) {
	if len(vs) != 1 {
		return vm.FALSE, nil
	}
	_, ok := vs[0].(vm.Float)
	return vm.Boolean(ok), nil
}

//lg:native
//lg:name instance?
func CoreInstancep(vs ...vm.Value) (vm.Value, error) {
	if len(vs) != 2 {
		return vm.NIL, fmt.Errorf("wrong number of arguments %d", len(vs))
	}

	if t, ok := vs[0].(vm.ValueType); ok {
		if vs[1].Type() == t {
			return vm.TRUE, nil
		}

		if anc := directTypeAncestors(vs[1].Type()); anc != nil {
			return anc.Contains(t), nil
		}
		return vm.FALSE, nil
	}
	if union, ok := vs[0].(*vm.TypeUnion); ok {
		return vm.Boolean(union.Contains(vs[1].Type())), nil
	}

	if marker, ok := vs[0].(vm.Symbol); ok {
		if anc := directTypeAncestors(vs[1].Type()); anc != nil {
			return vm.Boolean(anc.Contains(marker) == vm.TRUE), nil
		}
	}

	if p, ok := vs[0].(*vm.Protocol); ok {
		return vm.Boolean(p.Satisfies(vs[1])), nil
	}
	return vm.FALSE, nil
}

//lg:native
//lg:name ifn?
func CoreIsIFn(vs ...vm.Value) (vm.Value, error) {
	if len(vs) != 1 {
		return vm.FALSE, nil
	}
	switch vs[0].(type) {
	case vm.Fn, vm.Keyword, vm.Symbol, *vm.PersistentMap, *vm.PersistentSet,
		vm.ArrayVector, vm.PersistentVector, *vm.SortedMap, *vm.SortedSet, *vm.Promise:
		return vm.TRUE, nil
	}
	return vm.FALSE, nil
}

//lg:native
//lg:name identical?
func CoreIdentical(vs ...vm.Value) (vm.Value, error) {
	if len(vs) != 2 {
		return vm.NIL, fmt.Errorf("wrong number of arguments %d", len(vs))
	}
	return vm.Boolean(identicalValue(vs[0], vs[1])), nil
}

//lg:native
//lg:name any?
func CoreAnyp(vs ...vm.Value) (vm.Value, error) {
	if len(vs) != 1 {
		return vm.NIL, fmt.Errorf("wrong number of arguments %d", len(vs))
	}
	return vm.TRUE, nil
}

//lg:native
//lg:name unreduced
func CoreUnreduced(vs ...vm.Value) (vm.Value, error) {
	if len(vs) != 1 {
		return vm.NIL, fmt.Errorf("unreduced expects 1 arg")
	}
	if r, ok := vs[0].(*vm.Reduced); ok {
		return r.Deref(), nil
	}
	return vs[0], nil
}

//lg:native
//lg:name ensure-reduced
func CoreEnsureReduced(vs ...vm.Value) (vm.Value, error) {
	if len(vs) != 1 {
		return vm.NIL, fmt.Errorf("ensure-reduced expects 1 arg")
	}
	if _, ok := vs[0].(*vm.Reduced); ok {
		return vs[0], nil
	}
	return vm.NewReduced(vs[0]), nil
}

//lg:native
//lg:name bigint
func CoreBigintf(vs ...vm.Value) (vm.Value, error) {
	if len(vs) != 1 {
		return vm.NIL, fmt.Errorf("bigint expects 1 arg")
	}
	switch v := vs[0].(type) {
	case vm.Int:
		return vm.NewBigIntFromInt64(int64(v)), nil
	case vm.Float:
		f := float64(v)
		if math.IsNaN(f) || math.IsInf(f, 0) {
			return vm.NIL, fmt.Errorf("cannot coerce %s to bigint", vs[0])
		}
		decimal := strconv.FormatFloat(f, 'g', -1, 64)
		i, _, err := new(big.Float).SetPrec(4096).SetMode(big.ToZero).Parse(decimal, 10)
		if err != nil || i == nil {
			return vm.NIL, fmt.Errorf("cannot coerce %s to bigint", vs[0])
		}
		bi, _ := i.Int(nil)
		return vm.NewBigInt(bi), nil
	case *vm.BigInt:
		return v, nil
	case vm.String:
		bi, ok := vm.NewBigIntFromString(string(v))
		if !ok {
			return vm.NIL, fmt.Errorf("cannot parse bigint: %s", v)
		}
		return bi, nil
	}
	return vm.NIL, fmt.Errorf("cannot coerce %s to bigint", vs[0].Type().Name())
}

//lg:native
//lg:name ratio?
func CoreIsRatio(vs ...vm.Value) (vm.Value, error) {
	if len(vs) != 1 {
		return vm.FALSE, nil
	}
	return vm.Boolean(vm.IsRatio(vs[0])), nil
}

//lg:native
//lg:name decimal?
func CoreIsDecimal(vs ...vm.Value) (vm.Value, error) {
	if len(vs) != 1 {
		return vm.FALSE, nil
	}
	return vm.Boolean(vm.IsBigDecimal(vs[0])), nil
}

//lg:native
//lg:name sorted?
func CoreIsSorted(vs ...vm.Value) (vm.Value, error) {
	if len(vs) != 1 {
		return vm.FALSE, nil
	}
	switch vs[0].(type) {
	case *vm.SortedMap, *vm.SortedSet:
		return vm.TRUE, nil
	}
	return vm.FALSE, nil
}

//lg:native
//lg:name map?
func CoreIsMap(vs ...vm.Value) (vm.Value, error) {
	if len(vs) != 1 {
		return vm.FALSE, nil
	}
	switch vs[0].(type) {
	case *vm.PersistentMap, *vm.SortedMap:
		return vm.TRUE, nil
	}
	return vm.FALSE, nil
}

//lg:native
//lg:name set?
func CoreIsSet(vs ...vm.Value) (vm.Value, error) {
	if len(vs) != 1 {
		return vm.FALSE, nil
	}
	switch vs[0].(type) {
	case *vm.PersistentSet, *vm.SortedSet:
		return vm.TRUE, nil
	}
	return vm.FALSE, nil
}

//lg:native
//lg:name map-entry?
func CoreIsMapEntry(vs ...vm.Value) (vm.Value, error) {
	if len(vs) != 1 {
		return vm.FALSE, nil
	}
	if _, ok := vs[0].(vm.MapEntry); ok {
		return vm.TRUE, nil
	}
	return vm.FALSE, nil
}

//lg:native
//lg:name lazy-seq?
func CoreIsLazySeq(vs ...vm.Value) (vm.Value, error) {
	if len(vs) != 1 {
		return vm.FALSE, nil
	}
	if _, ok := vs[0].(*vm.LazySeq); ok {
		return vm.TRUE, nil
	}
	return vm.FALSE, nil
}

//lg:native
//lg:name reversible?
func CoreIsReversible(vs ...vm.Value) (vm.Value, error) {
	if len(vs) != 1 {
		return vm.FALSE, nil
	}
	switch vs[0].(type) {
	case vm.ArrayVector, vm.PersistentVector, *vm.SortedMap, *vm.SortedSet:
		return vm.TRUE, nil
	}
	return vm.FALSE, nil
}

//lg:native
//lg:name counted?
func CoreIsCounted(vs ...vm.Value) (vm.Value, error) {
	if len(vs) != 1 {
		return vm.NIL, fmt.Errorf("counted? expects 1 arg")
	}
	switch vs[0].(type) {
	case vm.ArrayVector, vm.PersistentVector, *vm.TransientVector,
		vm.Map, *vm.PersistentMap, *vm.SortedMap, *vm.TransientMap, *vm.Record, vm.MapEntry,
		vm.Set, *vm.PersistentSet, *vm.SortedSet, *vm.TransientSet,
		*vm.List, *vm.PersistentQueue,
		*vm.ArrayVectorSeq, *vm.PersistentVectorSeq, *vm.MapSeq,
		*vm.Range, *vm.ArrayChunk, *vm.ChunkBuffer:
		return vm.TRUE, nil
	default:
		return vm.FALSE, nil
	}
}

//lg:native
//lg:name rseq
func CoreRseqf(vs ...vm.Value) (vm.Value, error) {
	if len(vs) != 1 {
		return vm.NIL, fmt.Errorf("wrong number of arguments")
	}
	vs = mapEntryAsVector(vs)
	switch v := vs[0].(type) {
	case *vm.SortedMap:
		s := v.RSeq()
		if s == vm.EmptyList {
			return vm.NIL, nil
		}
		return s, nil
	case *vm.SortedSet:
		s := v.RSeq()
		if s == vm.EmptyList {
			return vm.NIL, nil
		}
		return s, nil
	case vm.ArrayVector:
		n := len(v)
		if n == 0 {
			return vm.NIL, nil
		}
		var s vm.Seq = vm.EmptyList
		for i := range n {
			s = vm.NewCons(v[i], s)
		}
		return s, nil
	case vm.PersistentVector:
		n := v.RawCount()
		if n == 0 {
			return vm.NIL, nil
		}
		var s vm.Seq = vm.EmptyList
		for i := range n {
			s = vm.NewCons(v.ValueAt(vm.MakeInt(i)), s)
		}
		return s, nil
	}
	return vm.NIL, fmt.Errorf("rseq not supported on: %s", vs[0].Type())
}

//lg:native
//lg:name numerator
func CoreNumeratorf(vs ...vm.Value) (vm.Value, error) {
	if len(vs) != 1 {
		return vm.NIL, fmt.Errorf("wrong number of arguments")
	}
	if r, ok := vs[0].(*vm.Ratio); ok {
		num := r.Val().Num()
		return vm.MaybeDowngrade(new(big.Int).Set(num)), nil
	}
	return vm.NIL, fmt.Errorf("numerator expects a Ratio")
}

//lg:native
//lg:name denominator
func CoreDenominatorf(vs ...vm.Value) (vm.Value, error) {
	if len(vs) != 1 {
		return vm.NIL, fmt.Errorf("wrong number of arguments")
	}
	if r, ok := vs[0].(*vm.Ratio); ok {
		den := r.Val().Denom()
		return vm.MaybeDowngrade(new(big.Int).Set(den)), nil
	}
	return vm.NIL, fmt.Errorf("denominator expects a Ratio")
}

//lg:native
//lg:name bigdec
func CoreBigdecf(vs ...vm.Value) (vm.Value, error) {
	if len(vs) != 1 {
		return vm.NIL, fmt.Errorf("wrong number of arguments")
	}
	switch v := vs[0].(type) {
	case *vm.BigDecimal:
		return v, nil
	case vm.Int:
		return vm.NewBigDecimalFromInt64(int64(v)), nil
	case vm.Float:
		f := float64(v)
		if math.IsInf(f, 0) || math.IsNaN(f) {
			return vm.NIL, fmt.Errorf("cannot coerce non-finite float to bigdec")
		}
		return vm.NewBigDecimalFromFloat64(f), nil
	case *vm.BigInt:
		return vm.NewBigDecimalFromBigInt(v.Val()), nil
	case *vm.Ratio:
		f, _ := v.Val().Float64()
		return vm.NewBigDecimalFromFloat64(f), nil
	case vm.String:
		bd, ok := vm.NewBigDecimalFromString(string(v))
		if !ok {
			return vm.NIL, fmt.Errorf("cannot parse bigdec: %s", v)
		}
		return bd, nil
	}
	return vm.NIL, fmt.Errorf("cannot coerce %s to bigdec", vs[0].Type().Name())
}

//lg:native
//lg:name round-bigdec
func CoreRoundBigdec(vs ...vm.Value) (vm.Value, error) {
	if len(vs) != 3 {
		return vm.NIL, fmt.Errorf("round-bigdec expects precision, rounding mode, and value")
	}
	precision, ok := vm.ToInt(vs[0])
	if !ok {
		return vm.NIL, fmt.Errorf("round-bigdec expected integer precision")
	}
	var modeName string
	switch m := vs[1].(type) {
	case vm.Keyword:
		modeName = string(m)
	case vm.Symbol:
		modeName = string(m)
	case vm.String:
		modeName = string(m)
	default:
		return vm.NIL, fmt.Errorf("round-bigdec expected rounding mode")
	}
	modeName = strings.TrimPrefix(strings.ToLower(modeName), ":")
	bd, ok := vs[2].(*vm.BigDecimal)
	if !ok {
		return vs[2], nil
	}
	return roundBigDecimalValue(bd, precision, modeName)
}

//lg:native
//lg:name rationalize
func CoreRationalizef(vs ...vm.Value) (vm.Value, error) {
	if len(vs) != 1 {
		return vm.NIL, fmt.Errorf("wrong number of arguments")
	}
	switch v := vs[0].(type) {
	case *vm.Ratio:
		return v, nil
	case vm.Int:
		return vm.MaybeSimplifyRatio(big.NewRat(int64(v), 1)), nil
	case *vm.BigInt:
		return vm.MaybeSimplifyRatio(new(big.Rat).SetInt(v.Val())), nil
	case vm.Float:
		f := float64(v)
		if math.IsInf(f, 0) || math.IsNaN(f) {
			return vm.NIL, fmt.Errorf("cannot rationalize %s", vs[0].Type().Name())
		}
		if r, ok := new(big.Rat).SetString(strconv.FormatFloat(f, 'f', -1, 64)); ok {
			return vm.MaybeSimplifyRatio(r), nil
		}
		return vm.NIL, fmt.Errorf("cannot rationalize %s", vs[0].Type().Name())
	case *vm.BigDecimal:
		if r, ok := new(big.Rat).SetString(v.Val().Text('f', -1)); ok {
			return vm.MaybeSimplifyRatio(r), nil
		}
		return vm.NIL, fmt.Errorf("cannot rationalize %s", vs[0].Type().Name())
	}
	return vm.NIL, fmt.Errorf("cannot rationalize %s", vs[0].Type().Name())
}

//lg:native
//lg:name quot
func CoreQuotf(vs ...vm.Value) (vm.Value, error) {
	if len(vs) != 2 {
		return vm.NIL, fmt.Errorf("wrong number of arguments %d", len(vs))
	}
	return vm.NumQuot(vs[0], vs[1])
}

//lg:native
//lg:name rem
func CoreRemf(vs ...vm.Value) (vm.Value, error) {
	if len(vs) != 2 {
		return vm.NIL, fmt.Errorf("wrong number of arguments %d", len(vs))
	}
	return vm.NumRem(vs[0], vs[1])
}

//lg:native
//lg:name hash
func CoreHashf(vs ...vm.Value) (vm.Value, error) {
	if len(vs) != 1 {
		return vm.NIL, fmt.Errorf("wrong number of arguments %d", len(vs))
	}
	return vm.MakeInt64(int64(vm.HashValue(vs[0]))), nil
}

//lg:native
//lg:name parse-double
func CoreParseDouble(vs ...vm.Value) (vm.Value, error) {
	if len(vs) != 1 {
		return vm.NIL, fmt.Errorf("wrong number of arguments %d", len(vs))
	}
	s, ok := vs[0].(vm.String)
	if !ok {
		return vm.NIL, fmt.Errorf("parse-double expected String")
	}
	f, err := strconv.ParseFloat(string(s), 64)
	if err != nil {
		return vm.NIL, nil
	}
	return vm.Float(f), nil
}

//lg:native
//lg:name parse-boolean
func CoreParseBool(vs ...vm.Value) (vm.Value, error) {
	if len(vs) != 1 {
		return vm.NIL, fmt.Errorf("wrong number of arguments %d", len(vs))
	}
	s, ok := vs[0].(vm.String)
	if !ok {
		return vm.NIL, fmt.Errorf("parse-boolean expected String")
	}
	switch string(s) {
	case "true":
		return vm.TRUE, nil
	case "false":
		return vm.FALSE, nil
	}
	return vm.NIL, nil
}

//lg:native
//lg:name NaN?
func CoreIsNaN(vs ...vm.Value) (vm.Value, error) {
	if len(vs) != 1 {
		return vm.FALSE, nil
	}
	switch v := vs[0].(type) {
	case vm.Float:
		return vm.Boolean(math.IsNaN(float64(v))), nil
	case vm.Float32:
		return vm.Boolean(math.IsNaN(float64(v))), nil
	case vm.Int, *vm.BigInt, *vm.Ratio, *vm.BigDecimal:
		return vm.FALSE, nil
	default:
		return vm.NIL, fmt.Errorf("NaN? requires a number, got %s", vs[0].Type().Name())
	}
}

//lg:native
//lg:name infinite?
func CoreIsInfinite(vs ...vm.Value) (vm.Value, error) {
	if len(vs) != 1 {
		return vm.FALSE, nil
	}
	if f, ok := vs[0].(vm.Float); ok {
		return vm.Boolean(math.IsInf(float64(f), 0)), nil
	}
	return vm.FALSE, nil
}

//lg:native
//lg:name boolean?
func CoreIsBool(vs ...vm.Value) (vm.Value, error) {
	if len(vs) != 1 {
		return vm.FALSE, nil
	}
	_, ok := vs[0].(vm.Boolean)
	return vm.Boolean(ok), nil
}

//lg:native
//lg:name char?
func CoreIsChar(vs ...vm.Value) (vm.Value, error) {
	if len(vs) != 1 {
		return vm.FALSE, nil
	}
	_, ok := vs[0].(vm.Char)
	return vm.Boolean(ok), nil
}

//lg:native
//lg:name var?
func CoreIsVar(vs ...vm.Value) (vm.Value, error) {
	if len(vs) != 1 {
		return vm.FALSE, nil
	}
	_, ok := vs[0].(*vm.Var)
	return vm.Boolean(ok), nil
}

//lg:native
//lg:name byte-array
func CoreByteArrayf(vs ...vm.Value) (vm.Value, error) {
	return buildArray(vm.ArrayByte, vs)
}

//lg:native
//lg:name object-array
func CoreObjectArrayf(vs ...vm.Value) (vm.Value, error) {
	return buildArray(vm.ArrayObject, vs)
}

//lg:native
//lg:name make-array
func CoreMakeArrayf(vs ...vm.Value) (vm.Value, error) {
	if len(vs) != 2 {
		return vm.NIL, fmt.Errorf("make-array expects 2 args (type, size)")
	}
	size, ok := vs[1].(vm.Int)
	if !ok {
		return vm.NIL, fmt.Errorf("make-array size must be Int")
	}
	n := int(size)
	if n < 0 {
		return vm.NIL, fmt.Errorf("negative array size: %d", n)
	}
	switch t := vs[0].(type) {
	case vm.Keyword:
		switch string(t) {
		case "byte":
			return vm.NewByteArray(n), nil
		case "int", "long":
			return vm.NewIntArray(n), nil
		case "double", "float":
			return vm.NewFloatArray(n), nil
		case "object":
			return vm.NewObjectArray(n), nil
		}
		return vm.NIL, fmt.Errorf("unknown array type: %s", t)
	default:

		return vm.NewObjectArray(n), nil
	}
}

//lg:native
//lg:name aget
func CoreAgetf(vs ...vm.Value) (vm.Value, error) {
	if len(vs) < 2 {
		return vm.NIL, fmt.Errorf("wrong number of arguments %d", len(vs))
	}
	arr, ok := vs[0].(*vm.TypedArray)
	if !ok {
		return vm.NIL, fmt.Errorf("aget expects array, got %s", vs[0].Type().Name())
	}
	idx, ok := vs[1].(vm.Int)
	if !ok {
		return vm.NIL, fmt.Errorf("aget index must be Int")
	}
	i := int(idx)
	if i < 0 || i >= arr.Len() {
		return vm.NIL, fmt.Errorf("array index %d out of bounds for length %d", i, arr.Len())
	}
	val := arr.Get(i)

	for _, extra := range vs[2:] {
		inner, ok := val.(*vm.TypedArray)
		if !ok {
			return vm.NIL, fmt.Errorf("aget nested: expected array, got %s", val.Type().Name())
		}
		idx, ok := extra.(vm.Int)
		if !ok {
			return vm.NIL, fmt.Errorf("aget index must be Int")
		}
		j := int(idx)
		if j < 0 || j >= inner.Len() {
			return vm.NIL, fmt.Errorf("array index %d out of bounds for length %d", j, inner.Len())
		}
		val = inner.Get(j)
	}
	return val, nil
}

//lg:native
//lg:name aset
func CoreAsetf(vs ...vm.Value) (vm.Value, error) {
	if len(vs) != 3 {
		return vm.NIL, fmt.Errorf("wrong number of arguments %d", len(vs))
	}
	arr, ok := vs[0].(*vm.TypedArray)
	if !ok {
		return vm.NIL, fmt.Errorf("aset expects array, got %s", vs[0].Type().Name())
	}
	idx, ok := vs[1].(vm.Int)
	if !ok {
		return vm.NIL, fmt.Errorf("aset index must be Int")
	}
	i := int(idx)
	if i < 0 || i >= arr.Len() {
		return vm.NIL, fmt.Errorf("array index %d out of bounds for length %d", i, arr.Len())
	}
	if err := arr.Set(i, vs[2]); err != nil {
		return vm.NIL, err
	}
	return vs[2], nil
}

//lg:native
//lg:name alength
func CoreAlengthf(vs ...vm.Value) (vm.Value, error) {
	if len(vs) != 1 {
		return vm.NIL, fmt.Errorf("wrong number of arguments %d", len(vs))
	}
	arr, ok := vs[0].(*vm.TypedArray)
	if !ok {
		return vm.NIL, fmt.Errorf("alength expects array, got %s", vs[0].Type().Name())
	}
	return vm.MakeInt(arr.Len()), nil
}

//lg:native
//lg:name aclone
func CoreAclonef(vs ...vm.Value) (vm.Value, error) {
	if len(vs) != 1 {
		return vm.NIL, fmt.Errorf("wrong number of arguments %d", len(vs))
	}
	arr, ok := vs[0].(*vm.TypedArray)
	if !ok {
		return vm.NIL, fmt.Errorf("aclone expects array, got %s", vs[0].Type().Name())
	}
	return arr.Clone(), nil
}

//lg:native
//lg:name bytes
func CoreBytesf(vs ...vm.Value) (vm.Value, error) {
	if len(vs) != 1 {
		return vm.NIL, fmt.Errorf("wrong number of arguments %d", len(vs))
	}
	switch v := vs[0].(type) {
	case vm.String:
		data := []byte(string(v))
		return vm.NewByteArrayFrom(data), nil
	case *vm.TypedArray:
		if v.Kind() == vm.ArrayByte {
			return v, nil
		}
	}
	return vm.NIL, fmt.Errorf("bytes expects String or byte-array, got %s", vs[0].Type().Name())
}

//lg:native
//lg:name doubles
func CoreDoublesf(vs ...vm.Value) (vm.Value, error) {
	if len(vs) != 1 {
		return vm.NIL, fmt.Errorf("wrong number of arguments %d", len(vs))
	}
	if a, ok := vs[0].(*vm.TypedArray); ok && a.Kind() == vm.ArrayFloat {
		return a, nil
	}
	return buildArray(vm.ArrayFloat, vs)
}

//lg:native
//lg:name bytes?
func CoreBytesP(vs ...vm.Value) (vm.Value, error) {
	if len(vs) != 1 {
		return vm.FALSE, nil
	}
	a, ok := vs[0].(*vm.TypedArray)
	return vm.Boolean(ok && a.Kind() == vm.ArrayByte), nil
}

//lg:native
//lg:name var-get
func CoreVarGet(vs ...vm.Value) (vm.Value, error) {
	if len(vs) != 1 {
		return vm.NIL, fmt.Errorf("var-get expects 1 arg")
	}
	v, ok := vs[0].(*vm.Var)
	if !ok {
		return vm.NIL, fmt.Errorf("var-get expects a Var")
	}
	return v.Deref(), nil
}

//lg:native
//lg:name bound?
func CoreBoundQ(vs ...vm.Value) (vm.Value, error) {
	if len(vs) != 1 {
		return vm.NIL, fmt.Errorf("bound? expects 1 arg")
	}
	v, ok := vs[0].(*vm.Var)
	if !ok {
		return vm.NIL, fmt.Errorf("bound? expects a Var")
	}
	if v.IsBound() {
		return vm.TRUE, nil
	}
	return vm.FALSE, nil
}

//lg:native
//lg:name -copy-form-source!
func CoreCopyFormSource(vs ...vm.Value) (vm.Value, error) {
	if len(vs) != 2 {
		return vm.NIL, fmt.Errorf("-copy-form-source! expects 2 args")
	}
	if info := vm.FormSource.Get(vs[0]); info != nil {
		vm.FormSource.Set(vs[1], *info)
	}
	return vs[1], nil
}

//lg:native
//lg:name chunk->fn
func CoreChunkToFnFn(vs ...vm.Value) (vm.Value, error) {
	if len(vs) != 3 {
		return vm.NIL, fmt.Errorf("chunk->fn expects (arity variadic? chunk), got %d args", len(vs))
	}
	arityV, ok := vs[0].(vm.Int)
	if !ok {
		return vm.NIL, fmt.Errorf("chunk->fn: arity must be Int, got %s", vs[0].Type().Name())
	}
	variadic := false
	if b, ok := vs[1].(vm.Boolean); ok {
		variadic = bool(b)
	} else if vs[1] != vm.NIL {
		return vm.NIL, fmt.Errorf("chunk->fn: variadic? must be Boolean or nil, got %s", vs[1].Type().Name())
	}
	boxed, ok := vs[2].(*vm.Boxed)
	if !ok {
		return vm.NIL, fmt.Errorf("chunk->fn: third arg must be boxed CodeChunk, got %s", vs[2].Type().Name())
	}
	chunk, ok := boxed.Unbox().(*vm.CodeChunk)
	if !ok {
		return vm.NIL, fmt.Errorf("chunk->fn: boxed value is not a CodeChunk")
	}
	return vm.MakeFunc(int(arityV), variadic, chunk), nil
}

//lg:native
//lg:name make-multi-arity
func CoreMakeMultiArityFn(vs ...vm.Value) (vm.Value, error) {
	if len(vs) != 1 {
		return vm.NIL, fmt.Errorf("make-multi-arity expects 1 arg (list of functions)")
	}
	list, ok := vs[0].(*vm.List)
	if !ok {
		return vm.NIL, fmt.Errorf("make-multi-arity expects a list, got %s", vs[0].Type().Name())
	}
	var fns []vm.Value
	for e := vm.Seq(list); e != nil; e = e.Next() {
		fns = append(fns, e.First())
	}
	return vm.MakeMultiArity(fns)
}

//lg:native
//lg:name intern
func CoreInternf(vs ...vm.Value) (vm.Value, error) {
	if len(vs) < 2 || len(vs) > 3 {
		return vm.NIL, fmt.Errorf("intern expects 2 or 3 args")
	}
	var targetNS *vm.Namespace
	switch n := vs[0].(type) {
	case vm.Symbol:
		targetNS = nsRegistry[resolveNSAlias(string(n))]
	case *vm.Namespace:
		targetNS = n
	default:
		return vm.NIL, fmt.Errorf("intern expects a namespace or symbol")
	}
	if targetNS == nil {
		return vm.NIL, fmt.Errorf("namespace not found")
	}
	sym, ok := vs[1].(vm.Symbol)
	if !ok {
		return vm.NIL, fmt.Errorf("intern expects a symbol name")
	}
	if len(vs) == 2 {
		if existing := targetNS.LookupLocal(sym); existing != nil {
			return existing, nil
		}
		// As in Clojure, the var stays unbound: Def would set a root of nil.
		return targetNS.LookupOrAdd(sym), nil
	}

	if existing := targetNS.LookupLocal(sym); existing != nil {
		existing.SetRoot(vs[2])
		return existing, nil
	}
	v := targetNS.Def(string(sym), vs[2])
	return v, nil
}

//lg:native
//lg:name apply-def-meta!
func CoreApplyDefMetaf(vs ...vm.Value) (vm.Value, error) {
	if len(vs) != 2 {
		return vm.NIL, fmt.Errorf("apply-def-meta! expects 2 args")
	}
	v, ok := vs[0].(*vm.Var)
	if !ok {
		return vm.NIL, fmt.Errorf("apply-def-meta! expects a Var")
	}
	ApplyVarMeta(v, vs[1])
	return v, nil
}

//lg:native
//lg:name create-ns
func CoreCreateNsf(vs ...vm.Value) (vm.Value, error) {
	if len(vs) != 1 {
		return vm.NIL, fmt.Errorf("create-ns expects 1 arg")
	}
	sym, ok := vs[0].(vm.Symbol)
	if !ok {
		return vm.NIL, fmt.Errorf("create-ns expects a symbol")
	}
	return NS(string(sym)), nil
}

//lg:native
//lg:name pop!
func CorePopBang(vs ...vm.Value) (vm.Value, error) {
	if len(vs) != 1 {
		return vm.NIL, fmt.Errorf("pop! expects 1 arg")
	}
	tv, ok := vs[0].(*vm.TransientVector)
	if !ok {
		return vm.NIL, fmt.Errorf("pop! expects a transient vector")
	}
	return tv.Pop()
}

//lg:native
//lg:name uuid?
func CoreIsUUID(vs ...vm.Value) (vm.Value, error) {
	if len(vs) != 1 {
		return vm.FALSE, nil
	}
	_, ok := vs[0].(*vm.UUID)
	return vm.Boolean(ok), nil
}

//lg:native
//lg:name inst?
func CoreIsInst(vs ...vm.Value) (vm.Value, error) {
	if len(vs) != 1 {
		return vm.FALSE, nil
	}
	_, ok := vs[0].(*vm.Instant)
	return vm.Boolean(ok), nil
}

// CoreReadBuiltinTagged reads the built-in tagged literals, #inst and #uuid,
// from their string form. It returns nil for any other tag, so the reader's
// tag policy (clojure.core/-read-tagged) decides what happens next.
//
//lg:native
//lg:name -read-builtin-tagged
func CoreReadBuiltinTagged(vs ...vm.Value) (vm.Value, error) {
	if len(vs) != 2 {
		return vm.NIL, fmt.Errorf("-read-builtin-tagged expects 2 args, got %d", len(vs))
	}
	tag, ok := vs[0].(vm.Symbol)
	if !ok {
		return vm.NIL, nil
	}
	switch tag {
	case "uuid":
		s, ok := vs[1].(vm.String)
		if !ok {
			return vm.NIL, fmt.Errorf("#uuid requires a string, got %s", vs[1].Type().Name())
		}
		if u := vm.ParseUUID(string(s)); u != nil {
			return u, nil
		}
		return vm.NIL, fmt.Errorf("invalid UUID string: %s", s)
	case "inst":
		s, ok := vs[1].(vm.String)
		if !ok {
			return vm.NIL, fmt.Errorf("#inst requires a string, got %s", vs[1].Type().Name())
		}
		if i := vm.ParseInstant(string(s)); i != nil {
			return i, nil
		}
		return vm.NIL, fmt.Errorf("invalid #inst literal: %s", s)
	}
	return vm.NIL, nil
}

//lg:native
//lg:name parse-uuid
func CoreParseUUID(vs ...vm.Value) (vm.Value, error) {
	if len(vs) != 1 {
		return vm.NIL, fmt.Errorf("parse-uuid expects 1 arg")
	}
	s, ok := vs[0].(vm.String)
	if !ok {
		return vm.NIL, fmt.Errorf("parse-uuid expects a string, got %s", vs[0].Type().Name())
	}
	u := vm.ParseUUID(string(s))
	if u == nil {
		return vm.NIL, nil
	}
	return u, nil
}

//lg:native
//lg:name ==
func CoreNumericEq(vs ...vm.Value) (vm.Value, error) {
	if len(vs) < 2 {
		return vm.TRUE, nil
	}
	for i := 1; i < len(vs); i++ {
		if !vm.NumEquivalent(vs[0], vs[i]) {
			return vm.FALSE, nil
		}
	}
	return vm.TRUE, nil
}

// mapEntryAsVector replaces a map entry in vs[0] with the [k v] vector it
// stands for, so the vector natives treat both alike, as Clojure does. vs
// is copied first: it can be the caller's argument slice.
func mapEntryAsVector(vs []vm.Value) []vm.Value {
	if len(vs) == 0 {
		return vs
	}
	e, ok := vs[0].(vm.MapEntry)
	if !ok {
		return vs
	}
	out := append([]vm.Value(nil), vs...)
	out[0] = vm.ArrayVector{e.Key, e.Value}
	return out
}
