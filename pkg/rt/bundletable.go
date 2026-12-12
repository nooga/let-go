/*
 * Copyright (c) 2026 let-go contributors; see CONTRIBUTORS.
 * SPDX-License-Identifier: MIT
 */

package rt

import (
	"fmt"

	"github.com/nooga/let-go/pkg/bytecode"
	"github.com/nooga/let-go/pkg/vm"
)

// bundleEntry is a namespace a loaded bundle left undecoded: the unit that
// holds it and the name the bundle encoded it under, which differs from the
// table's canonical key for an aliased namespace (clojure.zip for zip).
type bundleEntry struct {
	unit    *bytecode.ExecUnit
	encoded string
}

// bundleTable maps the canonical name of each namespace a loaded bundle left
// undecoded to its entry, until something requires the namespace. Guarded by
// nsMu.
var bundleTable = map[string]bundleEntry{}

// RegisterBundleNamespaces records names, as the bundle encoded them, as
// deferred namespaces of unit: each is registered and marked needs-load, so
// its first lookup materializes and runs its chunk, whatever namespace loader
// is installed or none. The caller leaves out namespaces that were loaded
// before the bundle was decoded (decoding registers every namespace it
// references, so the registry cannot tell them apart afterwards).
func RegisterBundleNamespaces(unit *bytecode.ExecUnit, names []string) {
	for _, encoded := range names {
		name := resolveNSAlias(encoded)
		DefNSBare(name)
		nsMu.Lock()
		bundleTable[name] = bundleEntry{unit: unit, encoded: encoded}
		nsNeedsLoad[name] = true
		nsMu.Unlock()
	}
}

// forgetBundleNamespace drops a pending bundle entry for name and its
// needs-load mark: a newer load is defining the namespace, and a later
// require must not replay the older copy over it.
func forgetBundleNamespace(name string) {
	nsMu.Lock()
	if _, ok := bundleTable[name]; ok {
		delete(bundleTable, name)
		delete(nsNeedsLoad, name)
	}
	nsMu.Unlock()
}

func bundleTableHas(name string) bool {
	nsMu.RLock()
	defer nsMu.RUnlock()
	_, ok := bundleTable[name]
	return ok
}

// loadFromBundleTable materializes and runs name's chunk from the bundle that
// deferred it. ok is false when no bundle holds name. A failure keeps the
// entry and the needs-load mark so a later require retries.
func loadFromBundleTable(name string) (ns *vm.Namespace, ok bool, err error) {
	nsMu.RLock()
	entry, ok := bundleTable[name]
	nsMu.RUnlock()
	if !ok {
		return nil, false, nil
	}
	// The chunk's ns form looks the namespace up again; clearing the mark
	// first keeps that lookup from loading it a second time.
	nsMu.Lock()
	delete(nsNeedsLoad, name)
	nsMu.Unlock()
	chunk, err := entry.unit.NSChunk(entry.encoded)
	if err == nil && chunk == nil {
		err = fmt.Errorf("bundle has no chunk for namespace %s", entry.encoded)
	}
	if err == nil {
		err = runUnitChunkKeepingNS(entry.unit, chunk)
	}
	if err != nil {
		nsMu.Lock()
		nsNeedsLoad[name] = true
		nsMu.Unlock()
		return nil, true, err
	}
	ns = LookupNS(name)
	if ns != nil {
		ApplyGoOverrides(ns)
	}
	nsMu.Lock()
	delete(bundleTable, name)
	nsMu.Unlock()
	return ns, true, nil
}

// runUnitChunkKeepingNS runs a chunk under its unit's type scope and puts
// *ns* back afterwards, since the chunk's ns form moves it.
func runUnitChunkKeepingNS(unit *bytecode.ExecUnit, c *vm.CodeChunk) error {
	saved := CurrentNS.Deref()
	defer CurrentNS.SetRoot(saved)
	return runUnitChunk(unit, c)
}
