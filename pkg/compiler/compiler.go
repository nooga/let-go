/*
 * Copyright (c) 2021-2026 Marcin Gasperowicz <xnooga@gmail.com>
 * SPDX-License-Identifier: MIT
 */

package compiler

import (
	"fmt"
	"io"
	"sort"
	"strings"
	"sync/atomic"
	"unicode"

	"github.com/nooga/let-go/pkg/rt"
	"github.com/nooga/let-go/pkg/vm"
)

// invokeMacro runs a macro expander with core/*macro-form* bound to the
// call form, which defmacro exposes as &form. The expander sees the root's
// bindings, or those of the compiled code when that code, as in a future,
// binds *ns* itself. Expansion is synchronous so push/pop pair here.
func (c *Context) invokeMacro(macroVar *vm.Var, callForm vm.Value, args []vm.Value) (vm.Value, error) {
	ec := vm.RootExecContext
	if c.execContext.HasBinding(rt.CurrentNS) {
		ec = c.execContext
	}
	if mf := macroFormVar(); mf != nil {
		ec.PushBinding(mf, callForm)
		defer ec.PopBinding(mf)
	}
	return ec.Invoke(macroVar.Deref().(vm.Fn), args)
}

var macroFormVarCache *vm.Var

func macroFormVar() *vm.Var {
	if macroFormVarCache == nil {
		if ns := rt.NS(rt.NameCoreNS); ns != nil {
			if v := ns.LookupLocal(vm.Symbol("*macro-form*")); v != nil {
				macroFormVarCache = v
			}
		}
	}
	return macroFormVarCache
}

type Context struct {
	parent     *Context
	consts     *vm.Consts
	chunk      *vm.CodeChunk
	formalArgs map[vm.Symbol]int
	// knownArgs marks the formal args whose host type is statically known
	// (they carried a :tag hint); knownLocals mirrors locals the same way.
	// Only the reflection warning consults them.
	knownArgs   map[vm.Symbol]bool
	argCount    int // total fixed-arity parameter slots, including `_`s
	source      string
	variadric   bool
	locals      []map[vm.Symbol]int
	knownLocals []map[vm.Symbol]bool
	// localSlotCounts mirrors locals: each entry is the raw count of stack
	// slots in that scope. We track this separately because shadowed bindings
	// (e.g. `(let [[a w] ... [b w] ...])`) overwrite the symbol→slot map
	// entry while the older stack slot is still live; len(locals[i]) under-
	// counts in that case, but the stack footprint is bindn (matching
	// let/loop's OP_POP_N). recurCompiler reads from here to compute its
	// `ignore` operand correctly.
	localSlotCounts    []int
	sp                 int
	spMax              int
	isFunction         bool
	isClosure          bool
	closedOversC       int
	closedOvers        map[vm.Symbol]*closureCell
	closedOversSeq     []vm.Symbol
	recurPoints        []*recurPoint
	tailPosition       bool
	debug              bool
	defName            string
	currentForm        vm.Value // tracks the form being compiled for error source info
	currentList        vm.Value // tracks the enclosing list form for error source info
	taggedReaders      *TaggedReaderRegistry
	dataReaderResolver taggedDataReaderResolver
	execContext        *vm.ExecContext
	nsBeforeInNS       *vm.Namespace // set by tryDetectInNS on the top-level context
	giveBack           []func()      // ends the loans of trySimulateNsHelper, on the top-level context
}

func NewCompiler(consts *vm.Consts, ns *vm.Namespace) *Context {
	rt.CurrentNS.SetRoot(ns)
	return &Context{
		consts:             consts,
		source:             "<default>",
		locals:             []map[vm.Symbol]int{},
		closedOvers:        map[vm.Symbol]*closureCell{},
		debug:              false,
		dataReaderResolver: rootDataReaderResolver,
		execContext:        vm.RootExecContext,
	}
}

func NewDebugCompiler(consts *vm.Consts, ns *vm.Namespace) *Context {
	c := NewCompiler(consts, ns)
	c.debug = true
	return c
}

// NewTransientCompiler returns a compiler for ONE transient evaluation (a
// REPL/nREPL input, load-string, eval, a pod or host request): constants the
// evaluation introduces intern into a CHILD pool layered on parent, so they
// stay reachable only through the chunks and functions that use them and are
// collected with them — instead of rooting the parent pool forever, one
// entry per eval, unbounded in a long-lived session.
//
// Every transient-eval site must build its compiler here; a bare NewCompiler
// call is reserved for pools that SHOULD live as long as the process (boot,
// require/ns loading, build tools). Grep for NewCompiler( to audit.
func NewTransientCompiler(parent *vm.Consts, ns *vm.Namespace) *Context {
	return NewCompiler(vm.NewChildConsts(parent), ns)
}

// ChildForEval returns a fresh compilation context for one transient
// top-level evaluation layered on this context's pool: same namespace and
// debug mode, child constant pool (see NewTransientCompiler).
//
// Field semantics: debug and source are COPIED (user setting + error-report
// label); the namespace is inherited through the process-global CurrentNS
// (continuity across evals); everything else (chunk, locals, stack state) is
// freshly initialized — each eval is independent. Repeated calls produce
// SIBLING children of this context's pool, not a nested chain: each transient
// eval's constants live exactly as long as its own chunks, and siblings
// cannot alias each other's index space (Intern only reuses parent indices
// below the child's base).
func (c *Context) ChildForEval() *Context {
	child := NewTransientCompiler(c.consts, rt.CurrentNS.Root().(*vm.Namespace))
	child.debug = c.debug
	child.source = c.source
	child.taggedReaders = c.taggedReaders
	child.dataReaderResolver = c.dataReaderResolver
	child.execContext = c.execContext
	return child
}

// ChildForLoad returns a fresh top-level context for compiling a required
// namespace. Required namespaces share the parent's long-lived constant pool
// and reader/execution configuration, but start with independent compiler
// state and the supplied scratch namespace.
func (c *Context) ChildForLoad(ns *vm.Namespace) *Context {
	child := NewCompiler(c.consts, ns)
	child.debug = c.debug
	child.taggedReaders = c.taggedReaders
	child.dataReaderResolver = c.dataReaderResolver
	child.execContext = c.evaluationExecContext()
	return child
}

func (c *Context) SetSource(source string) *Context {
	c.source = source
	return c
}

// SetTaggedReaders installs explicit Go tagged readers for subsequent Compile
// and CompileMultiple calls. The registry is shared with child eval contexts.
func (c *Context) SetTaggedReaders(registry *TaggedReaderRegistry) *Context {
	c.taggedReaders = registry
	return c
}

func (c *Context) setDataReaderResolver(resolver taggedDataReaderResolver) *Context {
	c.dataReaderResolver = resolver
	return c
}

func (c *Context) setExecContext(ec *vm.ExecContext) *Context {
	c.execContext = ec
	return c
}

func (c *Context) evaluationExecContext() *vm.ExecContext {
	return execContextWithTaggedReaders(c.execContext, c.taggedReaders)
}

// EvaluationExecContext returns the execution context configured for compiled
// code, including the context-local tagged-reader registry binding.
func (c *Context) EvaluationExecContext() *vm.ExecContext {
	return c.evaluationExecContext()
}

func (c *Context) Consts() *vm.Consts {
	return c.consts
}

func (c *Context) CurrentNS() *vm.Namespace {
	return c.execContext.Deref(rt.CurrentNS).(*vm.Namespace)
}

func (c *Context) SetCurrentNS(ns *vm.Namespace) {
	if !c.execContext.SetBinding(rt.CurrentNS, ns) {
		rt.CurrentNS.SetRoot(ns)
	}
}

func (c *Context) Compile(s string) (chunk *vm.CodeChunk, err error) {
	defer vm.RecoverPanic(&err)
	vm.SourceRegistry.Register(c.source, s)
	r := newLispReaderWithResolvers(strings.NewReader(s), c.source, c.taggedReaders, c.dataReaderResolver)
	o, err := r.Read()
	if err != nil {
		return nil, err
	}
	c.resetSP()
	c.chunk = vm.NewCodeChunk(c.consts)
	err = c.compileTopForm(o)
	c.chunk.SetMaxStack(c.spMax)
	if err != nil {
		return nil, err
	}
	c.emit(vm.OP_RETURN)
	c.decSP(1)
	return c.chunk, nil
}

func (c *Context) CompileMultiple(reader io.Reader) (compiled *vm.CodeChunk, result vm.Value, err error) {
	return c.compileMultiple(reader, nil)
}

// CompileMultipleForEntryFrame compiles a program bundle whose native entry
// frame will invoke namespace/name after replay. Only top-level calls to that
// selected entry are omitted from the emitted chunk; every other top-level
// form, including runtime initialization in required namespaces, remains.
// Ordinary CompileMultiple and its bytecode bundles retain their usual entry
// invocation semantics.
func (c *Context) CompileMultipleForEntryFrame(reader io.Reader, namespace, name string) (compiled *vm.CodeChunk, result vm.Value, err error) {
	return c.compileMultiple(reader, &entryFrameCall{namespace: namespace, name: name})
}

type entryFrameCall struct {
	namespace string
	name      string
}

func (c *Context) compileMultiple(reader io.Reader, entry *entryFrameCall) (compiled *vm.CodeChunk, result vm.Value, err error) {
	if ec := c.evaluationExecContext(); ec != c.execContext {
		// Tagged readers give the code a context of its own. Compile on it too,
		// in a copy, because a loader on another goroutine may be using c.
		own := *c
		own.execContext = ec
		return own.compileMultiple(reader, entry)
	}
	defer vm.RecoverPanic(&err)
	// Buffer source for error display
	srcBytes, err := io.ReadAll(reader)
	if err != nil {
		return nil, vm.NIL, err
	}
	src := string(srcBytes)
	vm.SourceRegistry.Register(c.source, src)
	r := newLispReaderWithResolvers(strings.NewReader(src), c.source, c.taggedReaders, c.dataReaderResolver)
	r.execContext = c.execContext
	chunk := vm.NewCodeChunk(c.consts)
	ec := c.evaluationExecContext()
	result = vm.NIL
	compiledForms := 0
	var evalTopForm func(o vm.Value) error
	evalTopForm = func(o vm.Value) error {
		// Clojure's Compiler.eval special-cases a top-level (do ...): each
		// subform is compiled AND evaluated in turn, so an earlier subform's
		// compile-time effect (a require loading a namespace, an in-ns, an
		// intern) is visible when a later subform compiles. This is what
		// makes (do (require 'x) (x/f)) work at the REPL (#195). An empty
		// (do) falls through to compileForm and evaluates to nil.
		if lst, ok := o.(*vm.List); ok && lst.Next() != nil {
			if first, isSym := lst.First().(vm.Symbol); isSym && first == "do" {
				for s := lst.Next(); s != nil; s = s.Next() {
					if err := evalTopForm(s.First()); err != nil {
						return err
					}
				}
				return nil
			}
		}
		if entry != nil && c.CurrentNS().Name() == entry.namespace {
			o, _ = omitTopLevelEntryCall(o, *entry)
		}
		if compiledForms > 0 {
			chunk.Append(vm.OP_POP)
		}
		formchunk := vm.NewCodeChunk(c.consts)
		c.chunk = formchunk
		c.resetSP()
		err := c.compileTopForm(o)
		c.chunk.SetMaxStack(c.spMax)
		if err != nil {
			return err
		}
		chunk.AppendChunk(formchunk)

		formchunk.Append(vm.OP_RETURN)
		var f *vm.Frame
		if c.debug {
			f = vm.NewDebugFrame(formchunk, nil)
		} else {
			f = vm.NewFrame(formchunk, nil)
		}
		f.SetExecContext(ec)
		result, err = f.RunProtected()
		vm.ReleaseFrame(f)
		if err != nil {
			return err
		}
		compiledForms++
		return nil
	}
	sawVoid := false
	for {
		// EOF while skipping whitespace is the clean end of input. Read wraps
		// an EOF inside an unfinished form in a syntax error that also
		// satisfies isErrorEOF, so only this check may end the loop.
		if _, err := r.eatWhitespace(); err != nil {
			if isErrorEOF(err) {
				break
			}
			return nil, result, err
		}
		if err := r.unread(); err != nil {
			return nil, result, err
		}
		o, err := r.Read()
		if err != nil {
			return nil, result, err
		}
		// Comments, #_ discards, and empty reader conditionals read as the
		// VOID sentinel. Compiling them would emit a dead LOAD_CONST/POP pair
		// per occurrence (and let a trailing comment clobber the last value),
		// so skip them here like every other read loop does.
		if o.Type() == vm.VoidType {
			sawVoid = true
			continue
		}
		if err := evalTopForm(o); err != nil {
			return nil, result, err
		}
	}
	// Input that held only no-value forms still evaluates to VOID (not nil),
	// so the REPL keeps echoing nothing for a comment-only line.
	if compiledForms == 0 && sawVoid {
		result = vm.VOID
	}

	c.chunk = chunk

	c.emit(vm.OP_RETURN)
	c.decSP(1)
	return c.chunk, result, nil
}

