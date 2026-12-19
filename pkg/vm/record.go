/*
 * Copyright (c) 2021-2026 Marcin Gasperowicz <xnooga@gmail.com>
 * SPDX-License-Identifier: MIT
 */

package vm

import (
	"fmt"
	"strings"
)

// RecordType is a dynamically-created ValueType for a defrecord.
// Each defrecord call creates a unique RecordType instance.
type RecordType struct {
	ns       string // defining namespace; empty for types no defrecord made
	typeName string
	fields   []Keyword       // ordered field names
	fieldIdx map[Keyword]int // field name → index for O(1) access
}

func NewRecordType(name string, fields []Keyword) *RecordType {
	idx := make(map[Keyword]int, len(fields))
	for i, f := range fields {
		idx[f] = i
	}
	return &RecordType{typeName: name, fields: fields, fieldIdx: idx}
}

func (t *RecordType) String() string    { return t.Name() }
func (t *RecordType) Type() ValueType   { return TypeType }
func (t *RecordType) Unbox() any        { return t }
func (t *RecordType) Name() string      { return t.typeName }
func (t *RecordType) Fields() []Keyword { return t.fields }

// NS returns the namespace whose defrecord made the type, or "" for a type
// made outside defrecord.
func (t *RecordType) NS() string { return t.ns }

func (t *RecordType) Box(bare any) (Value, error) {
	return NIL, NewTypeError(bare, "can't be boxed as", t)
}

// Record is a value created by defrecord.
// Fixed fields are stored in a flat array for O(1) access.
// Extra keys (from assoc) go into an overflow map.
// All map operations work — seq, keys, count include both fixed and extra fields.
type Record struct {
	rtype  *RecordType
	fields []Value        // fixed fields, indexed by RecordType.fieldIdx
	extra  *PersistentMap // overflow for assoc'd keys not in the record definition
	meta   Value
	origin any // original Go struct for fast roundtrip (nil if mutated)
}

func NewRecord(rtype *RecordType, data *PersistentMap) *Record {
	r := &Record{
		rtype:  rtype,
		fields: make([]Value, len(rtype.fields)),
		extra:  EmptyPersistentMap,
	}
	// Extract fixed fields from the map
	for i, kw := range rtype.fields {
		v := data.ValueAt(kw)
		if v != NIL {
			r.fields[i] = v
		}
	}
	// Anything not a fixed field goes to extra
	s := data.Seq()
	for s != nil && s != EmptyList {
		key, val, ok := MapEntryKV(s.First())
		if !ok {
			s = s.Next()
			continue
		}
		if kw, ok := key.(Keyword); ok {
			if _, isField := rtype.fieldIdx[kw]; isField {
				s = s.Next()
				continue
			}
		}
		r.extra = r.extra.Assoc(key, val).(*PersistentMap)
		s = s.Next()
	}
	return r
}

// --- Value interface ---

func (r *Record) Type() ValueType { return r.rtype }
func (r *Record) Unbox() any {
	if r.origin != nil {
		return r.origin
	}
	return r
}

// Origin returns the original Go struct if this Record was created from one, or nil.
func (r *Record) Origin() any { return r.origin }

func (r *Record) String() string {
	b := &strings.Builder{}
	b.WriteString("#")
	b.WriteString(r.rtype.typeName)
	b.WriteString("{")
	first := true
	// Print fixed fields in definition order
	for i, kw := range r.rtype.fields {
		if !first {
			b.WriteString(", ")
		}
		b.WriteRune(':')
		b.WriteString(string(kw))
		b.WriteRune(' ')
		v := r.fields[i]
		if v == nil {
			b.WriteString("nil")
		} else {
			b.WriteString(v.String())
		}
		first = false
	}
	// Print extra fields
	s := r.extra.Seq()
	for s != nil && s != EmptyList {
		key, val, ok := MapEntryKV(s.First())
		if !ok {
			s = s.Next()
			continue
		}
		if !first {
			b.WriteString(", ")
		}
		b.WriteString(key.String())
		b.WriteRune(' ')
		b.WriteString(val.String())
		first = false
		s = s.Next()
	}
	b.WriteString("}")
	return b.String()
}

// --- Hashable ---

func (r *Record) Hash() uint32 {
	// Combine field hashes + extra map hash
	var h uint32
	for i, v := range r.fields {
		if v != nil {
			h += hashValue(r.rtype.fields[i]) ^ hashValue(v)
		}
	}
	h += r.extra.Hash()
	return mixFinish(h)
}

// --- Equals ---

func (r *Record) Equals(other Value) bool {
	o, ok := other.(*Record)
	if !ok {
		return false
	}
	if r.rtype != o.rtype {
		return false
	}
	for i := range r.fields {
		rv, ov := r.fields[i], o.fields[i]
		if rv == nil && ov == nil {
			continue
		}
		if rv == nil || ov == nil {
			return false
		}
		if !valueEquiv(rv, ov) {
			return false
		}
	}
	return r.extra.Equals(o.extra)
}

// --- IMeta ---

func (r *Record) Meta() Value {
	if r.meta == nil {
		return NIL
	}
	return r.meta
}

func (r *Record) WithMeta(m Value) Value {
	return &Record{rtype: r.rtype, fields: r.fields, extra: r.extra, meta: m, origin: r.origin}
}

// --- Lookup (get, keyword access) ---

func (r *Record) ValueAt(key Value) Value {
	return r.ValueAtOr(key, NIL)
}

