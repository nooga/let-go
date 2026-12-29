/*
 * Copyright (c) 2026 let-go contributors
 * SPDX-License-Identifier: MIT
 */

package vm

import (
	"testing"
)

type boxFieldInner struct{ Promoted int }

type boxFieldOuter struct {
	*boxFieldInner
	Name   string
	Next   *boxFieldOuter
	hidden string
}

func TestBoxedFieldLookup(t *testing.T) {
	const dflt = Int(-1)
	outer := boxFieldOuter{Name: "a", hidden: "h"}
	withInner := boxFieldOuter{boxFieldInner: &boxFieldInner{Promoted: 7}}
	ptr := &outer

	for _, tc := range []struct {
		name  string
		value any
		field string
		want  Value
	}{
		{"struct", outer, "Name", String("a")},
		{"pointer", ptr, "Name", String("a")},
		{"pointer to pointer", &ptr, "Name", String("a")},
		{"nil field", ptr, "Next", NIL},
		{"promoted field", &withInner, "Promoted", Int(7)},
		{"promoted from a nil pointer", ptr, "Promoted", dflt},
		{"missing field", ptr, "Missing", dflt},
		{"unexported field", ptr, "hidden", dflt},
		{"nil pointer", (*boxFieldOuter)(nil), "Name", dflt},
		{"not a struct", []string{"a"}, "Name", dflt},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := NewBoxed(tc.value).ValueAtOr(String(tc.field), dflt); got != tc.want {
				t.Errorf("ValueAtOr(%q) = %v, want %v", tc.field, got, tc.want)
			}
		})
	}
}
