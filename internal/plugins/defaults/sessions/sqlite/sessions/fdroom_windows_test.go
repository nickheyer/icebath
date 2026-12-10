//go:build windows

package sessions

import "testing"

// Windows sets no limit on open files that the readers could run into, so a reader open is never held back there (upstream
// test_fd_headroom_guard_fails_open_where_it_cannot_measure, where a system without RLIMIT_NOFILE always has room)
func TestDescriptorRoomIsAlwaysThereOnWindows(t *testing.T) {
	t.Parallel()
	for range 3 {
		if !fdRoom() {
			t.Fatal("Windows held back a reader open")
		}
	}
}
