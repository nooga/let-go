/*
 * Copyright (c) 2026 let-go contributors; see CONTRIBUTORS.
 * SPDX-License-Identifier: MIT
 */

package vm

// preparedCallPool hands PreparedCall records back out after they are
// released. It is a list and not a stack discipline: a callee can park its
// goroutine, so records come back in a different order than they went out.
//
// It has no lock. Only a build whose goroutines share one thread may use it;
// see invoke_prepared_tinygo.go.
type preparedCallPool struct {
	free []*PreparedCall
}

func (pl *preparedCallPool) acquire() *PreparedCall {
	if n := len(pl.free); n > 0 {
		p := pl.free[n-1]
		pl.free[n-1] = nil
		pl.free = pl.free[:n-1]
		return p
	}
	return new(PreparedCall)
}

// release returns p's frame to the frame pool and p to this pool. p is
// cleared so a parked record keeps no function, context or frame alive.
func (pl *preparedCallPool) release(p *PreparedCall) {
	p.Release()
	*p = PreparedCall{}
	pl.free = append(pl.free, p)
}