// compileTopForm compiles a form that is run next. The names of an ns form in
// it are lent to the current namespace, and an in-ns in it moves *ns*, for the
// rest of its compilation. Both are put back afterwards, because they should
// change only when the form runs. An error leaves the root of *ns* moved, as if
// the in-ns had run.
func (c *Context) compileTopForm(o vm.Value) error {
	c.nsBeforeInNS, c.giveBack = nil, nil
	compiled := false
	defer func() {
		for _, giveBack := range c.giveBack {
			giveBack()
		}
		if c.nsBeforeInNS == nil {
			return
		}
		if compiled {
			c.SetCurrentNS(c.nsBeforeInNS)
		} else {
			c.execContext.SetBinding(rt.CurrentNS, c.nsBeforeInNS)
		}
	}()
	err := c.compileForm(o)
	compiled = err == nil
	return err
}

// top returns the context of the top-level form that c is part of.
func (c *Context) top() *Context {
	for c.parent != nil {
		c = c.parent
	}
	return c
}

// omitTopLevelEntryCall removes only a call to the selected entry from a
// top-level expression: (entry ...) or (apply entry ...). The documented guard
// and sequential do forms are traversed, while fn bodies, quotes, and other
// nested expressions are left untouched. Replacing a call with nil preserves
// sibling side effects and the surrounding form's result shape.
func omitTopLevelEntryCall(form vm.Value, entry entryFrameCall) (vm.Value, bool) {
	lst, ok := form.(*vm.List)
	if !ok || lst.RawCount() == 0 {
		return form, false
	}
	head, ok := lst.First().(vm.Symbol)
	if !ok {
		return form, false
	}
	if isEntryCall(lst, head, entry) {
		return vm.NIL, true
	}
	var start int
	switch string(head) {
	case "do", "clojure.core/do":
		start = 1
	case "when-not", "clojure.core/when-not":
		parts := lst.Unbox().([]vm.Value)
		if len(parts) < 3 || !isCompilingAOTGuard(parts[1]) {
			return form, false
		}
		start = 2
	default:
		return form, false
	}
	parts := lst.Unbox().([]vm.Value)
	changed := false
	for i := start; i < len(parts); i++ {
		var omitted bool
		parts[i], omitted = omitTopLevelEntryCall(parts[i], entry)
		changed = changed || omitted
	}
	if !changed {
		return form, false
	}
	return vm.NewList(parts).(*vm.List).WithMeta(lst.Meta()), true
}

// isEntryCall reports whether lst, headed by head, calls the entry directly
// or through apply.
func isEntryCall(lst *vm.List, head vm.Symbol, entry entryFrameCall) bool {
	if entry.matches(head) {
		return true
	}
	if head != "apply" && head != "clojure.core/apply" {
		return false
	}
	parts := lst.Unbox().([]vm.Value)
	if len(parts) < 2 {
		return false
	}
	f, ok := parts[1].(vm.Symbol)
	return ok && entry.matches(f)
}

func (e entryFrameCall) matches(s vm.Symbol) bool {
	return string(s) == e.name || string(s) == e.namespace+"/"+e.name
}

func isCompilingAOTGuard(form vm.Value) bool {
	sym, ok := form.(vm.Symbol)
	return ok && (sym == "*compiling-aot*" || sym == "clojure.core/*compiling-aot*")
}

func (c *Context) emit(op int32) {
	c.chunk.Append(op | int32(c.sp<<16))
}

func (c *Context) emitWithArg(op int32, arg int) {
	c.chunk.Append(op | int32(c.sp<<16))
	c.chunk.Append32(arg)
}

func (c *Context) constant(v vm.Value) int {
	return c.consts.Intern(v)
}

func (c *Context) arg(v vm.Symbol) int {
	n, ok := c.formalArgs[v]
	if !ok {
		return -1
	}
	return n
}

func (c *Context) enterFn(args []vm.Value) (*Context, error) {
	fchunk := vm.NewCodeChunk(c.consts)

	fc := &Context{
		parent:         c,
		consts:         c.consts,
		chunk:          fchunk,
		formalArgs:     make(map[vm.Symbol]int),
		knownArgs:      make(map[vm.Symbol]bool),
		locals:         []map[vm.Symbol]int{},
		closedOvers:    make(map[vm.Symbol]*closureCell),
		closedOversSeq: []vm.Symbol{},
		isFunction:     true,
		tailPosition:   true,
		execContext:    c.execContext,
	}

	for i := range args {
		// Strip metadata wrappers from arg symbols: `[^String s]` is read as
		// `[(with-meta s {:tag String})]`. We don't yet attach meta to locals;
		// a :tag only marks the arg as a known host target for the reflection
		// warning, and dispatch stays dynamic.
		a, tagged := stripBindingMeta(args[i])
		s, ok := a.(vm.Symbol)
		if !ok {
			return nil, NewCompileError("all fn formal arguments must be symbols")
		}
		if s == "&" {
			if fc.variadric {
				return nil, NewCompileError("only one rest argument allowed")
			}
			fc.variadric = true
			continue
		}
		if fc.variadric {
			if i < len(args)-1 {
				return nil, NewCompileError("only one argument allowed after &")
			}
			i = i - 1
		}
		// `_` is the conventional "ignored" placeholder but is still an ordinary
		// symbol in Clojure: it IS bound and may be referenced. When `_` repeats,
		// the last occurrence wins, which the Symbol-keyed map gives us for free
		// by overwriting on assignment. argCount tracks the total slot count,
		// including `_`s, for arity checks.
		fc.argCount++
		fc.formalArgs[s] = i
		fc.knownArgs[s] = tagged
	}
	return fc, nil
}

func (c *Context) leaveFn(ctx *Context) {
	fnchunk := ctx.chunk
	// Record parameter names as debug info (slot -> name), sorted by slot for
	// deterministic output (formalArgs is a map). `_` and `&` are already
	// excluded from formalArgs.
	if len(ctx.formalArgs) > 0 {
		params := make([]vm.LocalVar, 0, len(ctx.formalArgs))
		for name, slot := range ctx.formalArgs {
			params = append(params, vm.LocalVar{Slot: slot, Name: string(name)})
		}
		sort.Slice(params, func(i, j int) bool { return params[i].Slot < params[j].Slot })
		for _, p := range params {
			fnchunk.AddLocalVar(p.Slot, p.Name)
		}
	}
	fnchunk.SetMaxStack(ctx.spMax)
	f := vm.MakeFunc(ctx.argCount, ctx.variadric, fnchunk)
	f.SetName(c.defName)
	n := c.constant(f)
	c.emitWithArg(vm.OP_LOAD_CONST, n)
	c.incSP(1)

	// if we have a closure on our hands then add closed overs
	if ctx.isClosure {
		c.emit(vm.OP_MAKE_CLOSURE)
		for _, s := range ctx.closedOversSeq {
			clo := ctx.closedOvers[s]
			_ = clo.source().emit()
			c.emit(vm.OP_PUSH_CLOSEDOVER)
			c.decSP(1)
		}
	}
}

func (c *Context) symbolLookup(s vm.Symbol) cell {
	// Locals and args in the current scope shadow a closed-over variable of the
	// same name: `(let [v (f v)] v)` where v is also captured from an enclosing
	// scope must see the NEW binding in the body, not the captured value.
	// Checking closedOvers first (as before) made the let binding a no-op.
	local := c.lookupLocal(s)
	if local >= 0 {
		// we have a local symbol in scope
		return &localCell{
			scope: c,
			local: local,
		}
	}
	arg := c.arg(s)
	if arg >= 0 {
		return &argCell{
			scope: c,
			arg:   arg,
		}
	}
	if c.isClosure {
		clo := c.closedOvers[s]
		if clo != nil {
			return clo
		}
	}
	if c.parent == nil {
		return nil
	}
	outer := c.parent.symbolLookup(s)
	if outer != nil {
		c.isClosure = true
		newClosedOver := c.closedOversC
		c.closedOversC++
		c.closedOversSeq = append(c.closedOversSeq, s)
		c.closedOvers[s] = &closureCell{
			src:     outer,
			scope:   c,
			closure: newClosedOver,
		}
		return c.closedOvers[s]
	}
	return nil
}

// compileError creates a CompileError with source info from the given form.
func compileErrorAt(msg string, form vm.Value) *CompileError {
	info := vm.FormSource.Get(form)
	return NewCompileErrorWithSource(msg, info)
}

// stripBindingMeta unwraps a `(with-meta sym meta)` binding form, as the reader
// produces for `^Tag sym`, and reports whether the metadata carried a :tag.
func stripBindingMeta(form vm.Value) (vm.Value, bool) {
	lst, ok := form.(*vm.List)
	if !ok || lst.First() != vm.Symbol("with-meta") {
		return form, false
	}
	rest := lst.Next()
	if rest == nil {
		return form, false
	}
	tagged := false
	if metaForm := rest.Next(); metaForm != nil {
		if meta, ok := metaForm.First().(vm.Lookup); ok {
			tagged = meta.ValueAt(vm.Keyword("tag")) != vm.NIL
		}
	}
	return rest.First(), tagged
}

// hostTargetStaticallyKnown reports whether the target of a host member call
// has a type the compiler can name: a literal, a constructor or ->Record call,
// a with-meta form, or a local whose nearest declaration is known (a :tag hint,
// or a let/loop init that is itself known).
func (c *Context) hostTargetStaticallyKnown(target vm.Value) bool {
	if sym, ok := target.(vm.Symbol); ok {
		return c.lexicalKnown(sym)
	}
	if target.Type() != vm.ListType {
		return true
	}
	seq, ok := target.(vm.Seq)
	if !ok || seq == nil {
		return false
	}
	head, ok := seq.First().(vm.Symbol)
	if !ok {
		return false
	}
	name := string(head)
	// `->` and `->>` are the threading macros, not ->Record constructors.
	isRecordCtor := strings.HasPrefix(name, "->") && name != "->" && name != "->>"
	return name == "with-meta" || isRecordCtor || strings.HasSuffix(name, ".")
}

// compileError creates a CompileError with source info from the current form context.
func (c *Context) compileError(msg string) *CompileError {
	// Try the current form, then walk up the form stack via parent list
	if info := vm.FormSource.Get(c.currentForm); info != nil {
		return NewCompileErrorWithSource(msg, info)
	}
	if info := vm.FormSource.Get(c.currentList); info != nil {
		return NewCompileErrorWithSource(msg, info)
	}
	return NewCompileError(msg)
}

// maxFormSeqLen bounds how many elements compileForm realizes from a non-list
// seq. Lazy sequences have no cheap finiteness test, so this is the backstop
// for the ones isUnboundedSeq cannot recognize, such as a cycle.
const maxFormSeqLen = 1 << 20

// isUnboundedSeq reports whether o is a seq known to never end: iterate, a
// zero-argument range, or a one-argument repeat. Realizing one of these in
// compileForm would never return.
func isUnboundedSeq(o vm.Value) bool {
	switch v := o.(type) {
	case *vm.Iterate, *vm.InfiniteRange:
		return true
	case *vm.Repeat:
		return v.RawCount() < 0
	}
	return false
}

