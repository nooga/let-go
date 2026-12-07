/*
 * Copyright (c) 2026 Norman Nunley, Jr <nnunley@gmail.com>
 * Part of the let-go project; see CONTRIBUTORS for full list of authors.
 * SPDX-License-Identifier: MIT
 */

package genmanifest

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// A merge or rebase that leaves conflict markers in the manifest must fail the
// freshness check loudly, not pass on whatever records still parse.
func TestCheckRejectsConflictedManifest(t *testing.T) {
	root := isolatedRepoCopy(t)
	if err := WriteDepManifest(root); err != nil {
		t.Fatalf("WriteDepManifest: %v", err)
	}
	if err := Check(root); err != nil {
		t.Fatalf("Check on a clean manifest: %v", err)
	}
	path := filepath.Join(root, DepManifestRelPath)
	body, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read manifest: %v", err)
	}
	conflicted := string(body) + "<<<<<<< ours\n=======\n>>>>>>> theirs\n"
	if err := os.WriteFile(path, []byte(conflicted), 0o644); err != nil {
		t.Fatalf("write conflicted manifest: %v", err)
	}
	if err := Check(root); err == nil {
		t.Fatal("Check accepted a manifest carrying conflict markers")
	}
}

// Freshness rests on the committed dependency manifest alone. A one-line
// digest of that manifest added nothing a check of its records misses, and
// every pair of PRs that regenerated it conflicted on its single line.
func TestCheckNeedsOnlyTheDependencyManifest(t *testing.T) {
	root := isolatedRepoCopy(t)
	if err := WriteDepManifest(root); err != nil {
		t.Fatalf("WriteDepManifest: %v", err)
	}
	if _, err := os.Stat(filepath.Join(root, "pkg/rt/generated.sums")); !os.IsNotExist(err) {
		t.Fatalf("fixture must have no generated.sums, got err=%v", err)
	}
	if err := Check(root); err != nil {
		t.Fatalf("Check rejected a current manifest with no digest file: %v", err)
	}
}

// Each declared file output carries an output record. With no digest over the
// whole manifest, a record lost to a hand-resolved conflict must fail the
// check by itself, or the next make generate restores it as churn in an
// unrelated PR.
func TestCheckRejectsAManifestMissingAnOutputRecord(t *testing.T) {
	root := isolatedRepoCopy(t)
	if err := WriteDepManifest(root); err != nil {
		t.Fatalf("WriteDepManifest: %v", err)
	}
	path := filepath.Join(root, DepManifestRelPath)
	body, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read manifest: %v", err)
	}
	for _, out := range allDeclaredOutputs() {
		if strings.HasSuffix(out, "/") {
			continue
		}
		record := out + " " + out + " output "
		var kept []string
		for _, line := range strings.Split(string(body), "\n") {
			if !strings.HasPrefix(line, record) {
				kept = append(kept, line)
			}
		}
		if len(kept) == len(strings.Split(string(body), "\n")) {
			t.Fatalf("fixture has no output record for %s", out)
		}
		if err := os.WriteFile(path, []byte(strings.Join(kept, "\n")), 0o644); err != nil {
			t.Fatalf("write manifest: %v", err)
		}
		if err := Check(root); err == nil {
			t.Errorf("Check accepted a manifest with no output record for %s", out)
		} else if !strings.Contains(err.Error(), out) {
			t.Errorf("Check error does not name %s: %v", out, err)
		}
	}
}
