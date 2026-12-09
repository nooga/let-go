/*
 * Copyright (c) 2026 Norman Nunley, Jr <nnunley@gmail.com>
 * Part of the let-go project; see CONTRIBUTORS for full list of authors.
 * SPDX-License-Identifier: MIT
 */

// check-generated's default mode exits non-zero when committed generator-input
// provenance is stale. It does not compare generated output bytes. The
// -needs-generation query additionally checks output readiness, while the
// Makefile's `check-generated` target performs full regeneration comparisons.
// Content-based input checks are reliable across git/jj checkouts.
//
// With -write-manifest it rewrites pkg/rt/generated.manifest from the sources
// on disk, which `make generate` does after regenerating.
package main

import (
	"flag"
	"fmt"
	"os"

	"github.com/nooga/let-go/pkg/genmanifest"
)

func main() {
	writeManifest := flag.Bool("write-manifest", false,
		"write input provenance and file-output readiness to pkg/rt/generated.manifest, then exit")
	staleList := flag.Bool("stale", false, "print outputs with stale input hashes (one per line) and exit")
	needsGeneration := flag.Bool("needs-generation", false,
		"print outputs with stale inputs or missing/incomplete generated files and exit")
	goTool := flag.String("go", "", "Go executable used to resolve generator dependencies")
	flag.Parse()
	if *goTool != "" {
		if err := os.Setenv("LETGO_GO", *goTool); err != nil {
			fmt.Fprintf(os.Stderr, "check-generated: set Go tool: %v\n", err)
			os.Exit(2)
		}
	}

	root, err := genmanifest.FindRepoRoot(".")
	if err != nil {
		fmt.Fprintf(os.Stderr, "check-generated: %v\n", err)
		os.Exit(2)
	}

	// Manifest write mode: write the dependency manifest and exit.
	if *writeManifest {
		if err := genmanifest.WriteDepManifest(root); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		return
	}

	// Stale outputs mode: print stale generated outputs and exit.
	if *staleList || *needsGeneration {
		var stale []string
		if *needsGeneration {
			stale, err = genmanifest.StaleOutputs(root)
		} else {
			stale, err = genmanifest.StaleInputOutputs(root)
		}
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		for _, s := range stale {
			fmt.Println(s)
		}
		// -stale is a gate: stale inputs fail it. -needs-generation is a query
		// consumed by generate.lg: a stale list is a successful result, while a
		// non-zero exit unambiguously means the query itself failed.
		if *staleList && len(stale) > 0 {
			os.Exit(1)
		}
		return
	}

	if err := genmanifest.Check(root); err != nil {
		fmt.Fprintf(os.Stderr, "check-generated: %v\n", err)
		os.Exit(1)
	}
	fmt.Println("check-generated: OK — generator input provenance matches the committed manifest.")
}