func (c *Context) compileForm(o vm.Value) error {
	// Track current form for error reporting
	prevForm := c.currentForm
	c.currentForm = o
	defer func() { c.currentForm = prevForm }()

	// Emit source location for this form
	if info := vm.FormSource.Get(o); info != nil {
		c.chunk.AddSourceInfo(*info)
	}
	switch o.Type() {
	case vm.IntType, vm.FloatType, vm.StringType, vm.NilType, vm.BooleanType, vm.KeywordType, vm.CharType, vm.VoidType, vm.FuncType, vm.NativeFnType, vm.BigIntType, vm.RatioType, vm.BigDecimalType, vm.UUIDType, vm.InstantType, vm.RegexType, vm.TypeType:
		n := c.constant(o)
		c.emitWithArg(vm.OP_LOAD_CONST, n)
		c.incSP(1)
	case vm.SymbolType:
		symVal := o.(vm.Symbol)
		// If qualified like ns/sym
		if sns, inner := symVal.Namespaced(); sns != vm.NIL {
			// Honor aliases and refers in current ns first — an alias literally
			// named `core` must shadow the auto-referred core ns (issue #529).
			v := c.CurrentNS().Lookup(symVal)
			if v == vm.NIL && string(sns.(vm.Symbol)) == rt.NameCoreNS {
				// Fallback: resolve core/* via the global core ns so (ns ...)
				// expansion works before refers, and so macroexpansions may
				// reference private core vars qualified.
				v = rt.NS(rt.NameCoreNS).Lookup(inner.(vm.Symbol))
			}
			if v == vm.NIL {
				if hc, ok := rt.LookupHostClass(string(symVal)); ok {
					n := c.constant(hc)
					c.emitWithArg(vm.OP_LOAD_CONST, n)
					c.incSP(1)
					return nil
				}
				return c.compileError(fmt.Sprintf("Can't resolve %s in this context", symVal))
			}
			varn := c.constant(v)
			c.emitWithArg(vm.OP_LOAD_VAR, varn)
			c.incSP(1)
			return nil
		}

		cel := c.symbolLookup(symVal)
		if cel != nil {
			return cel.emit()
		}
		// when symbol not found so far we have a free variable on our hands
		v := c.CurrentNS().Lookup(symVal)
		if v == vm.NIL {
			// Host-class fallback: a bare class symbol used as a value (e.g.
			// java.util.Map, CharSequence in `(instance? java.util.Map x)`)
			// resolves to a registered let-go value (typically a type).
			if hc, ok := rt.LookupHostClass(string(symVal)); ok {
				n := c.constant(hc)
				c.emitWithArg(vm.OP_LOAD_CONST, n)
				c.incSP(1)
				return nil
			}
			return c.compileError(fmt.Sprintf("Can't resolve %s in this context", symVal))
		}
		varn := c.constant(v)
		c.emitWithArg(vm.OP_LOAD_VAR, varn)
		c.incSP(1)
	case vm.ArrayVectorType, vm.PersistentVectorType:
		tp := c.tailPosition
		c.tailPosition = false
		elems, ok := orderedLiteralElems(o)
		if !ok {
			return c.compileError("expected vector form")
		}
		if isConstantLiteral(o) {
			// The vector is the constant: one value for every evaluation, as
			// Clojure compiles it. Copied to exact length so a reader-built
			// backing array with spare capacity is never shared.
			c.loadConstant(vm.NewArrayVector(elems))
			c.tailPosition = tp
			return nil
		}
		err := c.compileAggregateWithMeta(o, func() error {
			vector := c.constant(rt.CoreNS.Lookup("vector"))
			c.emitWithArg(vm.OP_LOAD_CONST, vector)
			c.incSP(1)
			n := len(elems)
			for _, e := range elems {
				if err := c.compileForm(e); err != nil {
					return NewCompileError("compiling vector elements").Wrap(err)
				}
			}
			c.emitWithArg(vm.OP_INVOKE, n)
			c.decSP(n)
			return nil
		})
		if err != nil {
			return err
		}
		c.tailPosition = tp
	case vm.MapType, vm.SortedMapType:
		tp := c.tailPosition
		c.tailPosition = false
		if isConstantLiteral(o) {
			// The reader built it with array-map, so it is the value the call
			// would build, in the same order: pool it instead.
			c.loadConstant(o)
			c.tailPosition = tp
			return nil
		}

		ctor := "array-map"
		if sm, ok := o.(*vm.SortedMap); ok {
			if !sm.UsesDefaultComparator() {
				return c.compileError("can't compile a sorted map with a custom comparator as a form: no literal can carry the comparator")
			}
			ctor = "sorted-map"
		}
		err := c.compileAggregateWithMeta(o, func() error {
			mapCtor := c.constant(rt.CoreNS.Lookup(vm.Symbol(ctor)))
			c.emitWithArg(vm.OP_LOAD_CONST, mapCtor)
			c.incSP(1)

			// Get entries via Seq for both Map and PersistentMap
			var count int
			if sq, ok := o.(vm.Sequable); ok {
				s := sq.Seq()
				var entries []vm.Value
				for s != nil && s != vm.EmptyList {
					k, v, ok := vm.MapEntryKV(s.First())
					if !ok {
						s = s.Next()
						continue
					}
					entries = append(entries, k, v)
					s = s.Next()
				}
				count = len(entries) / 2
				for _, e := range entries {
					err := c.compileForm(e)
					if err != nil {
						return NewCompileError("compiling map entry").Wrap(err)
					}
				}
			}

			c.emitWithArg(vm.OP_INVOKE, count*2)
			c.decSP(count * 2)
			return nil
		})
		if err != nil {
			return err
		}
		c.tailPosition = tp
	case vm.SetType, vm.SortedSetType:
		tp := c.tailPosition
		c.tailPosition = false
		if isConstantLiteral(o) {
			c.loadConstant(o)
			c.tailPosition = tp
			return nil
		}

		ctor := "hash-set"
		if ss, ok := o.(*vm.SortedSet); ok {
			if !ss.UsesDefaultComparator() {
				return c.compileError("can't compile a sorted set with a custom comparator as a form: no literal can carry the comparator")
			}
			ctor = "sorted-set"
		}
		err := c.compileAggregateWithMeta(o, func() error {
			setCtor := c.constant(rt.CoreNS.Lookup(vm.Symbol(ctor)))
			c.emitWithArg(vm.OP_LOAD_CONST, setCtor)
			c.incSP(1)

			count := 0
			if sq, ok := o.(vm.Sequable); ok {
				for s := sq.Seq(); s != nil && s != vm.EmptyList; s = s.Next() {
					if err := c.compileForm(s.First()); err != nil {
						return NewCompileError("compiling set element").Wrap(err)
					}
					count++
				}
			}

			c.emitWithArg(vm.OP_INVOKE, count)
			c.decSP(count)
			return nil
		})
		if err != nil {
			return err
		}
		c.tailPosition = tp
	case vm.ListType, vm.SequenceType, vm.RangeType, vm.RepeatType, vm.IterateType:
		prevList := c.currentList
		c.currentList = o
		defer func() { c.currentList = prevList }()
		if o == vm.EmptyList {
			c.emitWithArg(vm.OP_LOAD_CONST, c.constant(vm.EmptyList))
			c.incSP(1)
			return nil
		}
		lst, isList := o.(*vm.List)
		if !isList {
			if seq, ok := o.(vm.Seq); ok {
				if isUnboundedSeq(o) {
					return c.compileError("can't compile an unbounded sequence as a form")
				}
				var vals []vm.Value
				for s := seq; s != nil; s = s.Next() {
					if len(vals) >= maxFormSeqLen {
						return c.compileError(fmt.Sprintf("can't compile a sequence of more than %d elements as a form; is it unbounded?", maxFormSeqLen))
					}
					vals = append(vals, s.First())
				}
				realized, _ := vm.ListType.Box(vals)
				if info := vm.FormSource.Get(o); info != nil {
					vm.FormSource.Set(realized, *info)
				}
				return c.compileForm(realized)
			}
			n := c.constant(o)
			c.emitWithArg(vm.OP_LOAD_CONST, n)
			c.incSP(1)
			return nil
		}
		fn := lst.First()
		// check if we're looking at a special form
		if fn.Type() == vm.SymbolType {
			fnsym := fn.(vm.Symbol)
			formCompiler, ok := specialForms[fnsym]
			if ok {
				return formCompiler(c, o)
			}

			// (Name. args...) — record/type constructor shorthand.
			// Rewrites to (->Name args...) which defrecord defines.
			if len(fnsym) > 1 &&
				fnsym[len(fnsym)-1] == '.' &&
				fnsym[0] != '.' &&
				!strings.HasPrefix(string(fnsym), "->") {
				stem := string(fnsym[:len(fnsym)-1])
				ctor := vm.Symbol("->" + stem)
				args := lst.Next()
				var rewritten vm.Value
				if args == nil {
					rewritten = vm.EmptyList.Cons(ctor)
				} else {
					rewritten = args.Cons(ctor)
				}
				if info := vm.FormSource.Get(o); info != nil {
					vm.FormSource.Set(rewritten, *info)
				}
				return c.compileForm(rewritten)
			}

			if len(fnsym) > 1 && fnsym[0] == '.' && fnsym[1] != '.' {
				newform := lst.Next()
				if newform == nil {
					return NewCompileError("Malformed member expression, expecting (.member target ...)")
				}
				if coll, ok := newform.(vm.Collection); ok && coll.RawCount() < 1 {
					return NewCompileError("Malformed member expression, expecting (.member target ...)")
				}
				instance := newform.First()
				member := vm.EmptyList.Cons(fnsym[1:]).Cons(vm.Symbol("quote"))
				nxt := newform.Next()
				if nxt == nil {
					newform = vm.EmptyList.Cons(member).Cons(instance).Cons(vm.Symbol("."))
				} else {
					newform = nxt.Cons(member).Cons(instance).Cons(vm.Symbol("."))
				}
				if info := vm.FormSource.Get(o); info != nil {
					vm.FormSource.Set(newform, *info)
				}
				return c.compileForm(newform)
			}

			if fnsym == "." {
				// Clojure has two canonical source shapes for the raw dot form,
				// and both arrive with the member unquoted:
				//
				//	(. obj member args...)     bare symbol
				//	(. obj (member args...))   list
				//
				// let-go's internal shape quotes the member -- (. obj 'member
				// args...) -- which is what the (.member obj ...) rewrite above
				// produces. Normalize the source shapes into it so an unquoted
				// member is never compiled as an expression. An already-quoted
				// member is left alone, since that is what the rewrite hands us.
				if normalized := normalizeDotForm(lst); normalized != nil {
					if info := vm.FormSource.Get(o); info != nil {
						vm.FormSource.Set(normalized, *info)
					}
					return c.compileForm(normalized)
				}
				args := lst.Next()
				if args != nil && !c.hostTargetStaticallyKnown(args.First()) {
					rt.EmitReflectionWarningForForm(o, "host-interop", "host target type is not statically known; using dynamic member dispatch")
				}
			}

			// *unchecked-math*: rewrite checked arithmetic to its wrapping
			// counterpart before the call is compiled. Sits after macro-shaped
			// rewrites above and before macro expansion below, so it only ever
			// sees a plain function call.
			if uncheckedMathEnabled() {
				if base := c.resolveCoreArith(fnsym); base != "" {
					var args []vm.Value
					for sq := lst.Next(); sq != nil; sq = sq.Next() {
						args = append(args, sq.First())
					}
					if rewritten := c.rewriteUncheckedArith(base, args); rewritten != nil {
						if info := vm.FormSource.Get(o); info != nil {
							vm.FormSource.Set(rewritten, *info)
						}
						return c.compileForm(rewritten)
					}
				}
			}

			// Locals shadow macros: skip macro expansion if name is bound in the
			// enclosing lexical scope (local, arg, or captured by a closure).
			fvar := vm.Value(vm.NIL)
			if !c.resolvesAsLexical(fnsym) {
				fvar = c.CurrentNS().Lookup(fnsym)
			}
			if fvar != vm.NIL && fvar.(*vm.Var).IsMacro() {
				nxt := lst.Next()
				var argvec []vm.Value
				if nxt != nil {
					if nl, ok := nxt.(*vm.List); ok {
						argvec = nl.Unbox().([]vm.Value)
					} else {
						for s := nxt; s != nil; s = s.Next() {
							argvec = append(argvec, s.First())
						}
					}
				}
				newform, err := c.invokeMacro(fvar.(*vm.Var), o, argvec)
				if err != nil {
					return NewCompileError(fmt.Sprintf("Executing macro %s (%s) failed", fvar, fvar.(*vm.Var).Deref())).Wrap(err)
				}
				if info := vm.FormSource.Get(o); info != nil {
					vm.FormSource.Set(newform, *info)
				}
				return c.compileForm(newform)
			}
		}

		tp := c.tailPosition
		c.tailPosition = false

		args := lst.Next()
		argc := 0
		if args != nil {
			if coll, ok := args.(vm.Collection); ok {
				argc = int(coll.Count().(vm.Int))
			} else {
				for s := args; s != nil; s = s.Next() {
					argc++
				}
			}
		}

		// Try to emit a specialized opcode for known core builtins
		if fn.Type() == vm.SymbolType {
			if fastOp := c.tryFastOpcode(fn.(vm.Symbol), argc); fastOp != 0 {
				// Compile arguments only (no function position on stack)
				for a := lst.Next(); a != nil; a = a.Next() {
					err := c.compileForm(a.First())
					if err != nil {
						return NewCompileError("compiling arguments " + a.First().String()).Wrap(err)
					}
				}
				c.emit(fastOp)
				// argc args -> 1 result: no SP change for unary inc/dec, one
				// slot for a binary op, two for aset.
				c.decSP(argc - 1)
				c.tailPosition = tp
				return nil
			}
		}

		// treat as function invocation if this is not a special form
		err := c.compileForm(fn)
		if err != nil {
			return NewCompileError("compiling function position").Wrap(err)
		}

		for a := lst.Next(); a != nil; a = a.Next() {
			err := c.compileForm(a.First())
			if err != nil {
				return NewCompileError("compiling arguments " + a.First().String()).Wrap(err)
			}
		}

		if tp && c.currentRecurPoint() == nil {
			c.emitWithArg(vm.OP_TAIL_CALL, argc)
		} else {
			c.emitWithArg(vm.OP_INVOKE, argc)
		}
		c.decSP(argc)

		c.tailPosition = tp
	default:
		// Fail closed. Without this arm an unlisted type compiled to nothing
		// and returned nil, and the caller's missing stack slot surfaced much
		// later as "index out of range [-1]". Forms also arrive from macros,
		// eval and tagged readers, so the set of types is open.
		return c.compileError(fmt.Sprintf("cannot compile a value of type %s as a form: %s", o.Type().Name(), o.String()))
	}
	return nil
}

