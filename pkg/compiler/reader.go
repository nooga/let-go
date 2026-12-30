/*
 * Copyright (c) 2021-2026 Marcin Gasperowicz <xnooga@gmail.com>
 * SPDX-License-Identifier: MIT
 */

package compiler

import (
	"bufio"
	"fmt"
	"io"
	"math"
	"math/big"
	"os"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/nooga/let-go/pkg/errors"
	"github.com/nooga/let-go/pkg/rt"

	"github.com/nooga/let-go/pkg/vm"
)

type TokenKind int

const (
	TokenString TokenKind = iota
	TokenNumber
	TokenKeyword
	TokenSymbol
	TokenChar
	TokenSpecial
	TokenComment
	TokenPunctuation
)

type Token struct {
	Start int
	End   int
	Kind  TokenKind
}

type LispReader struct {
	inputName          string
	pos                int
	line               int
	column             int
	lastCol            int
	lastRune           rune
	shebangChecked     bool
	maxPercent         int
	inShortFn          bool
	r                  *bufio.Reader
	taggedReaders      *TaggedReaderRegistry
	dataReaderResolver taggedDataReaderResolver
	execContext        *vm.ExecContext // resolves *ns*; nil is the root

	Tokens     []Token
	tokenizing bool
	splicing   bool
	// data selects Clojure data-reading semantics (clojure.edn/read-string):
	// metadata attaches to the following value instead of becoming a
	// (with-meta ...) call, set literals read as sets instead of (hash-set
	// ...) calls, and a discarded or unmatched form inside a map splices
	// nothing rather than dropping the preceding key. Code reading keeps the
	// call forms the compiler consumes.
	data bool
}

// NewLispDataReader reads data with Clojure reader semantics; see the data
// field. Nothing read this way is evaluated.
func NewLispDataReader(r io.Reader, inputName string) *LispReader {
	return &LispReader{inputName: inputName, r: bufio.NewReader(r), data: true}
}

func NewLispReader(r io.Reader, inputName string) *LispReader {
	return &LispReader{
		inputName:          inputName,
		r:                  bufio.NewReader(r),
		dataReaderResolver: rootDataReaderResolver,
	}
}

// NewLispReaderWithTaggedReaders returns a reader that dispatches custom tagged
// literals through registry. Built-in #uuid, #inst, and #go literals remain available.
func NewLispReaderWithTaggedReaders(r io.Reader, inputName string, registry *TaggedReaderRegistry) *LispReader {
	return newLispReaderWithResolvers(r, inputName, registry, rootDataReaderResolver)
}

func newLispReaderWithResolvers(r io.Reader, inputName string, registry *TaggedReaderRegistry, resolver taggedDataReaderResolver) *LispReader {
	reader := NewLispReader(r, inputName)
	reader.taggedReaders = registry
	reader.dataReaderResolver = resolver
	return reader
}

func newDataReaderWithResolvers(r io.Reader, inputName string, registry *TaggedReaderRegistry, resolver taggedDataReaderResolver) *LispReader {
	reader := newLispReaderWithResolvers(r, inputName, registry, resolver)
	reader.data = true
	return reader
}

func NewLispReaderTokenizing(r io.Reader, inputName string) *LispReader {
	return &LispReader{
		inputName:          inputName,
		r:                  bufio.NewReader(r),
		dataReaderResolver: rootDataReaderResolver,
		Tokens:             []Token{},
		tokenizing:         true,
	}
}

func (r *LispReader) openToken() {
	if !r.tokenizing {
		return
	}
	if len(r.Tokens) > 0 && r.Tokens[len(r.Tokens)-1].End == -1 {
		r.Tokens[len(r.Tokens)-1].Start = r.pos - 1
		return
	}
	r.Tokens = append(r.Tokens, Token{Start: r.pos - 1, End: -1})
}

func (r *LispReader) discardToken() {
	if !r.tokenizing {
		return
	}
	r.Tokens = r.Tokens[:len(r.Tokens)-1]
}

func (r *LispReader) closeToken(kind TokenKind) {
	if !r.tokenizing {
		return
	}
	if r.Tokens[len(r.Tokens)-1].End != -1 {
		return
	}
	r.Tokens[len(r.Tokens)-1].End = r.pos
	r.Tokens[len(r.Tokens)-1].Kind = kind
}

func (r *LispReader) addToken(kind TokenKind) {
	if !r.tokenizing {
		return
	}
	r.openToken()
	r.closeToken(kind)
}

func (r *LispReader) next() (rune, error) {
	c, _, err := r.r.ReadRune()
	if err == nil {
		if c == '\n' {
			r.line++
			r.lastCol = r.column
			r.column = 0
		} else {
			r.column++
		}
		r.pos++
		r.lastRune = c
	}
	return c, err
}

func (r *LispReader) unread() error {
	err := r.r.UnreadRune()
	if err == nil {
		r.pos--
		if r.lastRune == '\n' {
			r.line--
			r.column = r.lastCol
		} else {
			r.column--
		}
	}
	return err
}

// skipShebang consumes a `#!` first line, which lets an .lg file run as an
// executable script (`#!/usr/bin/env lg`). Only the very start of the input
// qualifies; anywhere else `#!` stays an invalid hash macro, and the data
// reader keeps Clojure's behavior. It peeks before any rune is read: a Peek
// between ReadRune and UnreadRune would invalidate that UnreadRune, but here
// no rune has been read yet, and nothing is consumed unless the line is a
// shebang.
func (r *LispReader) skipShebang() error {
	if r.data || r.pos != 0 {
		return nil
	}
	if b, _ := r.r.Peek(2); len(b) < 2 || b[0] != '#' || b[1] != '!' {
		return nil
	}
	for {
		c, err := r.next()
		if err == io.EOF {
			// Like a `;` comment, the line may end the input.
			return nil
		}
		if err != nil {
			return NewReaderError(r, "unexpected error").Wrap(err)
		}
		if c == '\n' || c == '\r' {
			return nil
		}
	}
}

func (r *LispReader) eatWhitespace() (rune, error) {
	if !r.shebangChecked {
		r.shebangChecked = true
		if err := r.skipShebang(); err != nil {
			return -1, err
		}
	}
	ch, err := r.next()
	if err != nil {
		return -1, NewReaderError(r, "unexpected error").Wrap(err)
	}
	for isWhitespace(ch) {
		ch, err = r.next()
		if err != nil {
			return -1, NewReaderError(r, "unexpected error").Wrap(err)
		}
	}
	return ch, err
}

func appendNonVoid(r *LispReader, vs []vm.Value, v vm.Value) []vm.Value {
	if v.Type() == vm.VoidType {
		r.splicing = false
		return vs
	}
	if r.splicing {
		r.splicing = false
		var seq vm.Seq
		if s, ok := v.(vm.Sequable); ok {
			seq = s.Seq()
		} else if s, ok := v.(vm.Seq); ok {
			seq = s
		} else {
			return vs
		}
		for seq != nil && seq != vm.EmptyList {
			vs = append(vs, seq.First())
			seq = seq.Next()
		}
		return vs
	}
	return append(vs, v)
}

// Read reads a single form. No-value reader macros (line comments, #_ discard,
// reader conditionals with no matching branch) return the VOID sentinel — this
// is load-bearing: collection readers (readList/readVector/readMap/readSet)
// call Read in element/value position and rely on seeing VOID to drop an
// orphaned map key or splice nothing (e.g. {:a #_ 1 :b 2} => {:b 2}). Callers
// that want a real form with leading no-value forms skipped use ReadSkipNoValue.
func (r *LispReader) Read() (vm.Value, error) {
	ch, err := r.eatWhitespace()
	if err != nil {
		return vm.NIL, NewReaderError(r, "unexpected error").Wrap(err)
	}
	r.openToken()
	if isDigit(ch) {
		return readNumber(r, ch)
	}
	macro, ok := macros[ch]
	if ok {
		r.closeToken(TokenPunctuation)
		return macro(r, ch)
	}
	if ch == '+' || ch == '-' {
		ch2, err := r.next()
		if err == io.EOF {
			// A sign at end of input is the complete symbol + or -.
			return interpretToken(r, vm.Symbol(string(ch)))
		}
		if err != nil {
			return vm.NIL, NewReaderError(r, "unexpected error").Wrap(err)
		}
		if isDigit(ch2) {
			if err = r.unread(); err != nil {
				return vm.NIL, NewReaderError(r, "unexpected error").Wrap(err)
			}
			return readNumber(r, ch)
		}
		if err = r.unread(); err != nil {
			return vm.NIL, NewReaderError(r, "unexpected error").Wrap(err)
		}
	}
	token, err := readToken(r, ch)
	if err != nil {
		return vm.NIL, NewReaderError(r, "unexpected error").Wrap(err)
	}
	return interpretToken(r, token)
}

