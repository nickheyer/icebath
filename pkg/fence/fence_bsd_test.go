//go:build freebsd || netbsd || openbsd || dragonfly

package fence

import (
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"golang.org/x/sys/unix"
)

// Verify BSD UF_IMMUTABLE flags are applied on Keep, block writes with EPERM, lift and restore
// cleanly around Writing (including unarmed calls and double-called cleanup), re-apply via Renew,
// and clear cleanly on unkeep.
func TestFlagsSetAndCleared(t *testing.T) {
	arm()
	dir := t.TempDir()
	keptDir := filepath.Join(dir, "kept")
	keptFile := filepath.Join(keptDir, "file.txt")
	if err := os.Mkdir(keptDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(keptFile, []byte("original"), 0o600); err != nil {
		t.Fatal(err)
	}

	Keep("bsd-flags", []string{keptDir})
	t.Cleanup(func() { Keep("bsd-flags", nil) })

	if Read().Fault != "" {
		t.Skip("filesystem does not support UF_IMMUTABLE: " + Read().Fault)
	}
	for _, p := range []string{keptDir, keptFile} {
		var st unix.Stat_t
		if err := unix.Lstat(p, &st); err != nil || uint32(st.Flags)&UserImmutable == 0 {
			t.Fatalf("%s missing UF_IMMUTABLE: flags=%#x err=%v", p, st.Flags, err)
		}
	}

	if err := os.WriteFile(keptFile, []byte("bad"), 0o600); !errors.Is(err, syscall.EPERM) {
		t.Fatalf("write to flagged file err = %v, want EPERM", err)
	}

	done := Writing()
	if err := os.WriteFile(keptFile, []byte("updated"), 0o600); err != nil {
		done()
		t.Fatalf("write inside Writing() failed: %v", err)
	}
	done()
	// Double-calling cleanup must be idempotent and never decrement lifts below 0.
	done()

	flagged.Lock()
	lifts := flagged.lifts
	flagged.Unlock()
	if lifts != 0 {
		t.Fatalf("flagged.lifts = %d after double done(), want 0", lifts)
	}

	if err := os.WriteFile(keptFile, []byte("bad2"), 0o600); !errors.Is(err, syscall.EPERM) {
		t.Fatalf("write after Writing() err = %v, want EPERM", err)
	}

	// Clearing UF_IMMUTABLE externally is repaired by Renew().
	var st unix.Stat_t
	if err := unix.Lstat(keptFile, &st); err != nil {
		t.Fatal(err)
	}
	if err := unix.Chflags(keptFile, int(uint32(st.Flags)&^UserImmutable)); err != nil {
		t.Fatal(err)
	}
	Renew()
	if err := unix.Lstat(keptFile, &st); err != nil || uint32(st.Flags)&UserImmutable == 0 {
		t.Fatalf("Renew did not restore UF_IMMUTABLE on %s: flags=%#x err=%v", keptFile, st.Flags, err)
	}

	// Unarmed Writing() must still temporarily clear UF_IMMUTABLE on disk and restore it afterwards.
	withUnarmed(t, func() {
		uDone := Writing(keptFile)
		if err := os.WriteFile(keptFile, []byte("unarmed-edit"), 0o600); err != nil {
			uDone()
			t.Fatalf("unarmed Writing() failed to lift UF_IMMUTABLE: %v", err)
		}
		uDone()
		uDone()
		if err := unix.Lstat(keptFile, &st); err != nil || uint32(st.Flags)&UserImmutable == 0 {
			t.Fatalf("unarmed Writing() did not restore UF_IMMUTABLE: flags=%#x err=%v", st.Flags, err)
		}
	})

	Keep("bsd-flags", nil)
	for _, p := range []string{keptDir, keptFile} {
		if err := unix.Lstat(p, &st); err != nil || uint32(st.Flags)&UserImmutable != 0 {
			t.Fatalf("%s still carries UF_IMMUTABLE after unkeep: flags=%#x err=%v", p, st.Flags, err)
		}
	}
}