// coreArithNames are the checked arithmetic ops that *unchecked-math* redirects
// to their wrapping counterparts, mirroring Clojure's inliner pairs.
var coreArithNames = []vm.Symbol{"+", "-", "*", "inc", "dec"}

// uncheckedArithFor maps a checked arithmetic op to the qualified unchecked var
// it is rewritten to. Qualified so a local named `unchecked-add` cannot capture
// the rewrite.
var uncheckedArithFor = map[vm.Symbol]vm.Symbol{
	"+":   "clojure.core/unchecked-add",
	"-":   "clojure.core/unchecked-subtract",
	"*":   "clojure.core/unchecked-multiply",
	"inc": "clojure.core/unchecked-inc",
	"dec": "clojure.core/unchecked-dec",
}

// uncheckedMathEnabled reports whether *unchecked-math* is truthy right now.
// Read live rather than cached: it is dynamic, and CompileMultiple evaluates
// each top-level form before compiling the next, so a top-level set! must be
// visible to every later form.
func uncheckedMathEnabled() bool {
	v := rt.NS(rt.NameCoreNS).Lookup(vm.Symbol("*unchecked-math*"))
	if v == vm.NIL {
		return false
	}
	vr, ok := v.(*vm.Var)
	if !ok {
		return false
	}
	return vm.IsTruthy(vr.Deref())
}

// resolveCoreArith returns which core arithmetic op sym resolves to, or "" if
// none. Both `+` and `clojure.core/+` qualify, because Clojure attaches
// unchecked behaviour to the var rather than to the spelling. A lexical
// binding shadows the core var and yields "".
func (c *Context) resolveCoreArith(sym vm.Symbol) vm.Symbol {
	if c.resolvesAsLexical(sym) || c.symbolLookup(sym) != nil {
		return ""
	}
	v := c.CurrentNS().Lookup(sym)
	if v == vm.NIL {
		return ""
	}
	core := rt.NS(rt.NameCoreNS)
	for _, name := range coreArithNames {
		if cv := core.Lookup(name); cv != vm.NIL && cv == v {
			return name
		}
	}
	return ""
}

// rewriteUncheckedArith rewrites a checked arithmetic call into its wrapping
// equivalent under *unchecked-math*, or returns nil to leave the form alone.
//
// The unchecked-* primitives are strict 2-ary (1-ary for negate/inc/dec) while
// + and * are variadic with identity elements, so the arities must be handled
// separately rather than substituted blindly:
//
//	(+) (*) (+ x) (* x)  -> left alone; identity, nothing to wrap
//	(- x)                -> (unchecked-negate x)
//	(+ a b)              -> (unchecked-add a b)
//	(+ a b c)            -> (unchecked-add (unchecked-add a b) c)
func (c *Context) rewriteUncheckedArith(base vm.Symbol, args []vm.Value) vm.Value {
	call2 := func(fn vm.Symbol, a, b vm.Value) vm.Value {
		return vm.EmptyList.Cons(b).Cons(a).Cons(fn)
	}
	call1 := func(fn vm.Symbol, a vm.Value) vm.Value {
		return vm.EmptyList.Cons(a).Cons(fn)
	}

	switch base {
	case "inc", "dec":
		if len(args) != 1 {
			return nil
		}
		return call1(uncheckedArithFor[base], args[0])
	case "-":
		if len(args) == 0 {
			return nil
		}
		if len(args) == 1 {
			return call1(vm.Symbol("clojure.core/unchecked-negate"), args[0])
		}
	case "+", "*":
		if len(args) < 2 {
			return nil
		}
	default:
		return nil
	}

	// Left-nest: ((a op b) op c) op d ...
	acc := call2(uncheckedArithFor[base], args[0], args[1])
	for _, a := range args[2:] {
		acc = call2(uncheckedArithFor[base], acc, a)
	}
	return acc
}

// quotedSymbol reports whether v is already (quote sym) -- the shape the
// (.member obj ...) rewrite produces, which normalizeDotForm must not touch.
func quotedSymbol(v vm.Value) bool {
	lst, ok := v.(*vm.List)
	if !ok || lst.Next() == nil {
		return false
	}
	head, ok := lst.First().(vm.Symbol)
	if !ok || head != "quote" {
		return false
	}
	_, ok = lst.Next().First().(vm.Symbol)
	return ok
}

// normalizeDotForm rewrites Clojure's two canonical raw dot shapes into
// let-go's internal (. obj 'member args...), or returns nil when the form is
// already in that shape, or is too short or too odd to be one.
//
//	(. obj member args...)   -> (. obj 'member args...)
//	(. obj (member args...)) -> (. obj 'member args...)
func normalizeDotForm(lst *vm.List) vm.Value {
	rest := lst.Next()
	if rest == nil {
		return nil
	}
	instance := rest.First()
	memberSeq := rest.Next()
	if memberSeq == nil {
		return nil
	}
	member := memberSeq.First()
	if quotedSymbol(member) {
		return nil // already normalized
	}

	var name vm.Symbol
	var args []vm.Value
	switch m := member.(type) {
	case vm.Symbol:
		name = m
		for sq := memberSeq.Next(); sq != nil; sq = sq.Next() {
			args = append(args, sq.First())
		}
	case *vm.List:
		head, ok := m.First().(vm.Symbol)
		if !ok {
			return nil
		}
		name = head
		for sq := m.Next(); sq != nil; sq = sq.Next() {
			args = append(args, sq.First())
		}
	default:
		return nil
	}

	quoted := vm.EmptyList.Cons(name).(*vm.List).Cons(vm.Symbol("quote")).(*vm.List)
	out := vm.EmptyList
	for i := len(args) - 1; i >= 0; i-- {
		out = out.Cons(args[i]).(*vm.List)
	}
	return out.Cons(quoted).(*vm.List).Cons(instance).(*vm.List).Cons(vm.Symbol("."))
}

// tryFastOpcode returns a specialized opcode for known core builtins,
// or 0 if no fast path is available. Only emits for fixed arities with
// known symbols: unary inc/dec, the binary ops, and 3-arg aset.
func (c *Context) tryFastOpcode(head vm.Symbol, argc int) int32 {
	sym := c.fastOpcodeCoreName(head)
	if sym == "" {
		return 0
	}
	// Under *unchecked-math* the arithmetic ops are rewritten to their
	// wrapping counterparts before this point. Emitting OP_ADD here would
	// re-introduce the overflow check and silently defeat that rewrite.
	if uncheckedMathEnabled() {
		switch sym {
		case "+", "-", "*", "inc", "dec":
			return 0
		}
	}

	switch argc {
	case 3:
		if sym == "aset" {
			return vm.OP_ASET
		}
	case 2:
		switch sym {
		case "aget":
			return vm.OP_AGET
		case "+":
			return vm.OP_ADD
		case "-":
			return vm.OP_SUB
		case "*":
			return vm.OP_MUL
		case "bit-and":
			return vm.OP_BIT_AND
		case "bit-or":
			return vm.OP_BIT_OR
		case "bit-xor":
			return vm.OP_BIT_XOR
		case "bit-and-not":
			return vm.OP_BIT_AND_NOT
		case "bit-shift-left":
			return vm.OP_BIT_SHIFT_LEFT
		case "bit-shift-right":
			return vm.OP_BIT_SHIFT_RIGHT
		case "unsigned-bit-shift-right":
			return vm.OP_UNSIGNED_BIT_SHIFT_RIGHT
		case "unchecked-add":
			return vm.OP_UNCHECKED_ADD
		case "unchecked-subtract":
			return vm.OP_UNCHECKED_SUB
		case "unchecked-multiply":
			return vm.OP_UNCHECKED_MUL
		case "<":
			return vm.OP_LT
		case "<=":
			return vm.OP_LTE
		case ">":
			return vm.OP_GT
		case ">=":
			return vm.OP_GTE
		case "=":
			return vm.OP_EQ
		}
	case 1:
		switch sym {
		case "inc":
			return vm.OP_INC
		case "dec":
			return vm.OP_DEC
		case "bit-not":
			return vm.OP_BIT_NOT
		}
	}
	return 0
}

// fastOpcodeCoreName returns the clojure.core name a call head stands for
// when the head resolves to that core var itself, or "" when it does not.
//
// A fast opcode binds the core semantics at compile time, so it may only
// replace a head that really is the core var: not a local that shadows it,
// and not a same-named var the current namespace defines or refers from
// elsewhere. The identity check against the core ns covers both, where a
// bare "does it resolve" test used to accept any var of that name.
//
// A head qualified to the core ns is what syntax-quote produces, so every
// macro-emitted `+` or `<` arrives this way (#1045). It cannot be lexically
// shadowed, and it resolves the same way the qualified-symbol path in
// compileForm does, aliases included, so it only needs the identity check.
func (c *Context) fastOpcodeCoreName(head vm.Symbol) vm.Symbol {
	core := rt.NS(rt.NameCoreNS)
	if core == nil {
		return ""
	}
	sns, inner := head.Namespaced()
	name := head
	if sns != vm.NIL {
		name = inner.(vm.Symbol)
	} else if c.symbolLookup(head) != nil {
		return "" // a local binding shadows the core var
	}
	coreVar := core.Lookup(name)
	if coreVar == vm.NIL {
		return ""
	}
	resolved := c.CurrentNS().Lookup(head)
	if resolved == vm.NIL && sns != vm.NIL && string(sns.(vm.Symbol)) == rt.NameCoreNS {
		// Same fallback compileForm applies to core/* before refers exist.
		resolved = coreVar
	}
	if resolved != coreVar {
		return ""
	}
	return name
}

func (c *Context) emitWithArgPlaceholder(inst int32) int {
	placeholder := c.currentAddress()
	c.emitWithArg(inst, 0)
	return placeholder
}

func (c *Context) currentAddress() int {
	return c.chunk.Length()
}

func (c *Context) updatePlaceholderArg(placeholder int, arg int) {
	c.chunk.Update32(placeholder+1, int32(arg))
}

func (c *Context) pushLocals() {
	c.locals = append(c.locals, map[vm.Symbol]int{})
	c.knownLocals = append(c.knownLocals, map[vm.Symbol]bool{})
	c.localSlotCounts = append(c.localSlotCounts, 0)
}

func (c *Context) popLocals() {
	c.locals = c.locals[0 : len(c.locals)-1]
	c.knownLocals = c.knownLocals[0 : len(c.knownLocals)-1]
	c.localSlotCounts = c.localSlotCounts[0 : len(c.localSlotCounts)-1]
}

func (c *Context) addLocal(name vm.Symbol) {
	c.locals[len(c.locals)-1][name] = c.sp - 1
	// A new binding is unknown until the caller says otherwise, which also
	// clears a known flag left by an earlier binding of the same name.
	delete(c.knownLocals[len(c.knownLocals)-1], name)
	// Record the source name for this slot as debug info (slot -> name), so it
	// survives into the bundle and can name locals in crash traces.
	if name != "_" {
		c.chunk.AddLocalVar(c.sp-1, string(name))
	}
	// Count every binding, even shadowed ones: the older slot is still on the
	// stack and counts toward this scope's footprint. recurCompiler relies on
	// this to compute `ignore` correctly when crossing a shadowing scope.
	c.localSlotCounts[len(c.localSlotCounts)-1]++
}

func (c *Context) incSP(i int) {
	c.sp += i
	if c.sp > c.spMax {
		c.spMax = c.sp
	}
}

func (c *Context) decSP(i int) {
	c.sp -= i
}

func (c *Context) resetSP() {
	c.sp = 0
	c.spMax = 0
}

func (c *Context) lookupLocal(symbol vm.Symbol) int {
	if len(c.locals) < 1 {
		return -1
	}
	for i := len(c.locals) - 1; i >= 0; i-- {
		local, ok := c.locals[i][symbol]
		if ok {
			return local
		}
	}
	return -1
}

// resolvesAsLexical reports whether symbol is bound as a local, formal arg, or
// closed-over variable anywhere in the enclosing lexical scope, WITHOUT the
// capture side effects of symbolLookup. Used to decide head-position macro
// shadowing: a lexical binding named like a macro/special form (e.g. a local
// `fn`) must shadow it even when the use site is inside a nested fn/closure
// that captures it. lookupLocal alone only sees the current frame, so a
// captured binding would otherwise be mistaken for the macro.
func (c *Context) resolvesAsLexical(symbol vm.Symbol) bool {
	for ctx := c; ctx != nil; ctx = ctx.parent {
		if ctx.isClosure && ctx.closedOvers[symbol] != nil {
			return true
		}
		if ctx.lookupLocal(symbol) >= 0 {
			return true
		}
		if ctx.arg(symbol) >= 0 {
			return true
		}
	}
	return false
}