// ReadSkipNoValue reads a single form, skipping leading no-value forms (line
// comments, #_ discard, non-matching reader conditionals) so the result is a
// real form. It surfaces EOF when the input holds no form at all. This is the
// single-form entry point used by read-string; unlike Read it never returns
// VOID. Each no-value macro consumes input, so the loop always makes progress.
func (r *LispReader) ReadSkipNoValue() (vm.Value, error) {
	for {
		form, err := r.Read()
		if err != nil {
			return vm.NIL, err
		}
		if form.Type() == vm.VoidType {
			continue
		}
		return form, nil
	}
}

func hasInvalidKeywordColonPart(s string, allowLeading bool) bool {
	if allowLeading && strings.HasPrefix(s, ":") {
		s = strings.TrimPrefix(s, ":")
	}
	if s == "" || strings.HasPrefix(s, ":") || strings.HasSuffix(s, ":") {
		return true
	}
	return strings.Contains(s, "::")
}

func hasInvalidKeywordColon(s string) bool {
	if s == "/" {
		return false
	}
	parts := strings.SplitN(s, "/", 2)
	if len(parts) == 1 {
		return hasInvalidKeywordColonPart(parts[0], false)
	}
	return hasInvalidKeywordColonPart(parts[0], false) ||
		hasInvalidKeywordColonPart(parts[1], true)
}

func interpretToken(r *LispReader, t vm.Value) (vm.Value, error) {
	s, ok := t.(vm.Symbol)
	if !ok {
		return vm.NIL, NewReaderError(r, fmt.Sprintf("%v is not a symbol", t))
	}
	ss := string(s)
	if ss[0] == ':' {
		nom := ss[1:]
		if nom == "" {
			return vm.NIL, NewReaderError(r, fmt.Sprintf("invalid token: %s", ss))
		}
		if nom[0] == ':' {
			// Auto-resolved keyword (::foo or ::alias/foo)
			onom := nom[1:]
			if strings.Contains(onom, "/") {
				// ::alias/name — resolve alias to full namespace name
				parts := strings.SplitN(onom, "/", 2)
				alias := parts[0]
				name := parts[1]
				if alias == "" || name == "" || strings.Contains(name, "/") ||
					hasInvalidKeywordColonPart(alias, false) || hasInvalidKeywordColonPart(name, true) {
					return vm.NIL, NewReaderError(r, fmt.Sprintf("invalid token: %s", ss))
				}
				// Look up alias in current namespace
				cns := r.execContext.Deref(rt.CurrentNS).(*vm.Namespace)
				resolved := cns.ResolveAlias(vm.Symbol(alias))
				if resolved == nil {
					return vm.NIL, NewReaderError(r, fmt.Sprintf("invalid token: %s, namespace alias %s not found", ss, alias))
				}
				nom = resolved.Name() + "/" + name
			} else {
				// ::foo — resolve to current namespace
				if hasInvalidKeywordColon(onom) {
					return vm.NIL, NewReaderError(r, fmt.Sprintf("invalid token: %s", ss))
				}
				nom = r.execContext.Deref(rt.CurrentNS).(*vm.Namespace).Name() + "/" + onom
			}
		}
		if hasInvalidKeywordColon(nom) {
			return vm.NIL, NewReaderError(r, fmt.Sprintf("invalid token: %s", ss))
		}
		r.closeToken(TokenKeyword)
		return vm.Keyword(nom), nil
	}
	if ss == "nil" {
		r.closeToken(TokenSpecial)
		return vm.NIL, nil
	}
	if ss == "true" {
		r.closeToken(TokenSpecial)
		return vm.TRUE, nil
	}
	if ss == "false" {
		r.closeToken(TokenSpecial)
		return vm.FALSE, nil
	}
	if r.inShortFn && ss[0] == '%' {
		var n int
		var err error
		if ss == "%" {
			n = 1
		} else {
			n, err = strconv.Atoi(ss[1:])
		}
		if err == nil && n >= 0 && n > r.maxPercent {
			r.maxPercent = n
		}
		if ss == "%" {
			return vm.Symbol("%1"), nil
		}
	}
	if _, ok := specialForms[t.(vm.Symbol)]; ok {
		r.closeToken(TokenSpecial)
	} else {
		r.closeToken(TokenSymbol)
	}
	return t, nil
}

func readToken(r *LispReader, ru rune) (vm.Value, error) {
	s := strings.Builder{}
	s.WriteRune(ru)
	for {
		ch, err := r.next()
		if err != nil {
			if err == io.EOF {
				return vm.Symbol(s.String()), nil
			}
			return vm.NIL, NewReaderError(r, "unexpected error").Wrap(err)
		}
		if isWhitespace(ch) || isTerminatingMacro(ch) {
			if err = r.unread(); err != nil {
				return vm.NIL, NewReaderError(r, "unexpected error").Wrap(err)
			}
			return vm.Symbol(s.String()), nil
		}
		s.WriteRune(ch)
	}
}

func readString(r *LispReader, _ rune) (vm.Value, error) {
	r.discardToken()
	r.openToken()
	s := strings.Builder{}
	for {
		ch, err := r.next()
		if err != nil {
			return vm.NIL, NewReaderError(r, "unexpected error").Wrap(err)
		}
		if ch == '\\' {
			ch, err := r.next()
			if err != nil {
				return vm.NIL, NewReaderError(r, "unexpected error").Wrap(err)
			}
			switch ch {
			case 't':
				s.WriteRune('\t')
				continue
			case 'r':
				s.WriteRune('\r')
				continue
			case 'n':
				s.WriteRune('\n')
				continue
			case 'b':
				s.WriteRune('\b')
				continue
			case 'f':
				s.WriteRune('\f')
				continue
			case '\\', '"':
				s.WriteRune(ch)
				continue
			case 'u':
				hexi, err := readHexEscape(r)
				if err != nil {
					return vm.NIL, err
				}
				// Java/Clojure source represents non-BMP chars as a UTF-16
				// surrogate pair. Combine high+low surrogate into one rune.
				if hexi >= 0xD800 && hexi <= 0xDBFF {
					ch2, err := r.next()
					if err != nil || ch2 != '\\' {
						return vm.NIL, NewReaderError(r, fmt.Sprintf("unpaired high surrogate \\u%04X", hexi))
					}
					ch3, err := r.next()
					if err != nil || ch3 != 'u' {
						return vm.NIL, NewReaderError(r, fmt.Sprintf("unpaired high surrogate \\u%04X", hexi))
					}
					low, err := readHexEscape(r)
					if err != nil {
						return vm.NIL, err
					}
					if low < 0xDC00 || low > 0xDFFF {
						return vm.NIL, NewReaderError(r, fmt.Sprintf("invalid low surrogate \\u%04X", low))
					}
					hexi = 0x10000 + ((hexi - 0xD800) << 10) + (low - 0xDC00)
				} else if hexi >= 0xDC00 && hexi <= 0xDFFF {
					return vm.NIL, NewReaderError(r, fmt.Sprintf("unpaired low surrogate \\u%04X", hexi))
				}
				s.WriteRune(rune(hexi))
				continue
			default:
				return vm.NIL, NewReaderError(r, fmt.Sprintf("unknown escape sequence \\%c", ch)).Wrap(err)
			}
		}
		if ch == '"' {
			r.closeToken(TokenString)
			return vm.String(s.String()), nil
		}
		s.WriteRune(ch)
	}
}

func readRegex(r *LispReader, _ rune) (vm.Value, error) {
	// Read regex pattern literally — backslashes are regex escapes, not string escapes
	r.discardToken()
	r.openToken()
	s := strings.Builder{}
	for {
		ch, err := r.next()
		if err != nil {
			return vm.NIL, NewReaderError(r, "unterminated regex").Wrap(err)
		}
		if ch == '\\' {
			// Pass through backslash + next char literally
			ch2, err := r.next()
			if err != nil {
				return vm.NIL, NewReaderError(r, "unterminated regex escape").Wrap(err)
			}
			s.WriteRune('\\')
			s.WriteRune(ch2)
			continue
		}
		if ch == '"' {
			r.closeToken(TokenString)
			// Compile the pattern at read time (as Clojure does): the literal
			// becomes a constant, so evaluating it in a hot path never pays
			// regexp.Compile again. Dynamic (re-pattern s) still compiles per
			// call — caching there is the user's choice, not the runtime's.
			re, rerr := vm.NewRegex(s.String())
			if rerr != nil {
				return vm.NIL, NewReaderError(r, "invalid regex literal").Wrap(rerr)
			}
			return re, nil
		}
		s.WriteRune(ch)
	}
}

