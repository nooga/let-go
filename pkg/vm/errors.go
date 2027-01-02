/*
 * Copyright (c) 2021 Marcin Gasperowicz <xnooga@gmail.com>
 * SPDX-License-Identifier: MIT
 */

package vm

import (
	"fmt"
	"os"
	"reflect"
	"runtime/debug"

	"github.com/nooga/let-go/pkg/errors"
)

// TypeError is a LETGO type error which mostly happens when there is a type mismatch between
// either LETGO values or LETGO values and Go values.
// These errors print as:
//
//	TypeError: (encountered type name) ... message ... (expected type name)
type TypeError struct {
	message  string
	value    any
	expected ValueType
	cause    error
}

// NewTypeError creates a new type error. This error will print the
// problematic value's (either interface{} or Value) type name, a message, and expected type name.
func NewTypeError(value any, message string, expected ValueType) *TypeError {
	return &TypeError{
		message:  message,
		expected: expected,
		value:    value,
	}
}

// Error implements error
func (te *TypeError) Error() string {
	var s string

	ex := ""
	if te.expected != nil {
		ex = " " + te.expected.Name()
	}

	switch te.value.(type) {
	case Value:
		s = fmt.Sprintf("TypeError: %s %s %s", te.value.(Value).Type().Name(), te.message, ex)
	default:
		s = fmt.Sprintf("TypeError: %s %s %s", reflect.TypeOf(te.value).Name(), te.message, ex)
	}
	return errors.AddCause(te, s)
}

func (te *TypeError) Wrap(e error) errors.Error {
	te.cause = e
	return te
}

func (te *TypeError) GetCause() error {
	return te.cause
}

type ExecutionError struct {
	message string
	source  *SourceInfo
	cause   error
}

func NewExecutionError(m string) *ExecutionError {
	return &ExecutionError{message: m}
}

func (ve *ExecutionError) Error() string {
	return errors.AddCause(ve, fmt.Sprintf("ExecutionError: %s", ve.message))
}

func (ve *ExecutionError) WithSource(info *SourceInfo) *ExecutionError {
	ve.source = info
	return ve
}

func (ve *ExecutionError) Wrap(e error) errors.Error {
	ve.cause = e
	return ve
}

func (ve *ExecutionError) GetCause() error {
	return ve.cause
}

// ThrownError wraps a Value that was explicitly thrown.
// It propagates through the normal error return path.
type ThrownError struct {
	Value Value // the thrown value (ExInfo or any Value)
}

func NewThrownError(v Value) *ThrownError {
	return &ThrownError{Value: v}
}

func (e *ThrownError) Error() string {
	if ei, ok := e.Value.(*ExInfo); ok {
		return ei.message
	}
	return e.Value.String()
}

// errorToValue extracts the catchable Value from an error.
// For ThrownError, returns the thrown Value.
// For any other error, wraps the error message as an ExInfo with a :trace key
// containing the let-go call stack.
func errorToValue(err error) Value {
	// Walk the chain to find a ThrownError
	current := err
	for current != nil {
		if te, ok := current.(*ThrownError); ok {
			return te.Value
		}
		if ee, ok := current.(*ExecutionError); ok {
			current = ee.cause
		} else {
			break
		}
	}
	// Not a ThrownError — build a stack trace from the ExecutionError chain
	msg := innermostMessage(err)
	data := EmptyPersistentMap

	// Collect call stack frames
	var traceEntries []Value
	current = err
	for current != nil {
		if ee, ok := current.(*ExecutionError); ok {
			fnName := ""
			if len(ee.message) > 8 && ee.message[:8] == "calling " {
				fnName = ee.message[8:]
			}
			if fnName != "" {
				loc := "<unknown>"
				if ee.source != nil {
					loc = ee.source.String()
				}
				traceEntries = append(traceEntries, String(fnName+" ("+loc+")"))
			}
			current = ee.cause
		} else {
			current = nil
		}
	}
	if len(traceEntries) > 0 {
		traceList, _ := ListType.Box(traceEntries)
		data = data.Assoc(Keyword("trace"), traceList).(*PersistentMap)
	}

	// Runtime errors are java.lang.Exception, not ExceptionInfo: typed
	// catch dispatch and instance? must distinguish them from ex-info
	// values. The :trace data is kept so ex-data still exposes the stack.
	return &ExInfo{message: msg, data: data, class: ClassException}
}