func (r *Record) ValueAtOr(key Value, notFound Value) Value {
	// Fast path: keyword field access
	if kw, ok := key.(Keyword); ok {
		if idx, ok := r.rtype.fieldIdx[kw]; ok {
			v := r.fields[idx]
			if v == nil {
				return notFound
			}
			return v
		}
	}
	// Fallback: check extra map
	return r.extra.ValueAtOr(key, notFound)
}

// ValueAtKeyword is a box-free fast path for keyword-based record access.
func (r *Record) ValueAtKeyword(k Keyword) Value {
	return r.ValueAtKeywordOr(k, NIL)
}

func (r *Record) ValueAtKeywordOr(k Keyword, notFound Value) Value {
	if idx, ok := r.rtype.fieldIdx[k]; ok {
		v := r.fields[idx]
		if v == nil {
			return notFound
		}
		return v
	}
	// r.extra is a concrete *PersistentMap (record.go:46), which implements the
	// box-free path directly — no interface assertion needed.
	return r.extra.ValueAtKeywordOr(k, notFound)
}

// --- Associative ---

func (r *Record) Assoc(key Value, val Value) Associative {
	// If it's a fixed field, update the fields array
	if kw, ok := key.(Keyword); ok {
		if idx, ok := r.rtype.fieldIdx[kw]; ok {
			newFields := make([]Value, len(r.fields))
			copy(newFields, r.fields)
			newFields[idx] = val
			return &Record{rtype: r.rtype, fields: newFields, extra: r.extra, meta: r.meta}
		}
	}
	// Otherwise, add to extra
	return &Record{rtype: r.rtype, fields: r.fields, extra: r.extra.Assoc(key, val).(*PersistentMap), meta: r.meta}
}

func (r *Record) Dissoc(key Value) Associative {
	if kw, ok := key.(Keyword); ok {
		if _, ok := r.rtype.fieldIdx[kw]; ok {
			m := r.extra
			for i, field := range r.rtype.fields {
				if field == kw {
					continue
				}
				v := r.fields[i]
				if v == nil {
					v = NIL
				}
				m = m.Assoc(field, v).(*PersistentMap)
			}
			// Without a field it is no longer a record; the plain map keeps
			// the record's metadata, as in Clojure.
			if r.meta != nil {
				return m.WithMeta(r.meta).(*PersistentMap)
			}
			return m
		}
	}
	return &Record{rtype: r.rtype, fields: r.fields, extra: r.extra.Dissoc(key).(*PersistentMap), meta: r.meta}
}

// --- Collection ---

func (r *Record) Count() Value { return MakeInt(r.RawCount()) }
func (r *Record) RawCount() int {
	n := r.extra.RawCount()
	for _, v := range r.fields {
		if v != nil {
			n++
		}
	}
	return n
}

func (r *Record) Empty() Collection {
	return &Record{rtype: r.rtype, fields: make([]Value, len(r.rtype.fields)), extra: EmptyPersistentMap}
}

// Conj adds a [k v] pair, given as a map entry or a two-element vector, or
// every entry of a map, as PersistentMap.Conj does. Anything else, such as a
// set or a string, leaves the record as it is: only a vector is a pair, so a
// two-element set must not become a key and a value.
func (r *Record) Conj(value Value) Collection {
	if k, v, ok := conjPair(value); ok {
		return r.Assoc(k, v).(Collection)
	}
	if isMapValue(value) {
		var result Collection = r
		for s := value.(Sequable).Seq(); s != nil && s != EmptyList; s = s.Next() {
			result = result.Conj(s.First())
		}
		return result
	}
	return r
}

// --- Keyed ---

func (r *Record) Contains(key Value) Boolean {
	if kw, ok := key.(Keyword); ok {
		if idx, ok := r.rtype.fieldIdx[kw]; ok {
			if r.fields[idx] != nil {
				return TRUE
			}
			return FALSE
		}
	}
	return r.extra.Contains(key)
}

// --- Sequable ---

// Seq returns all entries — fixed fields first (in definition order), then extras.
func (r *Record) Seq() Seq {
	if r.RawCount() == 0 {
		return EmptyList
	}
	var entries []Value
	for i, kw := range r.rtype.fields {
		if r.fields[i] != nil {
			entries = append(entries, MapEntry{Key: kw, Value: r.fields[i]})
		}
	}
	// Append extra entries
	s := r.extra.Seq()
	for s != nil && s != EmptyList {
		entries = append(entries, s.First())
		s = s.Next()
	}
	if len(entries) == 0 {
		return EmptyList
	}
	result, _ := ListType.Box(entries)
	return result.(*List)
}

// --- Fn (record as function, like maps) ---

func (r *Record) Arity() int { return -1 }

func (r *Record) Invoke(args []Value) (Value, error) {
	if len(args) < 1 || len(args) > 2 {
		return NIL, fmt.Errorf("wrong number of arguments %d", len(args))
	}
	if len(args) == 1 {
		return r.ValueAt(args[0]), nil
	}
	return r.ValueAtOr(args[0], args[1]), nil
}

// --- Receiver (interop .field access) ---

func (r *Record) InvokeMethod(name Symbol, args []Value) (Value, error) {
	kw := Keyword(name)
	v := r.ValueAt(kw)
	if v != NIL {
		return v, nil
	}
	return NIL, fmt.Errorf("no method %s on record %s", name, r.rtype.typeName)
}

// FixedFields returns the fixed field values.
func (r *Record) FixedFields() []Value { return r.fields }

// Extra returns the overflow map.
func (r *Record) Extra() *PersistentMap { return r.extra }

// TypeName returns the record type name.
func (t *RecordType) TypeName() string { return t.typeName }

// --- RecordType accessor ---

func (r *Record) RecordType() *RecordType {
	return r.rtype
}