// readHexEscape reads the four hex digits following a `\u` in a string,
// returning the integer code point. Caller is responsible for surrogate
// handling.
func readHexEscape(r *LispReader) (int, error) {
	hex := ""
	for range 4 {
		ch, err := r.next()
		if err != nil || !isHexDigit(ch) {
			return 0, NewReaderError(r, fmt.Sprintf("invalid escape sequence \\u%s", hex))
		}
		hex += string(ch)
	}
	var hexi int
	n, err := fmt.Sscanf(hex, "%x", &hexi)
	if n != 1 || err != nil {
		return 0, NewReaderError(r, fmt.Sprintf("invalid escape sequence \\u%s", hex))
	}
	return hexi, nil
}

func isHexDigit(ch rune) bool {
	if unicode.IsDigit(ch) {
		return true
	}
	if ch >= 'a' && ch <= 'f' {
		return true
	}
	if ch >= 'A' && ch <= 'F' {
		return true
	}
	return false
}

func readChar(r *LispReader, _ rune) (vm.Value, error) {
	ch, err := r.next()
	if err != nil {
		return vm.NIL, NewReaderError(r, "unexpected error").Wrap(err)
	}
	tok, err := readToken(r, ch)
	if err != nil {
		return vm.NIL, NewReaderError(r, "unexpected error").Wrap(err)
	}
	toks := tok.Unbox().(string)
	ru, s := utf8.DecodeRuneInString(toks)
	switch {
	case len(toks) == s:
		return vm.Char(ru), nil
	case toks == "space":
		return vm.Char(' '), nil
	case toks == "tab":
		return vm.Char('\t'), nil
	case toks == "backspace":
		return vm.Char('\b'), nil
	case toks == "newline":
		return vm.Char('\n'), nil
	case toks == "formfeed":
		return vm.Char('\f'), nil
	case toks == "return":
		return vm.Char('\r'), nil
	case toks[0] == 'u':
		hex := toks[1:]
		if len(hex) < 4 {
			goto fail // LOL I'm using goto in 2021 because in Go it actually makes sense
		}
		var hexi int
		n, err := fmt.Sscanf(hex, "%x", &hexi)
		if n != 1 || (hexi >= 0xD800 && hexi <= 0xDFFF) {
			goto fail
		}
		if err != nil {
			return vm.NIL, NewReaderError(r, fmt.Sprintf("invalid char constant \\%s", toks)).Wrap(err)
		}
		return vm.Char(rune(hexi)), nil
	case toks[0] == 'o':
		hex := toks[1:]
		if len(hex) > 3 {
			goto fail
		}
		var hexi int
		n, err := fmt.Sscanf(hex, "%o", &hexi)
		if n != 1 || hexi > 0377 {
			goto fail
		}
		if err != nil {
			return vm.NIL, NewReaderError(r, fmt.Sprintf("invalid char constant \\%s", toks)).Wrap(err)
		}
		return vm.Char(rune(hexi)), nil
	}
fail:
	return vm.NIL, NewReaderError(r, fmt.Sprintf("invalid char constant \\%s", toks))
}

// leadingZeroOctalDigits returns the digits of s (after an optional sign)
// when s is an all-digit integer literal with a leading zero and at least
// one more digit.
func leadingZeroOctalDigits(s string) (string, bool) {
	if len(s) > 0 && (s[0] == '+' || s[0] == '-') {
		s = s[1:]
	}
	if len(s) > 1 && s[0] == '0' && strings.Trim(s, "0123456789") == "" {
		return s, true
	}
	return "", false
}

func hasInvalidOctalDigit(digits string) bool {
	return strings.Trim(digits[1:], "01234567") != ""
}

func readNumber(r *LispReader, ru rune) (vm.Value, error) {
	s := strings.Builder{}
	s.WriteRune(ru)
	for {
		ch, err := r.next()
		if err != nil {
			if err == io.EOF {
				break
			}
			return vm.NIL, err
		}
		if isWhitespace(ch) || isTerminatingMacro(ch) {
			if err = r.unread(); err != nil {
				return vm.NIL, NewReaderError(r, "unexpected error").Wrap(err)
			}
			break
		}
		s.WriteRune(ch)
	}
	sn := s.String()
	// Check for explicit BigInt suffix: 123N
	if len(sn) > 1 && (sn[len(sn)-1] == 'N' || sn[len(sn)-1] == 'n') {
		numStr := sn[:len(sn)-1]
		if digits, ok := leadingZeroOctalDigits(numStr); ok && hasInvalidOctalDigit(digits) {
			return vm.NIL, NewReaderError(r, fmt.Sprintf("invalid number: %s", sn))
		}
		if bi, ok := vm.NewBigIntFromString(numStr); ok {
			r.closeToken(TokenNumber)
			return bi, nil
		}
	}
	// Check for BigDecimal suffix: 123.456M → BigDecimal
	if len(sn) > 1 && (sn[len(sn)-1] == 'M' || sn[len(sn)-1] == 'm') {
		numStr := sn[:len(sn)-1]
		if bd, ok := vm.NewBigDecimalFromString(numStr); ok {
			r.closeToken(TokenNumber)
			return bd, nil
		}
	}
	// Handle optional negative sign for special number formats
	numStr := sn
	neg := false
	if len(numStr) > 0 && numStr[0] == '-' {
		neg = true
		numStr = numStr[1:]
	}
	// Hex literal: 0xff or -0xff. Matches Clojure JVM behavior:
	//   - literals fitting in int64 produce Int (including -0x8000000000000000
	//     which fits as the negated value),
	//   - literals exceeding Long/MAX_VALUE positive promote to BigInt.
	// MaybeDowngrade handles the size dispatch for us.
	if len(numStr) > 2 && numStr[0] == '0' && (numStr[1] == 'x' || numStr[1] == 'X') {
		hex := numStr[2:]
		bi, ok := new(big.Int).SetString(hex, 16)
		if ok {
			if neg {
				bi.Neg(bi)
			}
			r.closeToken(TokenNumber)
			return vm.MaybeDowngrade(bi), nil
		}
	}
	// Octal literal: 0377. Leading-zero integer literals are octal, so
	// digits outside 0-7 (08, 018) are reader errors instead of silently
	// falling through to decimal parsing.
	if digits, ok := leadingZeroOctalDigits(numStr); ok {
		if hasInvalidOctalDigit(digits) {
			return vm.NIL, NewReaderError(r, fmt.Sprintf("invalid number: %s", sn))
		}
		if i, err := strconv.ParseInt(digits[1:], 8, 64); err == nil {
			if neg {
				i = -i
			}
			r.closeToken(TokenNumber)
			return vm.MakeInt64(i), nil
		}
	}
	// Radix literal: 2r1010, 16rFF
	if idx := strings.IndexByte(numStr, 'r'); idx > 0 {
		if radix, err := strconv.Atoi(numStr[:idx]); err == nil && radix >= 2 && radix <= 36 {
			if i, err := strconv.ParseInt(numStr[idx+1:], radix, 64); err == nil {
				if neg {
					i = -i
				}
				r.closeToken(TokenNumber)
				return vm.MakeInt64(i), nil
			}
		}
	}
	// Ratio literal: 1/2, 22/7
	if idx := strings.IndexByte(sn, '/'); idx > 0 {
		numStr := sn[:idx]
		denStr := sn[idx+1:]
		num, nerr := strconv.ParseInt(numStr, 10, 64)
		den, derr := strconv.ParseInt(denStr, 10, 64)
		if nerr == nil && derr == nil && den != 0 {
			r.closeToken(TokenNumber)
			rat := new(big.Rat).SetFrac64(num, den)
			return vm.MaybeSimplifyRatio(rat), nil
		}
	}
	// Try int first
	i, err := strconv.ParseInt(sn, 10, 64)
	if err == nil {
		r.closeToken(TokenNumber)
		return vm.MakeInt64(i), nil
	}
	// If Atoi failed due to range, try BigInt
	if numErr, ok := err.(*strconv.NumError); ok && numErr.Err == strconv.ErrRange {
		if bi, ok := vm.NewBigIntFromString(sn); ok {
			r.closeToken(TokenNumber)
			return bi, nil
		}
	}
	// Try float
	f, ferr := strconv.ParseFloat(sn, 64)
	if ferr == nil {
		r.closeToken(TokenNumber)
		return vm.Float(f), nil
	}
	return vm.NIL, NewReaderError(r, fmt.Sprintf("invalid number: %s", sn))
}

