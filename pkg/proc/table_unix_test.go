//go:build unix

package proc

import (
	"os"
	"path/filepath"
	"testing"
)

// TestReadProcTableHandlesNonLinuxProc verifies readProcTable returns an empty map when /proc lacks Linux stat files
// (such as on Solaris, illumos, or AIX) and parses valid Linux stat entries while skipping zombies.
func TestReadProcTableHandlesNonLinuxProc(t *testing.T) {
	// Directory with numeric PID entries but no stat files yields an empty table so Processes falls back to ps.
	sysvProc := t.TempDir()
	for _, pid := range []string{"1", "42", "99"} {
		if err := os.MkdirAll(filepath.Join(sysvProc, pid), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if got := readProcTable(sysvProc); len(got) != 0 {
		t.Fatalf("readProcTable(non-Linux /proc) = %v, want empty map", got)
	}

	// Directory with Linux /proc/<pid>/stat files parses PIDs (including spaces and parens in comm) and skips zombies.
	linuxProc := t.TempDir()
	entries := map[string]string{
		"100": "100 (my (weird) proc) S 1 100 100 0 -1\n",
		"101": "101 (child) R 100 100 100 0 -1\n",
		"102": "102 (defunct) Z 100 100 100 0 -1\n",
	}
	for pid, stat := range entries {
		dir := filepath.Join(linuxProc, pid)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "stat"), []byte(stat), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	got := readProcTable(linuxProc)
	if len(got) != 2 || got[100] != 1 || got[101] != 100 {
		t.Fatalf("readProcTable(Linux /proc) = %v, want {100:1, 101:100}", got)
	}
	if _, hasZombie := got[102]; hasZombie {
		t.Fatalf("readProcTable included zombie process: %v", got)
	}
}

// TestParsePSTable verifies both portable 2-column SysV/POSIX output and 3-column BSD output with zombie filtering.
func TestParsePSTable(t *testing.T) {
	sysv := "  10   1\n  20  10\nbad line\n"
	got := parsePSTable(sysv)
	if len(got) != 2 || got[10] != 1 || got[20] != 10 {
		t.Fatalf("parsePSTable(SysV) = %v, want {10:1, 20:10}", got)
	}

	bsd := "  10   1 Ss\n  20  10 R+\n  30  10 Z+\n"
	got = parsePSTable(bsd)
	if len(got) != 2 || got[10] != 1 || got[20] != 10 {
		t.Fatalf("parsePSTable(BSD) = %v, want {10:1, 20:10}", got)
	}
	if _, hasZombie := got[30]; hasZombie {
		t.Fatalf("parsePSTable(BSD) included zombie process: %v", got)
	}
}

// TestProcessesIncludesCurrentProcess verifies Processes() finds the running test process and its parent.
func TestProcessesIncludesCurrentProcess(t *testing.T) {
	table := Processes()
	pid := os.Getpid()
	ppid, ok := table[pid]
	if !ok || ppid != os.Getppid() {
		t.Fatalf("Processes()[%d] = (%d, %v), want (%d, true)", pid, ppid, ok, os.Getppid())
	}
}
