//go:build windows

package authority

import (
	"errors"
	"strings"
	"testing"

	"golang.org/x/sys/windows"
)

// TestHostOwnerWindows verifies that HostOwner returns "sid:<S-1-...>" on Windows and matches native local stamps.
func TestHostOwnerWindows(t *testing.T) {
	got, err := HostOwner()
	if err != nil {
		t.Fatalf("HostOwner() = %v", err)
	}
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		t.Fatalf("GetTokenUser() = %v", err)
	}
	if want := "sid:" + user.User.Sid.String(); got != want || !strings.HasPrefix(got, "sid:S-1-") {
		t.Errorf("HostOwner() = %q, want %q", got, want)
	}
	if !SameOwner("local:"+got, got, &OwnerRule{HostSubject: got}) {
		t.Error("native stamp did not match host subject")
	}
}

// TestHostOwnerErrorWindows verifies that hostOwnerError matches both ErrHostOwner and the underlying OS error.
func TestHostOwnerErrorWindows(t *testing.T) {
	err := error(&hostOwnerError{cause: windows.ERROR_ACCESS_DENIED})
	if !errors.Is(err, ErrHostOwner) || !errors.Is(err, windows.ERROR_ACCESS_DENIED) || err.Error() != ErrHostOwner.Error() {
		t.Errorf("hostOwnerError = %v, want ErrHostOwner wrapping ERROR_ACCESS_DENIED", err)
	}
}