func readList(r *LispReader, _ rune) (vm.Value, error) {
	startLine := r.line
	startCol := max(
		// -1 because '(' was already consumed
		r.column-1, 0)
	var ret []vm.Value
	for {
		ch2, err := r.eatWhitespace()
		if err != nil {
			return vm.NIL, NewReaderError(r, "unexpected error").Wrap(err)
		}
		if ch2 == ')' {
			r.addToken(TokenPunctuation)
			break
		}
		if err = r.unread(); err != nil {
			return vm.NIL, NewReaderError(r, "unexpected error").Wrap(err)
		}
		form, err := r.Read()
		if err != nil {
			return vm.NIL, NewReaderError(r, "unexpected error").Wrap(err)
		}
		ret = appendNonVoid(r, ret, form)
	}
	result, err := vm.ListType.Box(ret)
	if err != nil {
		return vm.NIL, err
	}
	vm.FormSource.Set(result.(vm.Value), vm.SourceInfo{
		File: r.inputName, Line: startLine, Column: startCol,
	})
	return result, nil
}

func readVector(r *LispReader, _ rune) (vm.Value, error) {
	startLine := r.line
	startCol := max(r.column-1, 0)
	ret := make([]vm.Value, 0)
	for {
		ch2, err := r.eatWhitespace()
		if err != nil {
			return vm.NIL, NewReaderError(r, "unexpected error").Wrap(err)
		}
		if ch2 == ']' {
			r.addToken(TokenPunctuation)
			break
		}
		if err = r.unread(); err != nil {
			return vm.NIL, NewReaderError(r, "unexpected error").Wrap(err)
		}
		form, err := r.Read()
		if err != nil {
			return vm.NIL, NewReaderError(r, "unexpected error").Wrap(err)
		}
		ret = appendNonVoid(r, ret, form)
	}
	result := vm.ArrayVector(ret)
	vm.FormSource.Set(result, vm.SourceInfo{
		File: r.inputName, Line: startLine, Column: startCol,
	})
	return result, nil
}

// duplicateMapKey finds a key of kvs (alternating keys and values) equal to
// an earlier one. Past pairwiseMapKeys keys it compares keys of the kinds whose hash
// agrees with = (hashSafe) only within a hash bucket, so a large data map of
// such keys reads in linear time; any other key is compared with every key,
// since some = values still hash apart (empty list and vector, -0.0 and 0.0).
// pairwiseMapKeys: a map of at most this many keys is checked pairwise.
const pairwiseMapKeys = 32

func duplicateMapKey(kvs []vm.Value) (vm.Value, bool) {
	if len(kvs) <= 2*pairwiseMapKeys {
		for i := 0; i < len(kvs); i += 2 {
			for j := i + 2; j < len(kvs); j += 2 {
				if vm.ValueEquals(kvs[i], kvs[j]) {
					return kvs[i], true
				}
			}
		}
		return nil, false
	}
	seen := make(map[uint32][]int, len(kvs)/2)
	var other []int
	for i := 0; i < len(kvs); i += 2 {
		if !hashSafe(kvs[i], 0) {
			other = append(other, i)
			continue
		}
		h := vm.HashValue(kvs[i])
		for _, j := range seen[h] {
			if vm.ValueEquals(kvs[j], kvs[i]) {
				return kvs[j], true
			}
		}
		seen[h] = append(seen[h], i)
	}
	for _, i := range other {
		for j := 0; j < len(kvs); j += 2 {
			if j != i && vm.ValueEquals(kvs[j], kvs[i]) {
				return kvs[min(i, j)], true
			}
		}
	}
	return nil, false
}

// hashSafe: v is a keyword, symbol, string, char or fixnum, or a non-empty
// vector or list of such values, kinds whose = and hash agree.
func hashSafe(v vm.Value, depth int) bool {
	if depth > 4 {
		return false
	}
	switch x := v.(type) {
	case vm.Keyword, vm.Symbol, vm.String, vm.Char, vm.Int:
		return true
	case vm.ArrayVector:
		if len(x) == 0 {
			return false
		}
		for _, e := range x {
			if !hashSafe(e, depth+1) {
				return false
			}
		}
		return true
	case *vm.List:
		if x.RawCount() == 0 {
			return false
		}
		for s := vm.Seq(x); s != nil; s = s.Next() {
			if !hashSafe(s.First(), depth+1) {
				return false
			}
		}
		return true
	}
	return false
}

func readMap(r *LispReader, _ rune) (vm.Value, error) {
	startLine := r.line
	startCol := max(r.column-1, 0)
	ret := make([]vm.Value, 0)
	for {
		ch2, err := r.eatWhitespace()
		if err != nil {
			return vm.NIL, NewReaderError(r, "unexpected error").Wrap(err)
		}
		if ch2 == '}' {
			r.addToken(TokenPunctuation)
			break
		}
		if err = r.unread(); err != nil {
			return vm.NIL, NewReaderError(r, "unexpected error").Wrap(err)
		}
		form, err := r.Read()
		if err != nil {
			return vm.NIL, NewReaderError(r, "unexpected error").Wrap(err)
		}
		prevLen := len(ret)
		ret = appendNonVoid(r, ret, form)
		// If a reader conditional returned VOID and the previous form was a
		// map key (odd position), drop the orphaned key so the map stays even.
		// Data reading follows Clojure: a discard splices nothing, so
		// {"a" #_x "b"} is {"a" "b"} and an odd result is an error.
		// A line comment (ch2 == ';') is not a form, so it never drops the key.
		if !r.data && ch2 != ';' && len(ret) == prevLen && len(ret)%2 != 0 {
			ret = ret[:len(ret)-1]
		}
	}
	if len(ret)%2 != 0 {
		return vm.NIL, NewReaderError(r, "map literal must contain even number of forms")
	}
	if r.data && vm.ValueEquals != nil {
		// Clojure rejects duplicate keys in a map literal; code reading keeps
		// last-wins so existing sources are unaffected.
		if dup, ok := duplicateMapKey(ret); ok {
			return vm.NIL, NewReaderError(r, "duplicate key in map literal: "+dup.String())
		}
	}
	result := vm.NewArrayMap(ret)
	vm.FormSource.Set(result, vm.SourceInfo{
		File: r.inputName, Line: startLine, Column: startCol,
	})
	return result, nil
}

func readSet(r *LispReader, _ rune) (vm.Value, error) {
	// A set literal reads as a set VALUE, the way map and vector literals read
	// as maps and vectors. It used to read as the form `(hash-set …)`, which
	// compiled correctly but made read-string return a constructor call instead
	// of data:
	//
	//	(read-string "#{1}")   ;=> (hash-set 1)   ; before
	//	(read-string "#{1}")   ;=> #{1}           ; now, and what Clojure returns
	//
	// Evaluation is unchanged: compileForm's vm.SetType case emits the same
	// hash-set invocation and compiles each element, so `#{x (f y)}` still
	// evaluates its elements.
	var forms []vm.Value
	for {
		ch2, err := r.eatWhitespace()
		if err != nil {
			return vm.NIL, NewReaderError(r, "unexpected error").Wrap(err)
		}
		if ch2 == '}' {
			r.addToken(TokenPunctuation)
			break
		}
		if err = r.unread(); err != nil {
			return vm.NIL, NewReaderError(r, "unexpected error").Wrap(err)
		}
		form, err := r.Read()
		if err != nil {
			return vm.NIL, NewReaderError(r, "unexpected error").Wrap(err)
		}
		// Collection readers share appendNonVoid so #?@ elements are spliced
		// and the reader's one-shot splicing state cannot leak to the enclosing
		// collection. Duplicate detection must run after that expansion.
		forms = appendNonVoid(r, forms, form)
	}

	result := vm.EmptyPersistentSet
	for _, form := range forms {
		if result.Contains(form) == vm.TRUE {
			return vm.NIL, NewReaderError(r, fmt.Sprintf("Duplicate key: %s", form))
		}
		result = result.Conj(form).(*vm.PersistentSet)
	}
	return result, nil
}

func readQuote(r *LispReader, _ rune) (vm.Value, error) {
	form, err := r.Read()
	if err != nil {
		return vm.NIL, NewReaderError(r, "reading quoted form").Wrap(err)
	}
	quote := vm.Symbol("quote")
	ret, err := vm.ListType.Box([]vm.Value{quote, form})
	if err != nil {
		return vm.NIL, NewReaderError(r, "boxing quoted form").Wrap(err)
	}
	return ret, nil
}

func readDeref(r *LispReader, _ rune) (vm.Value, error) {
	form, err := r.Read()
	if err != nil {
		return vm.NIL, NewReaderError(r, "reading deref form").Wrap(err)
	}
	deref := vm.Symbol("deref")
	ret, err := vm.ListType.Box([]vm.Value{deref, form})
	if err != nil {
		return vm.NIL, NewReaderError(r, "boxing deref form").Wrap(err)
	}
	return ret, nil
}

