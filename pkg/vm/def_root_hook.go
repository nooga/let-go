/*
 * Copyright (c) 2026 let-go contributors; see CONTRIBUTORS.
 * SPDX-License-Identifier: MIT
 */

package vm

// DefRootHook, when set, sees each root write OP_SET_VAR makes (a def, or a
// set! with no binding in scope) and returns the value to store instead.
// pkg/rt sets it when a lowered package registers Go overrides (gogen_ir), so
// that a namespace's own def of an overridden fn binds the native fn while
// its chunk runs (#1183). Nil otherwise, so untagged builds pay one nil check.
// Set it only from init, before any code runs.
var DefRootHook func(v *Var, val Value) Value
