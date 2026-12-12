// Copyright (c) 2026 Norman Nunley, Jr <nnunley@gmail.com>
// SPDX-License-Identifier: MIT

package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// The ir-stress corpus is a static list, so a new .lg file is measured by
// neither lowering census until someone adds it. It covered 247 of 522 files
// before this test existed. Every tracked .lg file must be listed in :stress or
// :exclude, and every listed file must exist.
func TestIRStressCorpusListsEveryTrackedLgFile(t *testing.T) {
	root, err := filepath.Abs("..")
	if err != nil {
		t.Fatal(err)
	}
	// A jj workspace has no .git of its own, so git would answer for the
	// enclosing checkout: a different tree. Only trust git when its top level
	// is this tree.
	top, err := exec.Command("git", "-C", root, "rev-parse", "--show-toplevel").Output()
	if err != nil || filepath.Clean(strings.TrimSpace(string(top))) != root {
		t.Skip("not a git checkout of this tree (e.g. a jj workspace); runs in CI and pre-push")
	}
	out, err := exec.Command("git", "-C", root, "ls-files", "-z", "--", "*.lg").Output()
	if err != nil {
		t.Fatal(err)
	}
	edn, err := os.ReadFile(filepath.Join(root, "scripts", "ir-stress-corpus.edn"))
	if err != nil {
		t.Fatal(err)
	}
	listed := map[string]bool{}
	for _, m := range regexp.MustCompile(`"([^"]+\.lg)"`).FindAllStringSubmatch(stripEDNComments(string(edn)), -1) {
		listed[m[1]] = true
	}

	tracked := map[string]bool{}
	for _, p := range strings.Split(string(out), "\x00") {
		if p != "" {
			tracked[p] = true
		}
	}
	for p := range tracked {
		if !listed[p] {
			t.Errorf("%s is tracked but not in scripts/ir-stress-corpus.edn (:stress, or :exclude with a rationale)", p)
		}
	}
	for p := range listed {
		if !tracked[p] {
			t.Errorf("%s is in scripts/ir-stress-corpus.edn but not a tracked file", p)
		}
	}
}

// stripEDNComments drops `;` line comments outside strings, so a commented-out
// corpus entry is not counted as listed.
func stripEDNComments(s string) string {
	var b strings.Builder
	inString, escaped, inComment := false, false, false
	for _, r := range s {
		switch {
		case inComment:
			if r == '\n' {
				inComment = false
				b.WriteRune(r)
			}
		case inString:
			b.WriteRune(r)
			if escaped {
				escaped = false
			} else if r == '\\' {
				escaped = true
			} else if r == '"' {
				inString = false
			}
		case r == ';':
			inComment = true
		default:
			if r == '"' {
				inString = true
			}
			b.WriteRune(r)
		}
	}
	return b.String()
}

func TestStripEDNComments(t *testing.T) {
	in := "{:stress [\"a.lg\"\n ;; \"b.lg\"\n \"c.lg\" ; \"d.lg\"\n]\n :exclude {\"e.lg\" \"why; not \\\"f.lg\\\"\"}}"
	got := map[string]bool{}
	for _, m := range regexp.MustCompile(`"([^"]+\.lg)"`).FindAllStringSubmatch(stripEDNComments(in), -1) {
		got[m[1]] = true
	}
	for _, p := range []string{"a.lg", "c.lg", "e.lg"} {
		if !got[p] {
			t.Errorf("%s should be listed", p)
		}
	}
	for _, p := range []string{"b.lg", "d.lg"} {
		if got[p] {
			t.Errorf("%s is commented out and should not be listed", p)
		}
	}
}
