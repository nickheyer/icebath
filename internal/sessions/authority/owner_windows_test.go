//go:build windows

package authority

import (
	"errors"
	"strings"
	"testing"

	"golang.org/x/sys/windows"
)

// TestHostOwnerWindows checks that the host subject on windows is sid: and the security identifier of the user in the process token,
// and that a stamp of a native grant for that subject is the owner's under a rule built from it.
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
		t.Error("the native stamp of the host subject is not the owner's")
	}
}

// TestHostOwnerErrorWindows checks that a token error reads as ErrHostOwner and keeps the system error behind it.
func TestHostOwnerErrorWindows(t *testing.T) {
	err := error(&hostOwnerError{cause: windows.ERROR_ACCESS_DENIED})
	if !errors.Is(err, ErrHostOwner) || !errors.Is(err, windows.ERROR_ACCESS_DENIED) || err.Error() != ErrHostOwner.Error() {
		t.Errorf("hostOwnerError = %v, want ErrHostOwner with the system error behind it", err)
	}
}
