package sessions

import (
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// TestUploadsNothingUsedLeaveTheDisk verifies that a sweep removes an upload, and the part of one that never ended, once it received
// nothing for UploadLife, keeps an upload still within its life and sets a timer to come back for it, and that Close stops that timer
// and no sweep after it sets another.
func TestUploadsNothingUsedLeaveTheDisk(t *testing.T) {
	cfg, _ := filesIn(t)
	host := New(cfg, nil)
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	sent := false
	stored, err := host.Upload(func() ([]byte, error) {
		if sent {
			return nil, io.EOF
		}
		sent = true
		return []byte("{}\n"), nil
	})
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(cfg.Dir(), UploadsFolder)
	kept := filepath.Join(dir, stored.ID)
	old := filepath.Join(dir, "0123456789abcdef0123456789abcdef")
	part := filepath.Join(dir, "fedcba9876543210fedcba9876543210"+uploadPart)
	long := time.Now().Add(-UploadLife - time.Minute)
	for _, path := range []string{old, part} {
		if err := os.WriteFile(path, []byte("{}\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(path, long, long); err != nil {
			t.Fatal(err)
		}
	}
	host.sweepUploads()
	for _, path := range []string{old, part} {
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Errorf("%s is still there after a sweep, want it removed: %v", filepath.Base(path), err)
		}
	}
	if _, err := os.Stat(kept); err != nil {
		t.Errorf("the upload within its life is gone after a sweep: %v", err)
	}
	host.sweeping.Lock()
	waits := host.sweep != nil
	host.sweeping.Unlock()
	if !waits {
		t.Error("no timer waits for the upload that is left, want one that removes it when its life is over")
	}
	if err := host.Close(); err != nil {
		t.Fatal(err)
	}
	host.sweepUploads()
	host.sweeping.Lock()
	waits = host.sweep != nil
	host.sweeping.Unlock()
	if waits {
		t.Error("a timer waits for an upload after Close, want none")
	}
	if _, err := host.Uploaded(filepath.Base(old)); err == nil {
		t.Error("Uploaded of a removed upload = nil, want the refusal of an upload that is gone")
	}
}
