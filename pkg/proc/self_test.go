package proc

import (
	"crypto/sha256"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"testing"
)

// ReadSelf reports the figures the self file for the running system reads. Processor time is known on unix and Windows and does not go
// down across work between two readings. The peak, the resident and anonymous memory and the open descriptors are known and positive
// wherever the self file reads them, and js, wasip1 and Plan 9 report every figure unknown
func TestReadSelfReportsThisProcessOnEverySystem(t *testing.T) {
	system := runtime.GOOS
	if slices.Contains([]string{"js", "wasip1", "plan9"}, system) {
		if got := ReadSelf(); got != unknown() {
			t.Fatalf("ReadSelf on %s reported %+v, want every figure unknown", system, got)
		}
		return
	}
	// getrusage on illumos and Solaris leaves the peak at zero, and these kernels do not report anonymous memory for a process
	noPeak := []string{"illumos", "solaris"}
	noAnonymous := []string{"dragonfly", "netbsd", "openbsd", "aix"}
	held, err := os.Create(filepath.Join(t.TempDir(), "held"))
	if err != nil {
		t.Fatal(err)
	}
	defer held.Close()
	before := ReadSelf()
	if before.CPU() < 0 {
		t.Fatalf("processor time on %s is unknown: user %v and system %v seconds", system, before.User, before.System)
	}
	// Hashing a buffer again and again takes processor time without a sleep and keeps the buffer resident
	buffer := make([]byte, 4<<20)
	var sum [sha256.Size]byte
	for round := range 32 {
		buffer[round] = sum[round%len(sum)]
		sum = sha256.Sum256(buffer)
	}
	runtime.KeepAlive(buffer)
	after := ReadSelf()
	if after.User < 0 || after.System < 0 {
		t.Fatalf("processor time on %s is unknown after work: user %v and system %v seconds", system, after.User, after.System)
	}
	if after.CPU() < before.CPU() {
		t.Errorf("processor time on %s went down from %v to %v seconds across work", system, before.CPU(), after.CPU())
	}
	if !slices.Contains(noPeak, system) && after.Peak <= 0 {
		t.Errorf("peak memory on %s is %d bytes, want a known positive count", system, after.Peak)
	}
	if after.Resident <= 0 {
		t.Errorf("resident memory on %s is %d bytes, want a known positive count", system, after.Resident)
	}
	if !slices.Contains(noAnonymous, system) && after.Anonymous <= 0 {
		t.Errorf("anonymous memory on %s is %d bytes, want a known positive count", system, after.Anonymous)
	}
	// Linux and macOS read the resident and anonymous memory in one snapshot, so the anonymous part fits inside the resident memory
	if slices.Contains([]string{"linux", "android", "darwin", "ios"}, system) && after.Anonymous > after.Resident {
		t.Errorf("anonymous memory on %s is %d bytes, more than the %d bytes resident", system, after.Anonymous, after.Resident)
	}
	if after.Files < 1 {
		t.Errorf("open descriptors on %s count %d while the test keeps a file open, want at least 1", system, after.Files)
	}
}
