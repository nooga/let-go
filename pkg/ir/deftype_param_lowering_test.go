/*
 * Copyright (c) 2026 Norman Nunley, Jr <nnunley@gmail.com>
 * Part of the let-go project; see CONTRIBUTORS for full list of authors.
 * SPDX-License-Identifier: MIT
 */

package ir_test

import (
	"strings"
	"testing"

	"github.com/nooga/let-go/pkg/vm"
)

// A param read only through a field unique to one deftype lowers to *T. Its
// callers guard unproven args (a record with the same field, nil) and fall
// back to the trampoline; a fn returning *T can be called directly; a read of
// a field the deftype lacks, or one after a branch that rebinds the receiver,
// makes its fn fall back. The whole namespace must type-check.
func TestDeftypeParamLoweringTypeChecks(t *testing.T) {
	ensureLoader()

	v := runLispExpr(t, `
      (ns dfpt)
      (deftype Pt3 [px py])
      (defrecord R [px])
      (defn get-px [p] (. p px))
      (defn caller [x] (get-px x))
      (defn caller-nil [] (get-px nil))
      (defn mk2 [] (->Pt3 1 2))
      (defn use-mk [] (mk2))
      (defn unowned [p] (if (. p px) (. p px) (. p zz)))
      (defn rebound [p c] (let [q (if c p nil)] (. q py)))
      (ns user)
      (ir.passes.pipeline/lower-ns-to-go "dfpt" (quote dfpt)
        (quote [(deftype Pt3 [px py])
          (defrecord R [px])
          (defn get-px [p] (. p px))
          (defn caller [x] (get-px x))
          (defn caller-nil [] (get-px nil))
          (defn mk2 [] (->Pt3 1 2))
          (defn use-mk [] (mk2))
          (defn unowned [p] (if (. p px) (. p px) (. p zz)))
          (defn rebound [p c] (let [q (if c p nil)] (. q py)))]))`)
	s, ok := v.(vm.String)
	if !ok {
		t.Fatalf("expected rendered Go source string, got %T", v)
	}
	src := string(s)
	if err := typeCheckGoSource(src); err != nil {
		t.Fatalf("lowered namespace does not type-check: %v\n--- go ---\n%s", err, src)
	}
	for _, want := range []string{
		"func GetPx(ec *vm.ExecContext, arg0 *Pt3)",
		"vm.Value(arg0).(*Pt3)",
		"func UseMk(",
	} {
		if !strings.Contains(src, want) {
			t.Errorf("missing %q\n--- go ---\n%s", want, src)
		}
	}
	for _, unwanted := range []string{"func Unowned(", "func Rebound("} {
		if strings.Contains(src, unwanted) {
			t.Errorf("%q should have fallen back\n--- go ---\n%s", unwanted, src)
		}
	}
}

// A *T param names a type only its own package can see, so the fn stays out
// of the cross-package registry and a caller in another package trampolines.
func TestCrossPackageDeftypeParamTrampolines(t *testing.T) {
	ensureLoader()

	v := runLispExpr(t, `
      (ns dpa)
      (deftype Pt3 [px py])
      (defn get-px [p] (. p px))
      (ns dpb)
      (defn use-x [x] (dpa/get-px x))
      (ns user)
      (nth (ir.passes.pipeline/lower-all-ns-to-go
             [["dpa" (quote dpa) [(quote (deftype Pt3 [px py])) (quote (defn get-px [p] (. p px)))] "ex/dpa"]
              ["dpb" (quote dpb) [(quote (defn use-x [x] (dpa/get-px x)))] "ex/dpb"]]) 1)`)
	s, ok := v.(vm.String)
	if !ok {
		t.Fatalf("expected dpb source string, got %T", v)
	}
	src := string(s)
	if strings.Contains(src, "Pt3") {
		t.Fatalf("package dpb must not name dpa's deftype\n--- go ---\n%s", src)
	}
	if !strings.Contains(src, "CachedVarFnEC(ec, &__v_dpa_get_px") {
		t.Fatalf("expected the call to trampoline through dpa/get-px\n--- go ---\n%s", src)
	}
}
