package proc

import (
	"crypto/sha256"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"testing"
)

// Verify ReadSelf returns valid process resource metrics on supported platforms and unknown (-1) on js/wasip1/plan9.
func TestReadSelfReportsThisProcessOnEverySystem(t *testing.T) {
	system := runtime.GOOS
	if slices.Contains([]string{"js", "wasip1", "plan9"}, system) {
		if got := ReadSelf(); got != unknown() {
			t.Fatalf("ReadSelf() on %s = %+v; want all -1", system, got)
		}
		return
	}
	// Platforms where getrusage Maxrss is 0 or anonymous RSS is unsupported.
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
	// Allocate and hash a 4 MiB buffer to consume CPU time and ensure resident anonymous pages.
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
		t.Errorf("CPU time on %s decreased from %v to %v seconds", system, before.CPU(), after.CPU())
	}
	if !slices.Contains(noPeak, system) && after.Peak <= 0 {
		t.Errorf("peak memory on %s = %d bytes; want > 0", system, after.Peak)
	}
	if after.Resident <= 0 {
		t.Errorf("resident memory on %s = %d bytes; want > 0", system, after.Resident)
	}
	if !slices.Contains(noAnonymous, system) && after.Anonymous <= 0 {
		t.Errorf("anonymous memory on %s = %d bytes; want > 0", system, after.Anonymous)
	}
	// Linux and macOS read resident and anonymous memory together, so anonymous cannot exceed resident.
	if slices.Contains([]string{"linux", "android", "darwin", "ios"}, system) && after.Anonymous > after.Resident {
		t.Errorf("anonymous memory on %s (%d) exceeds resident memory (%d)", system, after.Anonymous, after.Resident)
	}
	if after.Files < 1 {
		t.Errorf("open descriptors on %s = %d while holding a file open; want >= 1", system, after.Files)
	}
}
