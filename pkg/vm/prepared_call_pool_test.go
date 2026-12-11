/*
 * Copyright (c) 2026 let-go contributors; see CONTRIBUTORS.
 * SPDX-License-Identifier: MIT
 */

package vm

import "testing"

// A released record is handed out again, cleared, and records that are still
// out are never handed to a second caller, whatever order they come back in.
func TestPreparedCallPoolReusesReleasedRecords(t *testing.T) {
	var pl preparedCallPool
	a := pl.acquire()
	b := pl.acquire()
	if a == b {
		t.Fatal("two acquires with nothing released returned the same record")
	}

	// a goes back first although it was acquired first: a parked callee's
	// record outlives one acquired after it.
	a.constsc, a.stackLen = 7, 9
	pl.release(a)
	c := pl.acquire()
	if c != a {
		t.Error("an acquire after a release did not reuse the released record")
	}
	if c.constsc != 0 || c.stackLen != 0 || c.fn != nil || c.ec != nil || c.frame != nil || c.args != nil || c.closedOvers != nil {
		t.Errorf("a reused record was not cleared: %+v", *c)
	}
	if d := pl.acquire(); d == b || d == c {
		t.Error("an acquire returned a record that is still out")
	}

	pl.release(b)
	pl.release(c)
	if len(pl.free) != 2 {
		t.Errorf("pool holds %d records after two releases, want 2", len(pl.free))
	}
}