// lexicalKnown reports whether symbol's nearest lexical declaration is a
// statically known host target. It walks scopes as resolvesAsLexical does and
// stops at the first context that declares symbol, so an unhinted inner
// binding masks a hinted outer one. A closed-over symbol is answered by the
// enclosing context that declares it.
func (c *Context) lexicalKnown(symbol vm.Symbol) bool {
	for ctx := c; ctx != nil; ctx = ctx.parent {
		for i := len(ctx.locals) - 1; i >= 0; i-- {
			if _, ok := ctx.locals[i][symbol]; ok {
				return ctx.knownLocals[i][symbol]
			}
		}
		if _, ok := ctx.formalArgs[symbol]; ok {
			return ctx.knownArgs[symbol]
		}
	}
	return false
}

type recurPoint struct {
	address int
	locals  int
	argsc   int
}

func (c *Context) pushRecurPoint(argsc int) {
	c.recurPoints = append(c.recurPoints, &recurPoint{
		address: c.currentAddress(),
		locals:  len(c.locals),
		argsc:   argsc,
	})
}

func (c *Context) popRecurPoint() {
	if len(c.recurPoints) > 0 {
		c.recurPoints = c.recurPoints[:len(c.recurPoints)-1]
	}
}

func (c *Context) currentRecurPoint() *recurPoint {
	if len(c.recurPoints) > 0 {
		return c.recurPoints[len(c.recurPoints)-1]
	}
	return nil
}

type formCompilerFunc func(*Context, vm.Value) error

var specialForms map[vm.Symbol]formCompilerFunc

func compilerInit() {
	specialForms = map[vm.Symbol]formCompilerFunc{
		"if":    ifCompiler,
		"do":    doCompiler,
		"def":   defCompiler,
		"set!":  setBangCompiler,
		"fn*":   fnCompiler,
		"quote": quoteCompiler,
		"var":   varCompiler,
		"let*":  letCompiler,
		"loop*": loopCompiler,
		"recur": recurCompiler,
		"try":   tryCompiler,
	}
}

// caughtSymCounter feeds freshCaughtSym. Atomic because the stdlib
// determinism test compiles concurrently.
var caughtSymCounter atomic.Int64

// freshCaughtSym returns a binding symbol for a desugared catch handler that
// cannot collide with user bindings or with an enclosing try's own handler.
// The trailing tab makes the name unforgeable: the reader cannot produce a
// symbol containing whitespace, so no user source can shadow or reference it.
func freshCaughtSym() vm.Symbol {
	return vm.Symbol(fmt.Sprintf("__lg-caught-%d\t", caughtSymCounter.Add(1)))
}

func makeList(items ...vm.Value) (vm.Value, error) {
	return vm.ListType.Box(items)
}

func mustQuote(v vm.Value) vm.Value {
	q, err := makeList(vm.Symbol("quote"), v)
	if err != nil {
		panic(err) // two-element list construction cannot fail
	}
	return q
}
func tryCompiler(c *Context, form vm.Value) error {
	// Parse: (try body... (catch sym catch-body...) (finally finally-body...))
	nxt := form.(*vm.List).Next()
	if nxt == nil {
		return NewCompileError("try requires a body")
	}

	// Collect all args into a slice, handling both List and Cons/LazySeq
	var allForms []vm.Value
	for s := nxt; s != nil; s = s.Next() {
		allForms = append(allForms, s.First())
	}

	// Separate body, catch clauses, and finally forms
	type catchClause struct {
		class   vm.Symbol // "" for let-go's bare (catch bind-sym body...)
		binding vm.Symbol
		body    []vm.Value
	}
	var bodyForms []vm.Value
	var catchSym vm.Symbol
	var catchForms []vm.Value
	var finallyForms []vm.Value
	var catchClauses []catchClause
	hasCatch := false

	for _, f := range allForms {
		if seq, ok := f.(vm.Seq); ok {
			first := seq.First()
			if first != nil && first.Type() == vm.SymbolType {
				sym := first.(vm.Symbol)
				if sym == "catch" {
					hasCatch = true
					rest := seq.Next()
					if rest == nil {
						return NewCompileError("catch requires a binding symbol")
					}
					// Clojure-compatible form: (catch ClassSym bind-sym body...)
					// vs let-go's bare (catch bind-sym body...). A binding is
					// always a simple unqualified symbol, so a class-shaped
					// first token — qualified/dotted, or an uppercase simple
					// symbol — followed by a symbol marks a typed clause.
					// There is deliberately NO token-count fallback: under
					// class dispatch it would misread the bare
					// (catch e foo bar) as a typed clause on binding e.
					// JVM class names are never lowercase-simple.
					classSym := vm.Symbol("")
					if rest.Next() != nil {
						firstSym, firstIsSym := rest.First().(vm.Symbol)
						_, secondIsSym := rest.Next().First().(vm.Symbol)
						qualified := firstIsSym && strings.ContainsAny(string(firstSym), "./")
						upperSimple := false
						if firstIsSym && !qualified {
							for _, r := range string(firstSym) {
								upperSimple = unicode.IsUpper(r)
								break
							}
						}
						if firstIsSym && secondIsSym && (qualified || upperSimple) {
							classSym = firstSym
							rest = rest.Next() // drop the leading class symbol
						}
					}
					bindSym, ok := rest.First().(vm.Symbol)
					if !ok {
						return NewCompileError("catch requires a binding symbol")
					}
					var clauseBody []vm.Value
					for cb := rest.Next(); cb != nil; cb = cb.Next() {
						clauseBody = append(clauseBody, cb.First())
					}
					catchClauses = append(catchClauses, catchClause{
						class:   classSym,
						binding: bindSym,
						body:    clauseBody,
					})
					continue
				}
				if sym == "finally" {
					for fb := seq.Next(); fb != nil; fb = fb.Next() {
						finallyForms = append(finallyForms, fb.First())
					}
					continue
				}
			}
		}
		bodyForms = append(bodyForms, f)
	}

	if len(catchClauses) > 0 {
		// Desugar typed and/or multiple clauses (bare included) into a single
		// handler that dispatches on exception class in source order and
		// rethrows when nothing matches (the IR builder's parse-try generates
		// the same form — keep them in lockstep):
		//
		//   (catch <caught>
		//     (if (core/instance? Class1 <caught>) (let* [b1 <caught>] body1...)
		//       ... (core/throw <caught>)))
		//
		// core/-qualified so a user shadowing instance? or throw cannot
		// capture the dispatch. A bare clause is dispatched as Throwable —
		// catch-everything, but (per catch-matches?) never the scope-
		// cancellation condition — making any later clauses dead, like
		// Clojure's ordered catch clauses. There is deliberately no fast
		// path for a lone bare clause: routing it through catch-matches? is
		// what keeps (catch e ...) from swallowing cancellation.
		caught := freshCaughtSym()
		acc, err := makeList(vm.Symbol("core/throw"), caught)
		if err != nil {
			return NewCompileError("building catch dispatch").Wrap(err)
		}
		for i := len(catchClauses) - 1; i >= 0; i-- {
			cl := catchClauses[i]
			armParts := append([]vm.Value{vm.Symbol("let*"), vm.ArrayVector{cl.binding, caught}}, cl.body...)
			arm, err := makeList(armParts...)
			if err != nil {
				return NewCompileError("building catch dispatch").Wrap(err)
			}
			class := cl.class
			if class == "" {
				class = "Throwable"
			}
			// catch-matches? resolves the class at dispatch time (a JVM-only
			// class let-go does not model never matches, rather than failing
			// compilation) and gives Throwable its catch-everything role
			// EXCEPT the scope-cancellation condition.
			test, err := makeList(vm.Symbol("core/catch-matches?"), mustQuote(class), caught)
			if err != nil {
				return NewCompileError("building catch dispatch").Wrap(err)
			}
			acc, err = makeList(vm.Symbol("if"), test, arm, acc)
			if err != nil {
				return NewCompileError("building catch dispatch").Wrap(err)
			}
		}
		catchSym = caught
		catchForms = []vm.Value{acc}
	}

	if !hasCatch && len(finallyForms) == 0 {
		// No catch or finally — just compile body as do
		for i, bf := range bodyForms {
			err := c.compileForm(bf)
			if err != nil {
				return err
			}
			if i < len(bodyForms)-1 {
				c.emit(vm.OP_POP)
				c.decSP(1)
			}
		}
		return nil
	}

	// Emit: OP_TRY_PUSH catchOffset finallyOffset
	tryPushAddr := c.currentAddress()
	c.emit(vm.OP_TRY_PUSH)
	c.chunk.Append32(0) // placeholder for catchOffset
	c.chunk.Append32(0) // placeholder for finallyOffset

	// Compile body
	tc := c.tailPosition
	c.tailPosition = false
	if len(bodyForms) == 0 {
		c.emitWithArg(vm.OP_LOAD_CONST, c.constant(vm.NIL))
		c.incSP(1)
	} else {
		for i, bf := range bodyForms {
			err := c.compileForm(bf)
			if err != nil {
				return err
			}
			if i < len(bodyForms)-1 {
				c.emit(vm.OP_POP)
				c.decSP(1)
			}
		}
	}

	// Layout (see exHandler/handleError in pkg/vm for the runtime side):
	//
	//   TRY_PUSH catchOff finOff       ; either offset 0 means "absent"
	//     <body>
	//   TRY_POP                        ; normal completion retires the handler
	//   JUMP finally (or after)
	//   catch:                         ; only when hasCatch
	//     <bind, catch body>
	//   TRY_POP                        ; only when a finally follows: the
	//                                  ; handler outlives catch entry so a
	//                                  ; throw from the catch body routes
	//                                  ; through the finally
	//   finally:                       ; single copy, shared by both paths
	//     <finally forms>
	//   FINALLY_END finallyOff         ; abnormal entry: rethrow the pending
	//   after:                         ; error; normal entry: no-op
	//
	// The normal path enters the finally with the try/catch result on the
	// stack; an abnormal entry (handleError) cuts the stack to savedSP and
	// pushes a placeholder so both paths run the finally at the same depth.
	// FINALLY_END carries the finally address so it can tell its own
	// abnormally-entered handler from an outer one that is also mid-finally.
	hasFinally := len(finallyForms) > 0

	// Normal completion: pop handler, jump to the finally (or the end)
	c.emit(vm.OP_TRY_POP)
	jumpOverCatchAddr := c.currentAddress()
	c.emitWithArg(vm.OP_JUMP, 0) // placeholder

	// Catch block starts here. The VM restored SP to savedSP and pushed the
	// thrown value, so the runtime SP matches the static sp (savedSP+1).
	catchAddr := c.currentAddress()

	if hasCatch {
		// Bind the thrown value as a local
		c.pushLocals()
		c.addLocal(catchSym)

		if len(catchForms) == 0 {
			// No catch body — push nil as catch result
			c.emitWithArg(vm.OP_LOAD_CONST, c.constant(vm.NIL))
			c.incSP(1)
		} else {
			for i, cf := range catchForms {
				err := c.compileForm(cf)
				if err != nil {
					return err
				}
				if i < len(catchForms)-1 {
					c.emit(vm.OP_POP)
					c.decSP(1)
				}
			}
		}

		// Pop catch binding, keep catch result
		c.emitWithArg(vm.OP_POP_N, 1)
		c.decSP(1)
		c.popLocals()

		if hasFinally {
			// The handler survived catch entry (handleError keeps it when a
			// finally exists); retire it now that the catch completed, then
			// fall through into the finally.
			c.emit(vm.OP_TRY_POP)
		}
	}

	// catchOffset stays 0 (sentinel: no catch) for a finally-only try, so a
	// throw in the body routes to the finally instead of swallowing the error.
	if hasCatch {
		c.chunk.Update32(tryPushAddr+1, int32(catchAddr-tryPushAddr))
	}

	if hasFinally {
		finallyAddr := c.currentAddress()
		c.chunk.Update32(tryPushAddr+2, int32(finallyAddr-tryPushAddr))
		c.chunk.Update32(jumpOverCatchAddr+1, int32(finallyAddr-jumpOverCatchAddr))

		for i, ff := range finallyForms {
			if err := c.compileForm(ff); err != nil {
				return err
			}
			if i < len(finallyForms)-1 {
				c.emit(vm.OP_POP)
				c.decSP(1)
			}
		}
		// Discard the finally result, keep the try/catch result (or the
		// abnormal-entry placeholder).
		c.emit(vm.OP_POP)
		c.decSP(1)

		finallyEndAddr := c.currentAddress()
		c.emitWithArg(vm.OP_FINALLY_END, finallyAddr-finallyEndAddr)
	} else {
		afterAddr := c.currentAddress()
		c.chunk.Update32(jumpOverCatchAddr+1, int32(afterAddr-jumpOverCatchAddr))
	}

	c.tailPosition = tc
	return nil
}

