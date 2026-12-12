//go:build !windows

package detect

import (
	"os"
	"path/filepath"
	"testing"
)

// A database file no connection of this process holds is scanned like any other file. The descriptor the scan read it through is kept
// open instead of closed, since a connection may open and lock the file while the scan reads it, and the next scan reads through that
// descriptor instead of taking it for a connection's and refusing the file as a live database. A plain script's descriptor is closed.
func TestADatabaseFileNoConnectionHoldsIsKeptOpenAndScannedAgain(t *testing.T) {
	dir := t.TempDir()
	database := filepath.Join(dir, "cold.db")
	if err := os.WriteFile(database, append([]byte("SQLite format 3\x00"), make([]byte, 4080)...), 0o600); err != nil {
		t.Fatal(err)
	}
	script := filepath.Join(dir, "plain.sh")
	if err := os.WriteFile(script, []byte("#!/bin/sh\necho ok\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		for _, target := range []string{database, script} {
			if unsafe, reason := ScanLifecycle("sh "+target, dir, "default", 0, nil); unsafe || reason != "" {
				t.Fatalf("ScanLifecycle(sh %s) = (%v, %q), want (false, \"\")", target, unsafe, reason)
			}
		}
	}
	kept := func(path string) *os.File {
		t.Helper()
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		id, ok := idOf(info)
		if !ok {
			t.Fatalf("idOf(%s) found no device and inode", path)
		}
		scannedFiles.mu.Lock()
		defer scannedFiles.mu.Unlock()
		return scannedFiles.files[id]
	}
	if kept(database) == nil {
		t.Errorf("the descriptor a scan read %s through was not kept", database)
	}
	if kept(script) != nil {
		t.Errorf("the descriptor a scan read %s through was kept, want it closed", script)
	}
}