type gensymEnv struct {
	syms map[vm.Symbol]vm.Symbol
	cnt  int
}

func (g *gensymEnv) Get(s vm.Symbol) vm.Value {
	y, ok := g.syms[s]
	if !ok {
		return vm.NIL
	}
	return y
}

func (g *gensymEnv) Set(s vm.Symbol) vm.Symbol {
	y := vm.Symbol(fmt.Sprintf("%s__G__%d", s[0:len(s)-2], g.cnt))
	g.syms[s] = y
	g.cnt += 1
	return y
}

func readSyntaxQuote(r *LispReader, _ rune) (vm.Value, error) {
	form, err := r.Read()
	if err != nil {
		return vm.NIL, NewReaderError(r, "reading quoted form").Wrap(err)
	}
	return syntaxQuote(r, form, &gensymEnv{
		syms: map[vm.Symbol]vm.Symbol{},
		cnt:  0,
	})
}

func syntaxQuote(r *LispReader, form vm.Value, env *gensymEnv) (vm.Value, error) {
	switch {
	case form.Type() == vm.SymbolType:
		sform := form.(vm.Symbol)
		if _, ok := specialForms[sform]; ok {
			ret, err := vm.ListType.Box([]vm.Value{vm.Symbol("quote"), form})
			if err != nil {
				return vm.NIL, NewReaderError(r, "boxing syntax-quoted special form").Wrap(err)
			}
			return ret, nil
		}
		ns, _ := sform.Namespaced()
		if ns == vm.NIL && sform[len(sform)-1] == '#' {
			gsym := env.Get(sform)
			if gsym == vm.NIL {
				gsym = env.Set(sform)
			}
			ret, err := vm.ListType.Box([]vm.Value{vm.Symbol("quote"), gsym})
			if err != nil {
				return vm.NIL, NewReaderError(r, "boxing syntax-quoted gensym form").Wrap(err)
			}
			return ret, nil
		}
		// Namespace-qualify bare symbols to current namespace if defined locally
		// (Clojure JVM parity for helpers defined in macro-defining namespace)
		// e.g., `helper where helper is defined in current ns => (quote current-ns/helper)
		// Skip with-meta which is reader-generated for metadata and must remain unqualified
		if ns == vm.NIL && sform != "with-meta" {
			cns := r.execContext.Deref(rt.CurrentNS).(*vm.Namespace)
			// Only qualify if symbol is defined in current namespace's local registry
			if cns.LookupLocal(sform) != nil {
				qualified := vm.Symbol(cns.Name() + "/" + string(sform))
				ret, err := vm.ListType.Box([]vm.Value{vm.Symbol("quote"), qualified})
				if err != nil {
					return vm.NIL, NewReaderError(r, "boxing syntax-quoted qualified form").Wrap(err)
				}
				return ret, nil
			}
		}
		ret, err := vm.ListType.Box([]vm.Value{vm.Symbol("quote"), form})
		if err != nil {
			return vm.NIL, NewReaderError(r, "boxing syntax-quoted special form").Wrap(err)
		}
		return ret, nil
	case isUnquote(form):
		vl := form.(*vm.List)
		return vl.Next().First(), nil
	case isUnquoteSplicing(form):
		return vm.NIL, NewReaderError(r, "unquote-splicing used outside of a list")
	case form.Type() == vm.ArrayVectorType:
		uq, err := expandUnquotes(r, form, env)
		if err != nil {
			return vm.NIL, NewReaderError(r, "expanding unquotes for vector")
		}
		vv, err := vm.ListType.Box([]vm.Value{vm.Symbol("apply"), vm.Symbol("concat*"), uq})
		if err != nil {
			return vm.NIL, NewReaderError(r, "boxing unquoted vector form")
		}
		return vm.ListType.Box([]vm.Value{vm.Symbol("apply"), vm.Symbol("vector"), vv})
	case form.Type() == vm.MapType:
		lform := flattenMap(form)
		uq, err := expandUnquotes(r, lform, env)
		if err != nil {
			return vm.NIL, NewReaderError(r, "expanding unquotes for vector")
		}
		vv, err := vm.ListType.Box([]vm.Value{vm.Symbol("apply"), vm.Symbol("concat*"), uq})
		if err != nil {
			return vm.NIL, NewReaderError(r, "boxing unquoted vector form")
		}
		return vm.ListType.Box([]vm.Value{vm.Symbol("apply"), vm.Symbol("hash-map"), vv})
	// Sets reach syntaxQuote as real set values since set literals read as
	// data. Without this arm they fell to the default quote branch, so
	// `#{~x} yielded #{(unquote x)} — unquote, gensym and namespace
	// qualification were all skipped inside a syntax-quoted set.
	case form.Type() == vm.SetType:
		lform := flattenSet(form)
		uq, err := expandUnquotes(r, lform, env)
		if err != nil {
			return vm.NIL, NewReaderError(r, "expanding unquotes for set")
		}
		vv, err := vm.ListType.Box([]vm.Value{vm.Symbol("apply"), vm.Symbol("concat*"), uq})
		if err != nil {
			return vm.NIL, NewReaderError(r, "boxing unquoted set form")
		}
		return vm.ListType.Box([]vm.Value{vm.Symbol("apply"), vm.Symbol("hash-set"), vv})
	case form.Type() == vm.ListType:
		uq, err := expandUnquotes(r, form, env)
		if err != nil {
			return vm.NIL, NewReaderError(r, "expanding unquotes for list")
		}
		vv, err := vm.ListType.Box([]vm.Value{vm.Symbol("apply"), vm.Symbol("concat*"), uq})
		if err != nil {
			return vm.NIL, NewReaderError(r, "boxing unquoted list form")
		}
		return vv, nil
	default:
		ret, err := vm.ListType.Box([]vm.Value{vm.Symbol("quote"), form})
		if err != nil {
			return vm.NIL, NewReaderError(r, "boxing syntax-quoted form").Wrap(err)
		}
		return ret, nil
	}
}

func flattenMap(form vm.Value) vm.Value {
	sq, ok := form.(vm.Sequable)
	if !ok {
		return vm.ArrayVector{}
	}
	ret := vm.ArrayVector{}
	for s := sq.Seq(); s != nil && s != vm.EmptyList; s = s.Next() {
		k, v, ok := vm.MapEntryKV(s.First())
		if !ok {
			continue
		}
		ret = append(ret, k, v)
	}
	return ret
}

// flattenSet is flattenMap's counterpart for sets: a set contributes its
// elements directly, where a map contributes alternating k, v. Needed so
// syntaxQuote can expand unquotes inside `#{...}.
func flattenSet(form vm.Value) vm.Value {
	sq, ok := form.(vm.Sequable)
	if !ok {
		return vm.ArrayVector{}
	}
	ret := vm.ArrayVector{}
	for s := sq.Seq(); s != nil && s != vm.EmptyList; s = s.Next() {
		ret = append(ret, s.First())
	}
	return ret
}

func expandUnquotes(r *LispReader, form vm.Value, env *gensymEnv) (vm.Value, error) {
	seqable, ok := form.(vm.Sequable)
	if !ok {
		return vm.NIL, NewReaderError(r, "expandUnquotes expected Sequable")
	}
	fseq := seqable.Seq()
	if fseq == nil || fseq == vm.EmptyList {
		return vm.ArrayVector{}, nil
	}
	ret := vm.ArrayVector{}
	for fseq != nil && fseq != vm.EmptyList {
		v := fseq.First()
		switch {
		case isUnquote(v):
			ret = append(ret, vm.ArrayVector{v.(vm.Sequable).Seq().Next().First()})
		case isUnquoteSplicing(v):
			ret = append(ret, v.(vm.Sequable).Seq().Next().First())
		default:
			vq, err := syntaxQuote(r, v, env)
			if err != nil {
				return vm.NIL, err
			}
			ret = append(ret, vm.ArrayVector{vq})
		}
		fseq = fseq.Next()
	}
	return ret, nil
}

func isUnquote(v vm.Value) bool {
	if v.Type() != vm.ListType {
		return false
	}
	vl := v.(*vm.List)
	if vl.RawCount() != 2 {
		return false
	}
	return vl.First() == vm.Symbol("unquote")
}

func isUnquoteSplicing(v vm.Value) bool {
	if v.Type() != vm.ListType {
		return false
	}
	vl := v.(*vm.List)
	if vl.RawCount() != 2 {
		return false
	}
	return vl.First() == vm.Symbol("unquote-splicing")
}