func recurCompiler(c *Context, form vm.Value) error {
	if !c.tailPosition {
		return NewCompileError("recur is only allowed in tail position")
	}
	rp := c.currentRecurPoint()

	tp := c.tailPosition
	c.tailPosition = false

	args := form.(*vm.List).Next()
	argc := 0
	if args != nil {
		if coll, ok := args.(vm.Collection); ok {
			argc = int(coll.Count().(vm.Int))
		} else {
			for s := args; s != nil; s = s.Next() {
				argc++
			}
		}
	}

	if rp != nil {
		if argc != rp.argsc {
			return NewCompileError("recur argument count must match loop bindings count")
		}
	} else {
		if !c.isFunction {
			return NewCompileError("recur is only allowed inside loops and functions")
		}
		if argc != c.argCount {
			return NewCompileError("recur argument count must match function argument count")
		}
	}

	for args != nil {
		err := c.compileForm(args.First())
		if err != nil {
			return NewCompileError("compiling recur arguments").Wrap(err)
		}
		args = args.Next()
	}

	if rp != nil {
		passedScopes := len(c.locals) - rp.locals
		ignore := 0
		if passedScopes > 0 {
			passedLocals := 0
			for i := range passedScopes {
				// Use the per-scope slot count rather than len(map): a scope
				// with shadowed names has more live stack slots than distinct
				// symbols, and OP_RECUR must drop all of them.
				passedLocals += c.localSlotCounts[len(c.localSlotCounts)-i-1]
			}
			ignore += passedLocals
		}
		c.emitWithArg(vm.OP_RECUR, c.currentAddress()-rp.address)
		c.chunk.Append32(argc)
		c.chunk.Append32(ignore)
	} else if c.isFunction {
		c.emitWithArg(vm.OP_RECUR_FN, argc)
	}
	c.tailPosition = tp
	c.decSP(argc - 1) // this is needed to keep the balance of if branches
	return nil
}

// parseBindingsVector extracts binding forms from a vector.
func parseBindingsVector(val vm.Value) ([]vm.Value, error) {
	switch bv := val.(type) {
	case vm.ArrayVector:
		return []vm.Value(bv), nil
	case vm.PersistentVector:
		return bv.Unbox().([]vm.Value), nil
	default:
		return nil, fmt.Errorf("bindings should be a vector, got %T: %v", val, val)
	}
}

// compileBindings validates and compiles let/loop bindings sequentially.
func compileBindings(c *Context, binds []vm.Value, opName string) (int, error) {
	bindn := 0
	for i := 0; i < len(binds); i += 2 {
		// Strip a metadata wrapper from the binding name: `^long x` is read as
		// `(with-meta x {:tag long})`. As with fn params, we don't yet attach
		// the tag to the local (a future hook for the IR typeinfer pass); the
		// tag only marks the local as a known host target for the reflection
		// warning.
		name, tagged := stripBindingMeta(binds[i])
		if name.Type() != vm.SymbolType {
			return 0, c.compileError(fmt.Sprintf("%s binding name must be a symbol: %v", opName, name))
		}
		if i+1 >= len(binds) {
			return 0, NewCompileError(fmt.Sprintf("%s bindings must have even number of forms", opName))
		}
		value := binds[i+1]
		// Decided before addLocal so the init sees the enclosing bindings,
		// not the name it is about to bind. Only let infers from the init: a
		// loop local can be rebound to anything by recur, so only its hint
		// counts.
		known := tagged || (opName == "let" && c.hostTargetStaticallyKnown(value))
		err := c.compileForm(value)
		if err != nil {
			return 0, NewCompileError(fmt.Sprintf("compiling %s binding", opName)).Wrap(err)
		}
		c.addLocal(name.(vm.Symbol))
		if known {
			c.knownLocals[len(c.knownLocals)-1][name.(vm.Symbol)] = true
		}
		bindn++
	}
	return bindn, nil
}

func loopCompiler(c *Context, form vm.Value) error {
	bindings := form.(*vm.List).Next()
	if bindings == nil {
		return NewCompileError("loop requires bindings")
	}
	binds, err := parseBindingsVector(bindings.First())
	if err != nil {
		return NewCompileError("loop bindings should be a vector").Wrap(err)
	}
	body := bindings.Next()
	c.pushLocals()
	tp := c.tailPosition
	c.tailPosition = false
	bindn, err := compileBindings(c, binds, "loop")
	if err != nil {
		return err
	}
	c.pushRecurPoint(bindn)
	if body == nil || body == vm.EmptyList {
		c.emitWithArg(vm.OP_LOAD_CONST, c.constant(vm.NIL))
		c.incSP(1)
	} else {
		for b := body; b != nil; b = b.Next() {
			if b.Next() == nil {
				c.tailPosition = true
			}
			err := c.compileForm(b.First())
			if err != nil {
				return NewCompileError("compiling loop body").Wrap(err)
			}
			if b.Next() != nil {
				c.emit(vm.OP_POP)
				c.decSP(1)
			}
		}
	}
	c.popLocals()
	c.popRecurPoint()
	if bindn > 0 {
		c.emitWithArg(vm.OP_POP_N, bindn)
		c.decSP(bindn)
	}
	c.tailPosition = tp
	return nil
}

func letCompiler(c *Context, form vm.Value) error {
	bindings := form.(*vm.List).Next()
	if bindings == nil {
		return NewCompileError("let requires bindings")
	}
	binds, err := parseBindingsVector(bindings.First())
	if err != nil {
		return NewCompileError("let bindings should be a vector").Wrap(err)
	}
	body := bindings.Next()
	c.pushLocals()
	tc := c.tailPosition
	c.tailPosition = false
	bindn, err := compileBindings(c, binds, "let")
	if err != nil {
		return err
	}
	if body == nil || body == vm.EmptyList {
		c.emitWithArg(vm.OP_LOAD_CONST, c.constant(vm.NIL))
		c.incSP(1)
	} else {
		for b := body; b != nil; b = b.Next() {
			if tc && b.Next() == nil {
				c.tailPosition = true
			}
			err := c.compileForm(b.First())
			if err != nil {
				return NewCompileError("compiling let body").Wrap(err)
			}
			if b.Next() != nil {
				c.emit(vm.OP_POP)
				c.decSP(1)
			}
		}
	}
	c.popLocals()
	if bindn > 0 {
		c.emitWithArg(vm.OP_POP_N, bindn)
		c.decSP(bindn)
	}
	c.tailPosition = tc
	return nil
}

func quoteCompiler(c *Context, form vm.Value) error {
	nxt := form.(vm.Seq).Next()
	if nxt == nil {
		n := c.constant(vm.NIL)
		c.emitWithArg(vm.OP_LOAD_CONST, n)
		c.incSP(1)
		return nil
	}
	n := c.constant(nxt.First())
	c.emitWithArg(vm.OP_LOAD_CONST, n)
	c.incSP(1)
	return nil
}

func fnFormCompiler(c *Context, sourceForm vm.Value, args vm.ArrayVector, bodyf vm.Seq) error {
	fc, err := c.enterFn(args)
	if err != nil {
		return NewCompileError("compiling fn args").Wrap(err)
	}
	defer c.leaveFn(fc)

	// Realize body to slice
	var body []vm.Value
	for s := bodyf; s != nil; s = s.Next() {
		body = append(body, s.First())
	}
	l := len(body)
	if l == 0 {
		fc.emitWithArg(vm.OP_LOAD_CONST, fc.constant(vm.NIL))
		fc.incSP(1)
		fc.emit(vm.OP_RETURN)
		return nil
	}
	// Only the last form is in tail position
	fc.tailPosition = false
	for i := range body {
		if i == l-1 {
			fc.tailPosition = true
		}
		err := fc.compileForm(body[i])
		if err != nil {
			return compileErrorAt("compiling fn body", sourceForm).Wrap(err)
		}
		if i < l-1 {
			fc.emit(vm.OP_POP)
			fc.decSP(1)
		}
	}
	fc.emit(vm.OP_RETURN)
	return nil
}

// loadConstant pools v and emits the load of it.
func (c *Context) loadConstant(v vm.Value) {
	n := c.constant(v)
	c.emitWithArg(vm.OP_LOAD_CONST, n)
	c.incSP(1)
}

// isConstantLiteral reports whether a collection literal is a constant: every
// element is self-evaluating data (or such a collection, recursively) and the
// literal carries no metadata. Clojure compiles such a literal to one shared
// value; a symbol, a list (a call) or metadata makes it an expression that
// builds a fresh collection each time. The metadata rule follows Clojure,
// where ^{:t 1} [1 2] is not shared either.
func isConstantLiteral(o vm.Value) bool {
	switch o.Type() {
	case vm.IntType, vm.FloatType, vm.StringType, vm.NilType, vm.BooleanType, vm.KeywordType, vm.CharType,
		vm.BigIntType, vm.RatioType, vm.BigDecimalType, vm.UUIDType, vm.InstantType, vm.RegexType:
		return true
	case vm.ArrayVectorType, vm.PersistentVectorType, vm.MapType, vm.SetType:
		if im, ok := o.(vm.IMeta); ok {
			if m := im.Meta(); m != nil && m != vm.NIL {
				return false
			}
		}
		if elems, ok := orderedLiteralElems(o); ok {
			for _, e := range elems {
				if !isConstantLiteral(e) {
					return false
				}
			}
			return true
		}
		sq, ok := o.(vm.Sequable)
		if !ok {
			return false
		}
		for s := sq.Seq(); s != nil && s != vm.EmptyList; s = s.Next() {
			e := s.First()
			if k, v, isEntry := vm.MapEntryKV(e); isEntry {
				if !isConstantLiteral(k) || !isConstantLiteral(v) {
					return false
				}
				continue
			}
			if !isConstantLiteral(e) {
				return false
			}
		}
		return true
	}
	return false
}

// compileAggregateWithMeta runs emit, which must leave one value on the
// stack, and wraps it in a with-meta call when o carries reader metadata, so a
// data-read `^:flag [1 2]` evaluates to a vector carrying it, as the code
// reader's (with-meta ...) form does. lower_go.lg's boxed-with-meta is the AOT
// counterpart.
func (c *Context) compileAggregateWithMeta(o vm.Value, emit func() error) error {
	im, ok := o.(vm.IMeta)
	if !ok {
		return emit()
	}
	m := im.Meta()
	if m == vm.NIL || m == nil {
		return emit()
	}
	withMeta := c.constant(rt.CoreNS.Lookup("with-meta"))
	c.emitWithArg(vm.OP_LOAD_CONST, withMeta)
	c.incSP(1)
	if err := emit(); err != nil {
		return err
	}
	// The metadata map is a form too: `^{:a (+ 1 1)} [1]` carries {:a 2}.
	if err := c.compileForm(quoteTagHint(m)); err != nil {
		return NewCompileError("compiling collection metadata").Wrap(err)
	}
	c.emitWithArg(vm.OP_INVOKE, 2)
	c.decSP(2)
	return nil
}

// quoteTagHint keeps a bare type hint a symbol when data-read metadata is
// compiled as a form. The data reader stores `^long [1]` as {:tag long}, the
// symbol itself; readMeta's code path quotes it for the same reason.
func quoteTagHint(m vm.Value) vm.Value {
	pm, ok := m.(*vm.PersistentMap)
	if !ok {
		return m
	}
	tagKey := vm.Keyword("tag")
	sym, ok := pm.ValueAt(tagKey).(vm.Symbol)
	if !ok {
		return m
	}
	return pm.Assoc(tagKey, vm.NewList([]vm.Value{vm.Symbol("quote"), sym})).(vm.Value)
}

// orderedLiteralElems returns the elements of an ordered, non-seq collection
// form. It is the one place that decides which representations count: both
// vector types, matching vector?, and MapEntry, which is a vector in Clojure
// too. pkg/vm has no ordered marker to ask instead (Indexed and Sequable also
// cover strings, ranges and maps), so this is a type switch for now.
func orderedLiteralElems(form vm.Value) ([]vm.Value, bool) {
	switch v := form.(type) {
	case vm.ArrayVector:
		return []vm.Value(v), true
	case vm.PersistentVector:
		elems := make([]vm.Value, 0, v.RawCount())
		for s := v.Seq(); s != nil && s != vm.EmptyList; s = s.Next() {
			elems = append(elems, s.First())
		}
		return elems, true
	case vm.MapEntry:
		return []vm.Value{v.Key, v.Value}, true
	default:
		return nil, false
	}
}

