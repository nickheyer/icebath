//go:build !windows

package detect

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/nickheyer/icebath/v2/pkg/sqlitex"
)

// A database file no connection of this process holds is scanned like any other file, however often and whoever read it before: the
// descriptor a reader of this process keeps on it (sqlitex.OpenRegular keeps a database file's descriptor open, since a connection
// may open and lock the file meanwhile) is never taken for a connection's, so the file is not refused as a live database. A plain
// script's descriptor is closed when the scan is done.
func TestADatabaseFileNoConnectionHoldsIsScannedAgainWhoeverReadIt(t *testing.T) {
	dir := t.TempDir()
	database := filepath.Join(dir, "cold.db")
	if err := os.WriteFile(database, append([]byte("SQLite format 3\x00"), make([]byte, 4080)...), 0o600); err != nil {
		t.Fatal(err)
	}
	script := filepath.Join(dir, "plain.sh")
	if err := os.WriteFile(script, []byte("#!/bin/sh\necho ok\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	scan := func(when string) {
		t.Helper()
		for _, target := range []string{database, script} {
			if unsafe, reason := ScanLifecycle("sh "+target, dir, "default", 0, nil, nil); unsafe || reason != "" {
				t.Fatalf("%s: ScanLifecycle(sh %s) = (%v, %q), want (false, \"\")", when, target, unsafe, reason)
			}
		}
	}
	scan("first scan")
	scan("second scan")
	// Another reader of this process, as the files tool is, reads the database through the same table.
	f, _, err := sqlitex.OpenRegular(database)
	if err != nil {
		t.Fatal(err)
	}
	head := make([]byte, 16)
	if _, err := f.ReadAt(head, 0); err != nil {
		t.Fatal(err)
	}
	scan("scan while another reader holds the file")
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	scan("scan after another reader closed the file")
	if sqlitex.HeldOpen(database) {
		t.Errorf("%s counts as held by a SQLite connection after readers of this process read it", database)
	}
	if runtime.GOOS != "linux" {
		return
	}
	entries, err := os.ReadDir("/proc/self/fd")
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if target, err := os.Readlink(filepath.Join("/proc/self/fd", entry.Name())); err == nil && target == script {
			t.Errorf("the descriptor a scan read %s through was left open", script)
		}
	}
}

func TestReadScriptHandlesDirectoryFifoAndEmptyFile(t *testing.T) {
	dir := t.TempDir()

	// A directory is ignored rather than treated as a script or refused.
	if text, ok, reason := readScript(dir, maxScriptBytes); text != "" || ok || reason != "" {
		t.Errorf("readScript(dir) = (%q, %v, %q), want (\"\", false, \"\")", text, ok, reason)
	}

	// A FIFO fails closed with the non-regular reason without blocking.
	fifo := filepath.Join(dir, "pipe.sh")
	if out, err := exec.Command("mkfifo", fifo).CombinedOutput(); err != nil {
		t.Fatalf("mkfifo %s failed: %v: %s", fifo, err, out)
	}
	wantFifo := fmt.Sprintf("`%s` is not a regular file", fifo)
	if text, ok, reason := readScript(fifo, maxScriptBytes); text != "" || ok || reason != wantFifo {
		t.Errorf("readScript(fifo) = (%q, %v, %q), want (\"\", false, %q)", text, ok, reason, wantFifo)
	}

	// An empty regular file is reported present and empty.
	empty := filepath.Join(dir, "empty.sh")
	if err := os.WriteFile(empty, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if text, ok, reason := readScript(empty, maxScriptBytes); text != "" || !ok || reason != "" {
		t.Errorf("readScript(empty) = (%q, %v, %q), want (\"\", true, \"\")", text, ok, reason)
	}
}