func readUnquote(r *LispReader, _ rune) (vm.Value, error) {
	ch, err := r.next()
	if err != nil {
		return vm.NIL, NewReaderError(r, "reading unquote prefix").Wrap(err)
	}
	sym := vm.Symbol("unquote")
	if ch == '@' {
		sym = "unquote-splicing"
	} else {
		err = r.unread()
		if err != nil {
			return vm.NIL, NewReaderError(r, "unreading unquoted form").Wrap(err)
		}
	}
	form, err := r.Read()
	if err != nil {
		return vm.NIL, NewReaderError(r, "reading unquoted form").Wrap(err)
	}
	ret, err := vm.ListType.Box([]vm.Value{sym, form})
	if err != nil {
		return vm.NIL, NewReaderError(r, "boxing unquoted form").Wrap(err)
	}
	return ret, nil
}

func readVarQuote(r *LispReader, _ rune) (vm.Value, error) {
	form, err := r.Read()
	if err != nil {
		return vm.NIL, NewReaderError(r, "reading quoted var").Wrap(err)
	}
	if form.Type() != vm.SymbolType {
		return vm.NIL, NewReaderError(r, "invalid var quote")
	}
	quote := vm.Symbol("var")
	ret, err := vm.ListType.Box([]vm.Value{quote, form})
	if err != nil {
		return vm.NIL, NewReaderError(r, "boxing quoted var").Wrap(err)
	}
	return ret, nil
}

func readShortFn(r *LispReader, _ rune) (vm.Value, error) {
	startLine := r.line
	startCol := max(
		// -2 because '#' and '(' were consumed
		r.column-2, 0)
	// The body's own position points at the `(` (matching readList's
	// convention of pointing at its own opening paren), one column after
	// the outer fn wrapper's `#`: for `#(foo 1)`, startCol (0-based 0)
	// attributes the whole #(...) form to '#'; bodyCol (0-based 1)
	// attributes (foo 1) to '(' — the character that would open it were it
	// spelled (fn [] (foo 1)) instead.
	bodyCol := max(r.column-1, 0)
	var ret []vm.Value
	previousMaxPercent := r.maxPercent
	previousInShortFn := r.inShortFn
	r.maxPercent = 0
	r.inShortFn = true
	defer func() {
		r.maxPercent = previousMaxPercent
		r.inShortFn = previousInShortFn
	}()
	for {
		ch2, err := r.eatWhitespace()
		if err != nil {
			return vm.NIL, NewReaderError(r, "unexpected error").Wrap(err)
		}
		if ch2 == ')' {
			break
		}
		if err = r.unread(); err != nil {
			return vm.NIL, NewReaderError(r, "unexpected error").Wrap(err)
		}
		form, err := r.Read()
		if err != nil {
			return vm.NIL, NewReaderError(r, "unexpected error").Wrap(err)
		}
		ret = appendNonVoid(r, ret, form)
	}
	var percents []vm.Value
	for i := 1; i <= r.maxPercent; i++ {
		percents = append(percents, vm.Symbol(fmt.Sprintf("%%%d", i)))
	}
	body, err := vm.ListType.Box(ret)
	if err != nil {
		return vm.NIL, NewReaderError(r, "unexpected error").Wrap(err)
	}
	// `body` is the fn's single expression — e.g. `(is (= 1 2) "m")` for
	// `#(is (= 1 2) "m")` — assembled here from the individually-read
	// top-level forms rather than returned whole by a nested r.Read() call,
	// so unlike every other list form it never passes through readList's
	// own FormSource.Set. Without this, a macro whose expansion depends on
	// (meta &form) (e.g. clojure.test's try-expr) sees a nil position for
	// any #(...) short-fn body, even though the identical form spelled
	// (fn [] ...) instead of #(...) carries its position correctly.
	vm.FormSource.Set(body, vm.SourceInfo{
		File: r.inputName, Line: startLine, Column: bodyCol,
	})
	fn, err := vm.ListType.Box([]vm.Value{
		vm.Symbol("fn*"),
		vm.NewArrayVector(percents),
		body,
	})
	if err != nil {
		return vm.NIL, NewReaderError(r, "unexpected error").Wrap(err)
	}
	vm.FormSource.Set(fn.(vm.Value), vm.SourceInfo{
		File: r.inputName, Line: startLine, Column: startCol,
	})
	return fn, nil
}

const lgConditionalTag = vm.Keyword("lg")
const cljConditionalTag = vm.Keyword("clj")
const bbConditionalTag = vm.Keyword("bb")
const defaultConditionalTag = vm.Keyword("default")

// matchCljConditional controls whether reader conditionals match the :clj
// branch in addition to :lg and :default. This is opt-in because the
// :clj branch in many libraries reaches JVM-only code (Long/MAX_VALUE,
// java.util.UUID, etc.) that fails to compile here. The compat runner
// (which targets Clojure-the-language) flips this on; the conformance
// test suite does not. Set via SetMatchCljConditional, set-read-clj! at
// runtime, or the LG_READ_CLJ env var at startup.
var matchCljConditional = os.Getenv("LG_READ_CLJ") != ""

// SetMatchCljConditional toggles whether reader conditionals match :clj.
func SetMatchCljConditional(v bool) { matchCljConditional = v }

// matchBbConditional controls whether reader conditionals match the :bb
// (babashka) branch, in addition to :lg and :default. Opt-in like :clj: many
// libraries ship :bb fallbacks that avoid JVM-internal constructors (the
// babashka path), which is exactly what a JVM-free host wants. Enable alongside
// :clj to run babashka-compatible libraries. Set via SetMatchBbConditional,
// set-read-bb! at runtime, or the LG_READ_BB env var at startup.
var matchBbConditional = os.Getenv("LG_READ_BB") != ""

// SetMatchBbConditional toggles whether reader conditionals match :bb.
func SetMatchBbConditional(v bool) { matchBbConditional = v }

func readConditional(r *LispReader, s rune) (vm.Value, error) {
	n, err := r.next()
	if err != nil {
		return vm.NIL, NewReaderError(r, "reading reader conditional")
	}
	splicing := false
	if n == '@' {
		splicing = true
		n, err = r.next()
		if err != nil {
			return vm.NIL, NewReaderError(r, "reading splicing reader conditional")
		}
	}
	if n != '(' {
		return vm.NIL, NewReaderError(r, "reading reader conditional, list expected")
	}

	// Parse key-value pairs manually so we can skip unreadable branches.
	var form vm.Value = vm.VOID
	found := false
	for {
		ch, err := r.eatWhitespace()
		if err != nil {
			return vm.NIL, NewReaderError(r, "reading reader conditional")
		}
		// Skip line comments
		for ch == ';' {
			for ch != '\n' && ch != '\r' {
				ch, err = r.next()
				if err != nil {
					return vm.NIL, NewReaderError(r, "reading reader conditional")
				}
			}
			ch, err = r.eatWhitespace()
			if err != nil {
				return vm.NIL, NewReaderError(r, "reading reader conditional")
			}
		}
		if ch == ')' {
			break
		}
		// Read the platform key (must be a keyword)
		if err = r.unread(); err != nil {
			return vm.NIL, NewReaderError(r, "reading reader conditional")
		}
		key, err := r.Read()
		if err != nil {
			return vm.NIL, NewReaderError(r, "reading reader conditional key")
		}
		isMatch := !found && (key == lgConditionalTag ||
			(matchCljConditional && key == cljConditionalTag) ||
			(matchBbConditional && key == bbConditionalTag) ||
			key == defaultConditionalTag)
		if isMatch {
			// Read the value form. Read() skips whitespace but surfaces a
			// comment (and #_ discard) as VOID, so a comment/discard between the
			// branch keyword and its value — e.g. `:default ;; note<newline> 42`
			// — would yield VOID here, then the real value would be misread as
			// the next key and the closing ) swallowed. Loop past VOID until the
			// actual value form is read. (Reached jank's core_test/long.cljc.)
			var val vm.Value = vm.VOID
			for {
				val, err = r.Read()
				if err != nil {
					return vm.NIL, NewReaderError(r, "reading reader conditional value")
				}
				if val.Type() != vm.VoidType {
					break
				}
			}
			form = val
			found = true
		} else {
			// Skip the value form — it may contain dialect-specific syntax
			// we can't parse. Count balanced parens/brackets/braces.
			if err := skipReaderForm(r); err != nil {
				return vm.NIL, NewReaderError(r, "skipping reader conditional value").Wrap(err)
			}
		}
	}
	r.splicing = splicing
	return form, nil
}

