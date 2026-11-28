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
	for _, m := range regexp.MustCompile(`"([^"]+\.lg)"`).FindAllStringSubmatch(string(edn), -1) {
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
