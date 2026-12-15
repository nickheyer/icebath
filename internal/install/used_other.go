//go:build !windows && !linux

package install

// platformServiceHomes returns nil where serviceHomes scans every service definition itself.
func platformServiceHomes(string, []string) []string {
	return nil
}