// ErrorToValue is the exported entry point used by gogen_ir-lowered Go code to
// convert a Go error returned by an invoked try body/handler into the catchable
// Value that a (catch e ...) handler binds. Mirrors the bytecode VM's handler
// path (vm.go handleError), so AOT-lowered try/catch sees the same caught value.
func ErrorToValue(err error) Value { return errorToValue(err) }

// thrownPanic is used to propagate errors through native Go code (map, filter, sort).
// It's caught by RecoverPanic at VM and top-level host boundaries.
type thrownPanic struct {
	err error
}

// Error makes an unrecovered thrownPanic print its cause instead of a pointer.
func (p *thrownPanic) Error() string { return p.err.Error() }

// GoPanicError wraps an unexpected Go panic (one that is NOT a let-go thrown
// error) together with the Go stack captured at the recover site. Native-fn
// crashes — e.g. a `syscall/js: Value.Int on undefined` under WASM, or a nil
// dereference in a Go builtin — have no let-go source location, so without this
// the only traceback was an unhelpful `at <fn> (<unknown>)`. The captured Go
// stack pins the actual crash site (the .go file:line) and FormatError surfaces
// the let-go-relevant frames.
type GoPanicError struct {
	value any
	stack []byte
}

func (e *GoPanicError) Error() string { return fmt.Sprintf("%v", e.value) }

// GoStack returns the raw Go stack trace captured when the panic was recovered.
func (e *GoPanicError) GoStack() string { return string(e.stack) }

// RecoverPanic catches a thrownPanic and converts it back to an error return.
// It also catches arbitrary Go panics and converts them to ExecutionErrors so that
// they produce let-go errors instead of crashing with Go stack traces.
// Call directly as a deferred function: defer RecoverPanic(&err).
func RecoverPanic(errp *error) {
	if r := recover(); r != nil {
		if tp, ok := r.(*thrownPanic); ok {
			*errp = tp.err
		} else {
			// Convert arbitrary Go panics to let-go errors, capturing the Go
			// stack so the crash site is reportable instead of lost behind a
			// `%v`-wrapped error. FormatError prints the let-go-relevant
			// frames; LG_PANIC_STACK=1 additionally dumps the full stack to
			// stderr at the recover site.
			stack := debug.Stack()
			if os.Getenv("LG_PANIC_STACK") != "" {
				fmt.Fprintf(os.Stderr, "[panic-recover] %v\n%s\n", r, stack)
			}
			*errp = &GoPanicError{value: r, stack: stack}
		}
	}
}

// SafeString renders a value across the same panic-to-error boundary used by
// VM invocation. Printing can realize lazy values, so top-level callers must
// not call Value.String directly.
func SafeString(value Value) (result string, err error) {
	defer RecoverPanic(&err)
	return value.String(), nil
}

// innermostMessage extracts the deepest error message from a chain.
func innermostMessage(err error) string {
	for {
		if ee, ok := err.(*ExecutionError); ok && ee.cause != nil {
			err = ee.cause
		} else {
			return err.Error()
		}
	}
}

// unwrapThrown finds a ThrownError anywhere in the error chain.
func unwrapThrown(err error) (*ThrownError, bool) {
	for err != nil {
		if te, ok := err.(*ThrownError); ok {
			return te, true
		}
		// Unwrap through our error types
		switch e := err.(type) {
		case *ExecutionError:
			err = e.cause
		default:
			return nil, false
		}
	}
	return nil, false
}