// skipReaderForm consumes a single form from the reader, handling balanced
// delimiters. Used to skip unmatched reader conditional branches that may
// contain syntax our reader doesn't support.
func skipReaderForm(r *LispReader) error {
	ch, err := r.eatWhitespace()
	if err != nil {
		return nil
	}
	// Skip line comments
	for ch == ';' {
		for ch != '\n' && ch != '\r' {
			ch, err = r.next()
			if err != nil {
				return nil
			}
		}
		ch, err = r.eatWhitespace()
		if err != nil {
			return nil
		}
	}
	switch ch {
	case '(', '[', '{':
		close := map[rune]rune{'(': ')', '[': ']', '{': '}'}[ch]
		depth := 1
		inString := false
		// `#` is NOT a terminating macro in this reader: foo# and foo#bar are
		// ordinary symbols (auto-gensym relies on it), so a `#` met while inside
		// an atom is a symbol constituent, not a dispatch. Only a `#` that BEGINS
		// a token starts a dispatch form. inAtom tracks that the way the
		// tokenizer does (IsTokenBoundary). The prefix macros ' ` ~ @ ^ are also
		// non-terminating but never start an atom, so '#{1 2} still dispatches.
		inAtom := false
		for depth > 0 {
			c, err := r.next()
			if err != nil {
				return nil
			}
			if inString {
				switch c {
				case '\\':
					r.next() // skip escaped char
				case '"':
					inString = false
				}
				continue
			}
			switch c {
			case '\\':
				// Character literal (e.g. \), \", \(): skip the next char so a
				// delimiter or quote in a char literal doesn't corrupt the count.
				if _, err := r.next(); err != nil {
					return nil
				}
			case ';':
				// Line comment: skip to end of line so a delimiter inside a
				// comment isn't counted.
				for c != '\n' && c != '\r' {
					c, err = r.next()
					if err != nil {
						return nil
					}
				}
			case '"':
				inString = true
			case '#':
				if inAtom {
					// foo#, foo#bar: the `#` belongs to the symbol being skipped.
					break
				}
				// A dispatch form nests its own payload. Tagged literals with a raw
				// reader (#go{...}) are not Lisp forms, so delimiters inside Go
				// strings, runes, or comments must not reach this counter; skip the
				// whole dispatch form through the same path a top-level one takes.
				if err := r.unread(); err != nil {
					return nil
				}
				if err := skipReaderForm(r); err != nil {
					return err
				}
				// A whole form was consumed; whatever follows starts a new token.
				continue
			case '(', '[', '{':
				depth++
			case close:
				depth--
			case ')', ']', '}':
				// closing a different delimiter type — still decrement if matching any open
				depth--
			}
			switch {
			case IsTokenBoundary(c), c == '(', c == ')', c == '[', c == ']', c == '{', c == '}':
				inAtom = false
			case !inAtom && (c == '\'' || c == '`' || c == '~' || c == '@' || c == '^'):
				// A prefix macro outside an atom: still at a token start.
			default:
				inAtom = true
			}
		}
	case '"':
		// Skip string
		for {
			c, err := r.next()
			if err != nil || c == '"' {
				return nil
			}
			if c == '\\' {
				r.next()
			}
		}
	case '#':
		// Hash dispatch — skip the next form too
		c, err := r.next()
		if err != nil {
			return nil
		}
		switch c {
		case '(', '{':
			// #(...) anon fn or #{...} set — balanced delimiters.
			r.unread()
			return skipReaderForm(r)
		case '"':
			// #"regex" — a string literal; skip to its closing quote.
			for {
				cc, err := r.next()
				if err != nil {
					return nil
				}
				if cc == '\\' {
					r.next()
				} else if cc == '"' {
					break
				}
			}
		case '\'', '_':
			// #'var-quote or #_discard — applies to the single next form.
			return skipReaderForm(r)
		case '#':
			// ##Inf / ##-Inf / ##NaN — a symbolic value (hashMacros['#']), which
			// is an atom, not a nested form: consume the token and stop. Falling
			// into the tag arm below would read "#Inf" as a tag and swallow the
			// following form as its payload.
			for {
				cc, err := r.next()
				if err != nil {
					return nil
				}
				if IsTokenBoundary(cc) {
					return r.unread()
				}
			}
		case '?':
			// Nested reader conditional #?(...) / #?@(...) inside a skipped
			// branch — skip the whole (list) (consume the optional @ first).
			cc, err := r.next()
			if err != nil {
				return nil
			}
			if cc != '@' {
				r.unread()
			}
			return skipReaderForm(r)
		default:
			// Tagged literal #tag form (e.g. #js [], #inst "..."): skip the tag
			// token, THEN the form it tags. A registered raw reader must consume
			// its own payload because it is not necessarily a Lisp form. Raw
			// readers are required to be side-effect free for this reason.
			var tag strings.Builder
			tag.WriteRune(c)
			for {
				cc, err := r.next()
				if err != nil {
					return nil
				}
				if isWhitespace(cc) || isTerminatingMacro(cc) {
					r.unread()
					break
				}
				tag.WriteRune(cc)
			}
			rawReader, raw, braceOnly, err := r.lookupRawTaggedReader(tag.String())
			if err != nil {
				return taggedLiteralError(r, tag.String(), err)
			}
			if raw && braceOnly {
				// A brace-only raw reader (#go) claims only a {-delimited payload
				// here. Anything else is skipped as an ordinary tagged form, so a
				// dead branch never fails on a payload it would not have read.
				next, err := r.eatWhitespace()
				if err != nil {
					return nil
				}
				if err := r.unread(); err != nil {
					return nil
				}
				raw = next == '{'
			}
			if raw {
				if _, err := rawReader(taggedRawInput{reader: r}); err != nil {
					return taggedLiteralError(r, tag.String(), err)
				}
				return nil
			}
			return skipReaderForm(r)
		}
	case '^':
		// Metadata prefix (`^number x`, `^{:k v} x`, `^:kw x`): the metadata
		// form and the form it attaches to are ONE logical value. Skip BOTH,
		// or the trailing target (e.g. `size` in `^number size`) is left
		// behind and desyncs the surrounding reader-conditional key/value
		// pairing — which then consumes the closing `)` and swallows the
		// rest of the file.
		if err := skipReaderForm(r); err != nil { // the metadata form
			return err
		}
		return skipReaderForm(r) // the form it attaches to
	case '\'', '`', '~', '@':
		// Quote / syntax-quote / unquote / deref prefixes each apply to the
		// single following form. Skip that form so the prefix doesn't leave
		// its target dangling. (`~@` composes: `~` skips a form starting with
		// `@`, which in turn skips one more.)
		return skipReaderForm(r)
	default:
		// Atom (symbol, number, keyword, etc.) — skip to whitespace/delimiter
		for {
			c, err := r.next()
			if err != nil {
				return nil
			}
			if isWhitespace(c) || isTerminatingMacro(c) {
				r.unread()
				return nil
			}
		}
	}
	return nil
}

func readMeta(r *LispReader, _ rune) (vm.Value, error) {
	_, err := r.next()
	if err != nil {
		return vm.NIL, NewReaderError(r, "reading meta")
	}
	m := vm.EmptyPersistentMap
	dataM := vm.EmptyPersistentMap
	tagKey := vm.Keyword("tag")
	assoc := func(k, v vm.Value) {
		m = m.Assoc(k, v).(*vm.PersistentMap)
		dataM = dataM.Assoc(k, v).(*vm.PersistentMap)
	}
	for {
		// Unread the lookahead so r.Read() can dispatch normally.
		if err := r.unread(); err != nil {
			return vm.NIL, NewReaderError(r, "reading meta")
		}
		mForm, err := r.Read()
		if err != nil {
			return vm.NIL, NewReaderError(r, "reading meta")
		}
		switch v := mForm.(type) {
		case *vm.PersistentMap:
			for s := v.Seq(); s != nil && s != vm.EmptyList; s = s.Next() {
				k, val, ok := vm.MapEntryKV(s.First())
				if !ok {
					continue
				}
				assoc(k, val)
			}
		case vm.Map:
			for k, val := range v {
				assoc(k, val)
			}
		case vm.Keyword:
			assoc(v, vm.TRUE)
		case vm.Symbol:
			// Compiler readers emit a with-meta form, so quote the type-hint
			// symbol to keep it data when that form is evaluated. Data readers
			// attach the symbol itself, matching Clojure's metadata value.
			quotedTag := vm.NewList([]vm.Value{vm.Symbol("quote"), v})
			m = m.Assoc(tagKey, quotedTag).(*vm.PersistentMap)
			dataM = dataM.Assoc(tagKey, v).(*vm.PersistentMap)
		case vm.String:
			assoc(tagKey, v)
		default:
			return vm.NIL, NewReaderError(r, "unsupported meta form")
		}
		ch, err := r.eatWhitespace()
		if err != nil {
			return vm.NIL, NewReaderError(r, "reading meta")
		}
		if ch != '^' {
			break
		}
		_, err = r.next()
		if err != nil {
			return vm.NIL, NewReaderError(r, "reading meta")
		}
	}
	err = r.unread()
	if err != nil {
		return vm.NIL, NewReaderError(r, "reading meta")
	}
	form, err := r.Read()
	if err != nil {
		return vm.NIL, NewReaderError(r, "reading meta")
	}
	if r.data {
		// Attach to the value where the runtime supports metadata. Data
		// attaches dataM, in which a bare-symbol tag stays a symbol as in
		// Clojure; code reading emits a (with-meta ...) form, so m quotes the
		// tag to keep it a datum when that form is evaluated.
		//
		// A target that cannot carry metadata (vm.Symbol is a plain string)
		// deliberately falls through to the wrapper form below rather than
		// reading as itself: returning the bare form would drop the metadata
		// silently, while the wrapper keeps it for whoever consumes the data.
		if im, ok := form.(vm.IMeta); ok {
			return im.WithMeta(dataM), nil
		}
	}
	return vm.NewList([]vm.Value{vm.Symbol("with-meta"), form, m}), nil
}

