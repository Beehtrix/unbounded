// Copyright (c) Microsoft Corporation.
// SPDX-License-Identifier: Apache-2.0

package suites_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/Azure/unbounded/deploy/certification/suites"
)

func TestEmbeddedSuitesAndScripts(t *testing.T) {
	t.Parallel()

	names, err := suites.List()
	if err != nil {
		t.Fatalf("List() error = %v", err)
	}

	if len(names) < 4 {
		t.Fatalf("expected at least 4 embedded suites, got %v", names)
	}

	for _, name := range names {
		raw, err := suites.ReadSuite(name)
		if err != nil {
			t.Fatalf("ReadSuite(%q) error = %v", name, err)
		}

		if len(raw) == 0 {
			t.Fatalf("ReadSuite(%q) returned empty content", name)
		}
	}

	dir := t.TempDir()
	if err := suites.ExtractScripts(dir); err != nil {
		t.Fatalf("ExtractScripts() error = %v", err)
	}

	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("ReadDir() error = %v", err)
	}

	if len(entries) < 26 {
		t.Fatalf("expected at least 26 extracted scripts, got %d", len(entries))
	}

	info, err := os.Stat(filepath.Join(dir, "gpu-inventory.sh"))
	if err != nil {
		t.Fatalf("expected gpu-inventory.sh: %v", err)
	}

	if info.Mode()&0o111 == 0 {
		t.Fatalf("expected gpu-inventory.sh to be executable, mode=%v", info.Mode())
	}
}