// paramVector accepts a fn params vector in either vector representation. The
// code reader produces vm.ArrayVector; the data reader (read-string) promotes a
// vector that carries metadata, such as the arity `^long [^long n]`, to
// vm.PersistentVector — and data read back in must still compile, as it does in
// Clojure. Unlike compileForm's vector-literal arm, a params vector must not
// accept a bare vm.MapEntry — a fn signature that happens to be a map entry
// makes no sense — so binding forms stay stricter than literals here.
func paramVector(v vm.Value) (vm.ArrayVector, bool) {
	if _, isEntry := v.(vm.MapEntry); isEntry {
		return nil, false
	}
	elems, ok := orderedLiteralElems(v)
	if !ok {
		return nil, false
	}
	return vm.ArrayVector(elems), true
}

func fnCompiler(c *Context, form vm.Value) error {
	f := form.(*vm.List).Next()
	if f == nil {
		return NewCompileError("unexpected fn form")
	}

	if args, ok := paramVector(f.First()); ok {
		// we have (fn* [args] body)
		body := f.Next()
		if body == nil {
			body = vm.EmptyList
		}
		return fnFormCompiler(c, form, args, body)
	} else if _, ok := f.First().(vm.Seq); ok {
		// we have (fn* ([] ...))
		i := 0
		for b := f; b != nil; b = b.Next() {
			e := b.First().(vm.Seq)
			args, ok := paramVector(e.First())
			if !ok {
				return NewCompileError("unexpected fn form")
			}
			ebody := e.Next()
			if ebody == nil {
				ebody = vm.EmptyList
			}
			err := fnFormCompiler(c, form, args, ebody)
			if err != nil {
				return err
			}
			i++
		}
		c.emitWithArg(vm.OP_MAKE_MULTI_ARITY, i)
		c.decSP(i - 1)
	} else {
		return NewCompileError("unexpected fn form")
	}

	return nil
}

// listArgs extracts argument values from a list form's body.
func listArgs(form vm.Value) []vm.Value {
	nxt := form.(*vm.List).Next()
	if nxt == nil {
		return nil
	}
	if nl, ok := nxt.(*vm.List); ok {
		return nl.Unbox().([]vm.Value)
	}
	var args []vm.Value
	for s := nxt; s != nil; s = s.Next() {
		args = append(args, s.First())
	}
	return args
}

func ifCompiler(c *Context, form vm.Value) error {
	tc := c.tailPosition
	//c.tailPosition = tc

	args := listArgs(form)
	l := len(args)
	if l < 2 || l > 3 {
		return NewCompileError(fmt.Sprintf("if: wrong number of forms (%d), need 2 or 3", l))
	}
	c.tailPosition = false
	// elseJumpStart is the jump into the else arm, or -1 when the then arm is
	// known to run and nothing jumps there.
	elseJumpStart := -1
	if truthy, ok := literalTruth(args[0]); ok {
		// A scalar literal test, like cond's :else: which arm runs is known
		// now, so skip the test and its branch. The arm that never runs is
		// still compiled, so its compile errors surface as they would anyway.
		if !truthy {
			elseJumpStart = c.emitWithArgPlaceholder(vm.OP_JUMP)
		}
	} else {
		// compile condition
		err := c.compileForm(args[0])
		if err != nil {
			return NewCompileError("compiling if condition").Wrap(err)
		}
		elseJumpStart = c.emitWithArgPlaceholder(vm.OP_BRANCH_FALSE)
		c.decSP(1)
	}
	c.tailPosition = tc

	// compile then branch
	err := c.compileForm(args[1])
	c.decSP(1)

	if err != nil {
		return NewCompileError("compiling if then branch").Wrap(err)
	}
	finJumpStart := c.emitWithArgPlaceholder(vm.OP_JUMP)
	elseJumpEnd := c.currentAddress()
	if elseJumpStart >= 0 {
		c.updatePlaceholderArg(elseJumpStart, elseJumpEnd-elseJumpStart)
	}
	if l == 3 {
		err = c.compileForm(args[2])

		if err != nil {
			return NewCompileError("compiling if else branch").Wrap(err)
		}
	} else {
		c.emitWithArg(vm.OP_LOAD_CONST, c.constant(vm.NIL))
		c.incSP(1)
	}
	finJumpEnd := c.currentAddress()
	c.updatePlaceholderArg(finJumpStart, finJumpEnd-finJumpStart)
	return nil
}

// literalTruth reports whether an if test is a scalar literal and, when it is,
// whether it is truthy. Collection literals are left out: their elements may
// have effects.
func literalTruth(form vm.Value) (truthy bool, ok bool) {
	switch form.(type) {
	case vm.Keyword, vm.Int, vm.Float, vm.String, vm.Char, vm.Boolean, *vm.Nil:
		return vm.IsTruthy(form), true
	}
	return false, false
}

// tryDetectInNS detects top-level (in-ns 'foo) and updates the compiler namespace early.
// Use LookupOrRegisterNSNoLoad rather than rt.NS so we don't trigger the resolver to load 'foo from disk.
func tryDetectInNS(c *Context, arg vm.Value) {
	if arg.Type() != vm.ListType {
		return
	}
	lst := arg.(vm.Seq)
	first := lst.First()
	if first == nil || first.Type() != vm.SymbolType || vm.Symbol(first.(vm.Symbol)) != vm.Symbol("in-ns") {
		return
	}
	alist := lst.Next()
	if alist == nil {
		return
	}
	q := alist.First()
	if q == nil || q.Type() != vm.ListType {
		return
	}
	qq := q.(vm.Seq)
	if qq.First() != vm.Symbol("quote") {
		return
	}
	qqN := qq.Next()
	if qqN == nil {
		return
	}
	namev := qqN.First()
	if namev == nil || namev.Type() != vm.SymbolType {
		return
	}
	ns := rt.LookupOrRegisterNSNoLoad(string(namev.(vm.Symbol)))
	if ns == nil {
		return
	}
	if top := c.top(); top.nsBeforeInNS == nil {
		top.nsBeforeInNS = c.CurrentNS()
	}
	c.SetCurrentNS(ns)
}

// trySimulateAlias handles core/alias compile-time simulation.
func trySimulateAlias(c *Context, lst vm.Seq) error {
	asArgs := lst.Next()
	if asArgs == nil {
		return nil
	}
	qa := asArgs.First()
	asArgs = asArgs.Next()
	if asArgs == nil {
		return nil
	}
	qb := asArgs.First()
	if qa == nil || qb == nil || qa.Type() != vm.ListType || qb.Type() != vm.ListType {
		return nil
	}
	qqa := qa.(vm.Seq)
	qqb := qb.(vm.Seq)
	if qqa.First() != vm.Symbol("quote") || qqb.First() != vm.Symbol("quote") {
		return nil
	}
	qqaN := qqa.Next()
	qqbN := qqb.Next()
	if qqaN == nil || qqbN == nil {
		return nil
	}
	alias, okAlias := qqaN.First().(vm.Symbol)
	nsname, okNS := qqbN.First().(vm.Symbol)
	if !okAlias || !okNS {
		return nil
	}
	target, err := rt.RequireNS(string(nsname))
	if err != nil {
		return c.compileError(err.Error())
	}
	top := c.top()
	top.giveBack = append(top.giveBack, c.CurrentNS().LendAlias(alias, target))
	return nil
}

// trySimulateRefer handles core/refer compile-time simulation.
func trySimulateRefer(c *Context, lst vm.Seq) error {
	rArgs := lst.Next()
	if rArgs == nil {
		return nil
	}
	nsQ := rArgs.First()
	rArgs = rArgs.Next()
	aliasStr := ""
	all := true
	if rArgs != nil {
		if s, ok := rArgs.First().(vm.String); ok {
			aliasStr = string(s)
		}
		rArgs = rArgs.Next()
	}
	if rArgs != nil {
		if b, ok := rArgs.First().(vm.Boolean); ok {
			all = bool(b)
		}
	}
	if nsQ == nil || nsQ.Type() != vm.ListType {
		return nil
	}
	qq := nsQ.(vm.Seq)
	if qq.First() != vm.Symbol("quote") {
		return nil
	}
	qqN := qq.Next()
	if qqN == nil {
		return nil
	}
	nsname, ok := qqN.First().(vm.Symbol)
	if !ok {
		return nil
	}
	target, err := rt.RequireNS(string(nsname))
	if err != nil {
		return c.compileError(err.Error())
	}
	top := c.top()
	top.giveBack = append(top.giveBack, c.CurrentNS().LendRefer(target, aliasStr, all))
	return nil
}

// trySimulateImportVar handles core/import-var compile-time simulation.
func trySimulateImportVar(c *Context, lst vm.Seq) error {
	ivArgs := lst.Next()
	if ivArgs == nil {
		return nil
	}
	qn := ivArgs.First()
	ivArgs = ivArgs.Next()
	if ivArgs == nil {
		return nil
	}
	qfrom := ivArgs.First()
	ivArgs = ivArgs.Next()
	if ivArgs == nil {
		return nil
	}
	qto := ivArgs.First()

	if qn == nil || qfrom == nil || qto == nil {
		return nil
	}
	if qn.Type() != vm.ListType || qfrom.Type() != vm.ListType || qto.Type() != vm.ListType {
		return nil
	}
	qnn := qn.(vm.Seq)
	qff := qfrom.(vm.Seq)
	qtt := qto.(vm.Seq)
	if qnn.First() != vm.Symbol("quote") || qff.First() != vm.Symbol("quote") || qtt.First() != vm.Symbol("quote") {
		return nil
	}
	qnnN := qnn.Next()
	qffN := qff.Next()
	qttN := qtt.Next()
	if qnnN == nil || qffN == nil || qttN == nil {
		return nil
	}
	nsname, okNS := qnnN.First().(vm.Symbol)
	from, okFrom := qffN.First().(vm.Symbol)
	to, okTo := qttN.First().(vm.Symbol)
	if !okNS || !okFrom || !okTo {
		return nil
	}
	fromNs, err := rt.RequireNS(string(nsname))
	if err != nil {
		return c.compileError(err.Error())
	}
	c.CurrentNS().ImportVar(fromNs, from, to)
	return nil
}

// trySimulateUse handles (use 'ns) compile-time simulation.
func trySimulateUse(c *Context, lst vm.Seq) error {
	uArgs := lst.Next()
	for uArgs != nil {
		qa := uArgs.First()
		if qa == nil || qa.Type() != vm.ListType {
			uArgs = uArgs.Next()
			continue
		}
		qq := qa.(vm.Seq)
		if qq.First() != vm.Symbol("quote") {
			uArgs = uArgs.Next()
			continue
		}
		qqN := qq.Next()
		if qqN == nil {
			uArgs = uArgs.Next()
			continue
		}
		nsname, ok := qqN.First().(vm.Symbol)
		if !ok {
			uArgs = uArgs.Next()
			continue
		}
		target, err := rt.RequireNS(string(nsname))
		if err != nil {
			return c.compileError(err.Error())
		}
		top := c.top()
		top.giveBack = append(top.giveBack, c.CurrentNS().LendRefer(target, "", true))
		uArgs = uArgs.Next()
	}
	return nil
}

// trySimulateNsHelper delegates simulation to helper functions for namespace operations.
func trySimulateNsHelper(c *Context, arg vm.Value) error {
	if arg.Type() != vm.ListType {
		return nil
	}
	lst := arg.(vm.Seq)
	first := lst.First()
	if first == nil || first.Type() != vm.SymbolType {
		return nil
	}
	fname := vm.Symbol(first.(vm.Symbol))

	switch fname {
	case vm.Symbol("core/alias"):
		return trySimulateAlias(c, lst)
	case vm.Symbol("core/refer"):
		return trySimulateRefer(c, lst)
	case vm.Symbol("core/import-var"):
		return trySimulateImportVar(c, lst)
	case vm.Symbol("use"):
		return trySimulateUse(c, lst)
	}
	return nil
}

func doCompiler(c *Context, form vm.Value) error {
	args := listArgs(form)
	l := len(args)
	tc := c.tailPosition
	c.tailPosition = false
	if l == 0 {
		c.emitWithArg(vm.OP_LOAD_CONST, c.constant(vm.NIL))
		c.incSP(1)
		c.tailPosition = tc
		return nil
	}
	for i := range args {
		if i == 0 {
			tryDetectInNS(c, args[i])
		}
		// Simulate ns helpers at compile-time so later forms in the same do can resolve
		err := trySimulateNsHelper(c, args[i])
		if err != nil {
			return err
		}
		if tc && i == l-1 {
			c.tailPosition = true
		}
		err = c.compileForm(args[i])
		if err != nil {
			return NewCompileError("compiling do member").Wrap(err)
		}
		if i < l-1 {
			c.emit(vm.OP_POP)
			c.decSP(1)
		}
	}
	c.tailPosition = tc
	return nil
}

func assocMeta(meta vm.Value, key vm.Value, val vm.Value) vm.Value {
	if meta == nil || meta == vm.NIL {
		return vm.NewPersistentMap([]vm.Value{key, val})
	}
	if m, ok := meta.(*vm.PersistentMap); ok {
		return m.Assoc(key, val).(vm.Value)
	}
	if m, ok := meta.(vm.Map); ok {
		return m.Assoc(key, val).(vm.Value)
	}
	return vm.NewPersistentMap([]vm.Value{key, val})
}

