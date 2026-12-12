//go:build !linux && !darwin && !windows

package apps

// applicationDirs, flatpakDirs and snapDirs name no folders on a system that has none of them.
func applicationDirs() []string { return nil }

func flatpakDirs() []string { return nil }

func snapDirs() []string { return nil }

// commandDirs are where tools install outside PATH.
func commandDirs() []string { return []string{"~/.local/bin"} }

// uninstallEntries reads the Windows uninstall entries, which this system does not have.
func uninstallEntries(string) []uninstall { return nil }

// peVersion reads a Windows executable's version resource, which only Windows reads.
func peVersion(string) (string, error) { return "", errNoVersion }

// expandPercent expands %VAR% references, which only Windows paths use.
func expandPercent(path string) string { return path }
