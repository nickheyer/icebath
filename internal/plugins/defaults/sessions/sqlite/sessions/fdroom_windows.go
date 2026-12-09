//go:build windows

package sessions

// fdRoom reports true: Windows sets no limit on the files a process opens that the readers could run into, so a reader open is never held
// back there
func fdRoom() bool { return true }