func compactDefMeta(meta vm.Value) (vm.DefMetaPairs, bool) {
	persistent, ok := meta.(*vm.PersistentMap)
	if !ok {
		return nil, false
	}
	pairs := make(vm.DefMetaPairs, 0, persistent.RawCount()*2)
	for seq := persistent.Seq(); seq != nil && seq != vm.EmptyList; seq = seq.Next() {
		key, value, ok := vm.MapEntryKV(seq.First())
		if !ok {
			return nil, false
		}
		pairs = append(pairs, key, value)
	}
	return pairs, true
}

func defCompiler(c *Context, form vm.Value) error {
	tc := c.tailPosition
	c.tailPosition = false
	args := listArgs(form)
	l := len(args)
	if l < 1 || l > 3 {
		return NewCompileError(fmt.Sprintf("def: wrong number of forms (%d), need 1, 2 or 3", l))
	}
	var doc vm.Value = vm.NIL
	if l == 3 {
		if docString, ok := args[1].(vm.String); ok {
			doc = docString
			args = []vm.Value{args[0], args[2]}
			l = 2
		} else {
			return NewCompileError("def: 3-arg form requires a docstring (String) as second argument")
		}
	}
	var meta vm.Value = vm.NIL
	sym := args[0]
	var val vm.Value = vm.NIL
	if l == 2 {
		val = args[1]
	}
	if sym.Type() == vm.ListType {
		ss := sym.(vm.Seq)
		if ss.First() != vm.Symbol("with-meta") {
			return NewCompileError(fmt.Sprintf("def: first argument must be a symbol, got (%v)", sym))
		}
		ss = ss.Next()
		sym = ss.First()
		meta = ss.Next().First()
	}
	if sym.Type() != vm.SymbolType {
		return NewCompileError(fmt.Sprintf("def: first argument must be a symbol, got (%v)", sym))
	}
	if doc != vm.NIL {
		meta = assocMeta(meta, vm.Keyword("doc"), doc)
	}
	// :file/:line/:column, mirroring Clojure's def-time metadata — sourced
	// from the ORIGINAL (pre-expansion) form, since macroexpansion propagates
	// FormSource onto the expanded form it compiles from (see
	// expandMacro/lang.go's macroexpand-1 native). A raw `(def x v)` typed
	// directly carries its own FormSource the same way. Forms without a
	// recorded source (e.g. synthesized by other macros) simply add no info.
	if info := vm.FormSource.Get(form); info != nil {
		meta = assocMeta(meta, vm.Keyword("line"), vm.MakeInt(info.Line+1))
		meta = assocMeta(meta, vm.Keyword("column"), vm.MakeInt(info.Column+1))
		meta = assocMeta(meta, vm.Keyword("file"), vm.String(info.File))
	}
	// :name, as Clojure's def attaches it (spec 4.4). A vm.Symbol constant
	// serializes fine into an AOT bundle (see pkg/bytecode/encoder.go), so it
	// is baked here like :file/:line/:column. :ns is NOT added here: it would
	// need a *vm.Namespace bundle constant, which the encoder has no case
	// for, so it is attached at runtime instead — see rt.ApplyVarMeta, which
	// derives it from the Var's own NSRef() and therefore covers both the
	// immediate apply below and the bytecode-replayed apply-def-meta! call
	// (fresh process decoding a .lgb bundle).
	meta = assocMeta(meta, vm.Keyword("name"), sym)
	c.defName = sym.String()
	varr := c.CurrentNS().LookupOrAdd(sym.(vm.Symbol))
	if meta != vm.NIL {
		// Apply immediately: source-loaded/eval'd code compiles and runs this
		// chunk in the same process on the same Var object, so this alone is
		// enough there. It is NOT enough for an AOT bundle (lgbgen compiles
		// core.lg in one process; the shipped binary decodes the resulting
		// .lgb in another, against a brand-new stub Var — see DefStub) — the
		// OP_INVOKE of apply-def-meta! emitted below reproduces this call
		// when the chunk's bytecode actually runs there, mirroring how
		// set-macro! already survives the same round-trip for :macro.
		rt.ApplyVarMeta(varr.(*vm.Var), meta)
	}
	c.emitWithArg(vm.OP_LOAD_CONST, c.constant(varr))
	c.incSP(1)
	if meta != vm.NIL {
		c.emitWithArg(vm.OP_LOAD_CONST, c.constant(rt.CoreNS.Lookup("apply-def-meta!")))
		c.incSP(1)
		c.emitWithArg(vm.OP_LOAD_CONST, c.constant(varr))
		c.incSP(1)
		metaConstant := meta
		if compact, ok := compactDefMeta(meta); ok {
			metaConstant = compact
		}
		c.emitWithArg(vm.OP_LOAD_CONST, c.constant(metaConstant))
		c.incSP(1)
		c.emitWithArg(vm.OP_INVOKE, 2)
		c.decSP(2)
		c.emit(vm.OP_POP)
		c.decSP(1)
	}
	if l == 1 {
		// No-init form (def x): intern the var but leave its root binding
		// UNAFFECTED, matching Clojure ("If init is not supplied, the root
		// binding of the var is unaffected"). This is a forward declaration /
		// promise — never a write — so it must not clobber an existing root
		// or a value a later (def x v) will provide. The var itself is the
		// expression result, already on the stack from OP_LOAD_CONST above.
		c.tailPosition = tc
		c.defName = ""
		return nil
	}
	rewritten, irErr := c.maybeIRCompileDefFnArg(sym.(vm.Symbol), val)
	if irErr != nil {
		return compileErrorAt("ir-compile-strict def value", form).Wrap(irErr)
	}
	if rewritten != nil {
		val = rewritten
	}
	err := c.compileForm(val)
	if err != nil {
		return compileErrorAt("compiling def value", form).Wrap(err)
	}
	c.emit(vm.OP_SET_VAR)
	c.decSP(1)
	c.tailPosition = tc
	c.defName = ""
	return nil
}

// maybeIRCompileDefFnArg is the runtime seam for name*-wrapped fn defs:
// when *ir-compile* is on and a TOP-LEVEL
// `(def NAME (name* ... (fn [args] ...) ...))` is being compiled, route the
// anonymous inner fn form through the Lisp IR pipeline
// (ir.passes.pipeline/compile-def-fn-value) and substitute the compiled Fn
// value as an embedded constant — the same def-value shape the defn macro
// produces via chunk->fn. The defn macro can't cover these: `def` is a
// special form, so grammar-style rule defs never reach the macro layer and
// their bodies otherwise always compile via the plain bytecode compiler.
// Returns the rewritten value form, or nil to compile the original. A
// matched-but-unlowerable form falls back silently to bytecode unless
// *ir-compile-strict* (#580) is on, in which case it returns an error so the
// bytecode-path census can see the miss — mirroring the defn macro's hybrid
// path (core.lg).
func (c *Context) maybeIRCompileDefFnArg(name vm.Symbol, val vm.Value) (vm.Value, error) {
	// Top-level defs only: an inner fn compiled through the pipeline cannot
	// capture enclosing locals.
	if len(c.locals) != 0 {
		return nil, nil
	}
	icv, ok := c.CurrentNS().Lookup(vm.Symbol("clojure.core/*ir-compile*")).(*vm.Var)
	if !ok || !vm.IsTruthy(icv.Deref()) {
		return nil, nil
	}
	// Under *ir-compile-strict* (#580) a matched-but-unlowerable form must NOT
	// fall back to bytecode silently — that is exactly the class of hole the
	// bytecode-path census exists to surface. The "not a name*-fn-def" checks
	// below stay silent (the seam simply doesn't apply); only a shape that
	// SHOULD lower but can't becomes an error when strict is on.
	strict := false
	if scv, ok := c.CurrentNS().Lookup(vm.Symbol("clojure.core/*ir-compile-strict*")).(*vm.Var); ok {
		strict = vm.IsTruthy(scv.Deref())
	}
	lst, ok := val.(*vm.List)
	if !ok {
		return nil, nil
	}
	headSym, ok := lst.First().(vm.Symbol)
	if !ok {
		return nil, nil
	}
	_, headName, hasNS := headSym.NamespacedRaw()
	if !hasNS {
		headName = headSym
	}
	if headName != vm.Symbol("name*") {
		return nil, nil
	}
	elems, ok := lst.Unbox().([]vm.Value)
	if !ok {
		return nil, nil
	}
	fnIdx := -1
	for i := 1; i < len(elems); i++ {
		el, isList := elems[i].(*vm.List)
		if !isList {
			continue
		}
		h, isSym := el.First().(vm.Symbol)
		if !isSym || (h != "fn" && h != "fn*") {
			continue
		}
		if fnIdx != -1 {
			return nil, nil // more than one fn argument: ambiguous, leave alone
		}
		fnIdx = i
	}
	if fnIdx == -1 {
		return nil, nil
	}
	// Named fn forms have a lexical self-binding: `(fn self [...] (self ...))`.
	// The defn-shaped IR helper cannot preserve that binding (renaming it to the
	// outer def would turn lexical recursion into mutable Var lookup), so named
	// forms are deliberately outside this seam and stay on the ordinary compiler
	// even under strict mode.
	fnForm := elems[fnIdx].(*vm.List)
	if fnTail := fnForm.Next(); fnTail != nil {
		if _, named := fnTail.First().(vm.Symbol); named {
			return nil, nil
		}
	}
	// From here the form IS a name*-wrapped single-fn def that should lower;
	// a failure is a real IR-compile miss, so honor strict.
	hv, ok := c.CurrentNS().Lookup(vm.Symbol("ir.passes.pipeline/compile-def-fn-value")).(*vm.Var)
	if !ok {
		if strict {
			return nil, fmt.Errorf("ir-compile-strict: ir.passes.pipeline/compile-def-fn-value unavailable for (def %v (name* …))", name)
		}
		return nil, nil
	}
	hfn, ok := hv.Deref().(vm.Fn)
	if !ok {
		if strict {
			return nil, fmt.Errorf("ir-compile-strict: compile-def-fn-value is not callable")
		}
		return nil, nil
	}
	compiled, err := hfn.Invoke([]vm.Value{elems[fnIdx], c.CurrentNS(), name})
	if err != nil {
		if strict {
			return nil, fmt.Errorf("ir-compile-strict: IR compile of (def %v (name* (fn …))) failed: %w", name, err)
		}
		return nil, nil
	}
	if compiled == vm.NIL {
		if strict {
			return nil, fmt.Errorf("ir-compile-strict: IR compile of (def %v (name* (fn …))) produced nil", name)
		}
		return nil, nil
	}
	newElems := make([]vm.Value, len(elems))
	copy(newElems, elems)
	newElems[fnIdx] = compiled
	rewritten, berr := vm.ListType.Box(newElems)
	if berr != nil {
		if strict {
			return nil, fmt.Errorf("ir-compile-strict: reboxing (def %v …) failed: %w", name, berr)
		}
		return nil, nil
	}
	if info := vm.FormSource.Get(val); info != nil {
		vm.FormSource.Set(rewritten, *info)
	}
	return rewritten, nil
}

func setBangCompiler(c *Context, form vm.Value) error {
	tc := c.tailPosition
	c.tailPosition = false
	args := listArgs(form)
	l := len(args)
	if l != 2 {
		return NewCompileError(fmt.Sprintf("set!: wrong number of forms (%d), need 2", l))
	}
	sym := args[0]
	val := args[1]
	if sym.Type() != vm.SymbolType {
		return NewCompileError(fmt.Sprintf("set!: first argument must be a symbol, got (%v)", sym))
	}
	varr := c.constant(c.CurrentNS().Lookup(sym.(vm.Symbol)))
	c.emitWithArg(vm.OP_LOAD_CONST, varr)
	c.incSP(1)
	err := c.compileForm(val)
	if err != nil {
		return NewCompileError("compiling set! value").Wrap(err)
	}
	c.emit(vm.OP_SET_VAR)
	c.decSP(1)
	c.tailPosition = tc
	return nil
}

func varCompiler(c *Context, form vm.Value) error {
	arg, _ := stripBindingMeta(form.(*vm.List).Next().First())
	sym, ok := arg.(vm.Symbol)
	if !ok {
		return c.compileError(fmt.Sprintf("var: argument must be a symbol, got %v", arg))
	}
	// Try compile-time resolution only. The var form ignores privacy —
	// #'other-ns/private resolves; only bare symbol references enforce it.
	v := c.CurrentNS().LookupIncludingPrivate(sym)
	if v == vm.NIL {
		return c.compileError(fmt.Sprintf("Can't resolve %s in this context", sym))
	}
	varr := c.constant(v)
	c.emitWithArg(vm.OP_LOAD_CONST, varr)
	c.incSP(1)
	return nil
}
