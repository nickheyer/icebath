//go:build unix && !linux

package server

// accessList reports no access list where the mode bits are the folder policy: the access lists of macOS and the BSDs are granted
// separately from the group bits and are not read here.
func accessList(string) bool {
	return false
}