func readSymbolicValue(r *LispReader, _ rune) (vm.Value, error) {
	ch, err := r.next()
	if err != nil {
		return vm.NIL, NewReaderError(r, "reading symbolic value")
	}
	token, err := readToken(r, ch)
	if err != nil {
		return vm.NIL, NewReaderError(r, "reading symbolic value")
	}
	s := string(token.(vm.Symbol))
	switch s {
	case "Inf":
		return vm.Float(math.Inf(1)), nil
	case "-Inf":
		return vm.Float(math.Inf(-1)), nil
	case "NaN":
		return vm.Float(math.NaN()), nil
	default:
		return vm.NIL, NewReaderError(r, fmt.Sprintf("unknown symbolic value: ##%s", s))
	}
}

func readHashMacro(r *LispReader, _ rune) (vm.Value, error) {
	ch, err := r.next()
	if err != nil {
		return vm.NIL, NewReaderError(r, "reading hash macro")
	}
	macro, ok := hashMacros[ch]
	if ok {
		return macro(r, ch)
	}
	// Tagged literal: #tag value (e.g. #uuid "...")
	if isLetter(ch) {
		return readTaggedLiteral(r, ch)
	}
	return vm.NIL, NewReaderError(r, "invalid hash macro")
}

func isLetter(ch rune) bool {
	return (ch >= 'a' && ch <= 'z') || (ch >= 'A' && ch <= 'Z')
}

func taggedLiteralError(r *LispReader, tag string, err error) error {
	message := fmt.Sprintf("reading tagged literal #%s", tag)
	if isErrorEOF(err) {
		return NewReaderError(r, message+": unexpected EOF").Wrap(err)
	}
	return NewReaderError(r, message).Wrap(err)
}

// lookupRawTaggedReader reports the raw reader that owns tag: an explicit Go
// registration, else a raw *data-readers* entry such as the default #go. A raw
// reader consumes source text, so this runs before the form is read, on both
// the read and the skip path. braceOnly is the entry's skip rule. A malformed
// *data-readers* is reported, as the read path treats it as fatal.
func (r *LispReader) lookupRawTaggedReader(tag string) (reader TaggedRawReader, raw, braceOnly bool, err error) {
	if registered, ok := r.taggedReaders.lookup(tag); ok {
		return registered.raw, registered.raw != nil, false, nil
	}
	if r.dataReaderResolver == nil {
		return nil, false, false, nil
	}
	entry, err := r.dataReaderResolver.rawEntry(tag)
	if err != nil || entry == nil {
		return nil, false, false, err
	}
	return entry.read, true, entry.braceOnly, nil
}

func readTaggedLiteral(r *LispReader, firstCh rune) (vm.Value, error) {
	tag, err := readToken(r, firstCh)
	if err != nil {
		return vm.NIL, NewReaderError(r, "reading tagged literal tag").Wrap(err)
	}
	tagStr := tag.String()
	// A raw reader consumes source text, so it is found before the form is
	// read: an explicit registration, else a raw *data-readers* entry.
	raw, _, _, err := r.lookupRawTaggedReader(tagStr)
	if err != nil {
		return vm.NIL, taggedLiteralError(r, tagStr, err)
	}
	if raw != nil {
		value, err := raw(taggedRawInput{reader: r})
		if err != nil {
			return vm.NIL, taggedLiteralError(r, tagStr, err)
		}
		return value, nil
	}
	form, err := r.ReadSkipNoValue()
	if err != nil {
		return vm.NIL, taggedLiteralError(r, tagStr, err)
	}
	// An embedder's explicit Go registry comes first, then the tag policy.
	if registered, ok := r.taggedReaders.lookup(tagStr); ok && registered.data != nil {
		value, err := registered.data(form)
		if err != nil {
			return vm.NIL, taggedLiteralError(r, tagStr, err)
		}
		return value, nil
	}
	if r.dataReaderResolver != nil {
		value, handled, err := r.dataReaderResolver.resolve(vm.Symbol(tagStr), form)
		if err != nil {
			return vm.NIL, taggedLiteralError(r, tagStr, err)
		}
		if handled {
			return value, nil
		}
	}
	// No policy available: only the built-in tags read.
	value, err := rt.CoreReadBuiltinTagged(vm.Symbol(tagStr), form)
	if err != nil {
		return vm.NIL, taggedLiteralError(r, tagStr, err)
	}
	if value == vm.NIL {
		return vm.NIL, NewReaderError(r, fmt.Sprintf("No reader function for tag %s", tagStr))
	}
	return value, nil
}

func unmatchedDelimReader(ru rune) readerFunc {
	return func(r *LispReader, _ rune) (vm.Value, error) {
		return nil, NewReaderError(r, fmt.Sprintf("unmatched delimiter %c", ru))
	}
}

func isWhitespace(r rune) bool {
	return unicode.IsSpace(r) || r == ','
}

func isDigit(r rune) bool {
	return unicode.IsDigit(r)
}

func isTerminatingMacro(r rune) bool {
	return r != '#' && r != '\'' && r != '%' && isMacro(r)
}

// IsTokenBoundary reports whether r ends a symbol token the way the reader's
// tokenizer does everywhere it scans one (readSymbol, readString escapes,
// readRegex, etc.): whitespace (isWhitespace treats ',' as whitespace too)
// or a terminating macro character. Exported so pkg/complete's REPL
// completer can backscan a line for a completion prefix using the exact same
// boundary rule as the reader, instead of a hand-rolled approximation that
// can drift from it.
func IsTokenBoundary(r rune) bool {
	return isWhitespace(r) || isTerminatingMacro(r)
}

func isMacro(r rune) bool {
	_, ok := macros[r]
	return ok
}

type readerFunc func(*LispReader, rune) (vm.Value, error)

var macros map[rune]readerFunc
var hashMacros map[rune]readerFunc

// readerInit must be called in compiler package init before everything else !
func readerInit() {
	macros = map[rune]readerFunc{
		'(':  readList,
		')':  unmatchedDelimReader(')'),
		'[':  readVector,
		']':  unmatchedDelimReader(']'),
		'{':  readMap,
		'}':  unmatchedDelimReader('}'),
		'"':  readString,
		'\\': readChar,
		'\'': readQuote,
		'@':  readDeref,
		'`':  readSyntaxQuote,
		'~':  readUnquote,
		';':  readLineComment,
		'#':  readHashMacro,
		'^':  readMeta,
	}

	hashMacros = map[rune]readerFunc{
		'\'': readVarQuote,
		'_':  readFormComment,
		'(':  readShortFn,
		'{':  readSet,
		'"':  readRegex,
		'?':  readConditional,
		'#':  readSymbolicValue,
	}
}

func readLineComment(r *LispReader, _ rune) (vm.Value, error) {
	for {
		ch, err := r.next()
		if err == io.EOF || ch == '\n' || ch == '\r' {
			return vm.VOID, nil
		}
		if err != nil {
			return vm.NIL, NewReaderError(r, "unexpected error while reading line comment").Wrap(err)
		}
	}
}
func readFormComment(r *LispReader, _ rune) (vm.Value, error) {
	// Read() surfaces a line comment (or a nested #_ discard) as VOID; those
	// are not forms, so `#_ ;; note<newline> (form)` must keep reading until
	// an actual form has been discarded — otherwise the comment is what gets
	// dropped and the supposedly-discarded form survives. Matches Clojure,
	// where #_ skips whitespace and comments before the form it discards.
	for {
		v, err := r.Read()
		if errors.IsCausedBy(err, io.EOF) {
			return vm.NIL, err
		}
		if err != nil || v.Type() != vm.VoidType {
			return vm.VOID, nil
		}
	}
}
