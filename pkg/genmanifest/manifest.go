/*
 * Copyright (c) 2026 Norman Nunley, Jr <nnunley@gmail.com>
 * Part of the let-go project; see CONTRIBUTORS for full list of authors.
 * SPDX-License-Identifier: MIT
 */

// Package genmanifest tracks generator-input provenance and determines which
// declared outputs need regeneration. Input digests prove that generator inputs
// match the committed manifest; they do not, by themselves, prove output-byte
// equality. StaleOutputs adds structural readiness checks for generated files.
//
// Why content hashing and not mtimes: the Makefile's make-prereq and
// `check-*-fresh` targets compare modification times, which are
// unreliable after a `git`/`jj` checkout — VCS tools write arbitrary
// mtimes, so an out-of-date bundle can look "newer" than the sources
// that should have rebuilt it. This package hashes the *content* of
// every generator input and records each hash in the committed dependency
// manifest (pkg/rt/generated.manifest). A recorded hash that no longer matches
// its input means someone edited a source without running `make generate` —
// caught deterministically, checkout-independent.
package genmanifest

import (
	"bufio"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
)

// Remediation is the one-line fix shown whenever the manifest is stale.
const Remediation = "Run `make generate` to regenerate the bundle + lowered Go tree and refresh the manifest."

// sourceRoots are the directories whose contents feed lgbgen. Editing
// anything under these means both the .lgb bundle and the lowered Go
// tree must be regenerated. Mirrors the Makefile's CORE-LG-FILES +
// LGBGEN-SOURCES.
var sourceSpecs = []struct {
	dir string
	ext string
}{
	{"pkg/rt/core", ".lg"},
	{"cmd/lgbgen", ".go"},
	{"cmd/lginterop", ".go"},
	{"pkg/rt/builtins", ".go"},
}

// sourceFiles are single-file generator inputs that live outside the swept
// roots. pkg/rt/native_prims.go carries the //lg:native annotations that
// cmd/lginterop -primitives compiles into zz_primitives_generated.go, so an
// annotation edit there must trip staleness like any other source edit.
var sourceFiles = []string{
	"pkg/rt/native_prims.go",
}

// generatedMarker matches the conventional line that flags a Go file as
// machine-generated (https://pkg.go.dev/cmd/go#hdr-Generate_Go_files).
// Recognizes both line comments (// Code generated...) and block comment lines (* Code generated...).
var generatedMarker = regexp.MustCompile(`(?:^//|^\s*\*)\s+Code generated .* DO NOT EDIT\.`)

// isGenerated reports whether a Go file carries the standard
// generated-code marker before its package clause.
//
// Some generated Go lives under a source root: cmd/lgbgen emits the
// gitignored gogen_ir wireup (cmd/lgbgen/main_gogen_ir.go) there. That
// file is a build artifact — absent on a clean checkout, present only
// after a generation run (see the Makefile's check-generated note: the
// gogen_ir wireup files are "NOT committed ... a build artifact"). The
// Makefile's `find cmd/lgbgen -name '*.go'` prerequisite sweeps it in
// too, but for an mtime prereq that is harmless. Here it is not: the
// digest is committed, so folding in a file whose presence depends on
// local build state breaks the "checkout-independent" guarantee and
// makes a pre-regeneration check disagree with a post-regeneration one.
func isGenerated(path string) (bool, error) {
	f, err := os.Open(path)
	if err != nil {
		return false, err
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := sc.Text()
		if strings.HasPrefix(line, "package ") {
			return false, nil // marker must precede the package clause
		}
		if generatedMarker.MatchString(line) {
			return true, nil
		}
	}
	return false, sc.Err()
}

// SourceFiles returns the sorted list of generator-input files,
// expressed as slash-separated paths relative to repoRoot. Generated Go
// (see isGenerated) is excluded: it is build output, not source.
func SourceFiles(repoRoot string) ([]string, error) {
	var files []string
	for _, spec := range sourceSpecs {
		root := filepath.Join(repoRoot, spec.dir)
		if _, err := os.Stat(root); err != nil {
			return nil, fmt.Errorf("stat %s: %w", spec.dir, err)
		}
		err := filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() || !strings.HasSuffix(path, spec.ext) {
				return nil
			}
			if spec.ext == ".go" {
				gen, err := isGenerated(path)
				if err != nil {
					return err
				}
				if gen {
					return nil
				}
			}
			rel, err := filepath.Rel(repoRoot, path)
			if err != nil {
				return err
			}
			files = append(files, filepath.ToSlash(rel))
			return nil
		})
		if err != nil {
			return nil, fmt.Errorf("walk %s: %w", spec.dir, err)
		}
	}
	for _, rel := range sourceFiles {
		if _, err := os.Stat(filepath.Join(repoRoot, rel)); err != nil {
			return nil, fmt.Errorf("stat %s: %w", rel, err)
		}
		files = append(files, rel)
	}
	sort.Strings(files)
	return files, nil
}

// FindRepoRoot walks up from start until it finds a directory
// containing go.mod, returning that directory. Used so the staleness
// test and CLI work regardless of the current working directory.
func FindRepoRoot(start string) (string, error) {
	dir, err := filepath.Abs(start)
	if err != nil {
		return "", err
	}
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return dir, nil
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return "", fmt.Errorf("go.mod not found above %s", start)
		}
		dir = parent
	}
}

// Check reports whether the committed dependency manifest matches its current
// inputs: nil when every recorded input hash still holds, else an error naming
// the stale outputs. Output readiness is intentionally separate (StaleOutputs),
// so this check works on a clean checkout where gitignored generated outputs
// have not been restored yet.
func Check(repoRoot string) error {
	return CheckDepManifest(repoRoot)
}
