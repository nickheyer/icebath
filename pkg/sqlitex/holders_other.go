//go:build !linux

package sqlitex

// Other processes of this computer holding the database open: none known where the system names no open files of other processes, so
// SQLite's own locks are what keeps a replaced file from those writing it
func Holders(string) []int {
	return nil
}
