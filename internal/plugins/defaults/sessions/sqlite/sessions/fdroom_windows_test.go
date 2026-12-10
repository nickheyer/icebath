//go:build windows

package sessions

import "testing"

// Windows enforces no open-file descriptor limit against reader pool expansion (failing open).
func TestDescriptorRoomIsAlwaysThereOnWindows(t *testing.T) {
	t.Parallel()
	for range 3 {
		if !fdRoom() {
			t.Fatal("fdRoom blocked reader creation on Windows")
		}
	}
}
