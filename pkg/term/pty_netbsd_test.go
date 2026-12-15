//go:build netbsd

package term

import (
	"testing"

	"golang.org/x/sys/unix"
)

func TestPtmPairSlaveNameMatchesDescriptor(t *testing.T) {
	ptm, err := open("/dev/ptm")
	if err != nil {
		t.Skipf("/dev/ptm unavailable: %v", err)
	}
	defer unix.Close(ptm)

	raw, err := ptmPair(ptm)
	if err != nil {
		t.Fatalf("ptmPair failed: %v", err)
	}
	defer unix.Close(raw.master)
	defer unix.Close(raw.slave)

	var fdStat, nameStat unix.Stat_t
	if err := unix.Fstat(raw.slave, &fdStat); err != nil {
		t.Fatalf("Fstat(slave) failed: %v", err)
	}
	if err := unix.Stat(raw.sname, &nameStat); err != nil {
		t.Fatalf("Stat(%q) failed: %v", raw.sname, err)
	}
	if fdStat.Rdev != nameStat.Rdev {
		t.Fatalf("slave fd Rdev=%d does not match %q Rdev=%d", fdStat.Rdev, raw.sname, nameStat.Rdev)
	}
}
