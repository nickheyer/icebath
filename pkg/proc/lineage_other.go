//go:build !linux && !darwin && !windows

package proc

// LineageKnown reports false on platforms where process parent chains are not inspected.
func LineageKnown() bool {
	return false
}

// Descends reports false on platforms where process parent chains are not inspected.
func Descends(int, int) bool {
	return false
}

// Enclose is a no-op on unsupported platforms.
func Enclose() (Enclosure, error) {
	return ByParents, nil
}

// Started reports false on platforms where process lineage is not inspected.
// Callers making security decisions should check LineageKnown and fail closed when false.
func Started(int) bool {
	return false
}

// Seated reports false on platforms where controlling terminals are not inspected.
func Seated(int) (int, bool) {
	return 0, false
}

// Cgroups returns nil on unsupported platforms.
func Cgroups(int) []string {
	return nil
}

// Born reports false on platforms where process start times are not inspected.
func Born(int) (int64, bool) {
	return 0, false
}

// Session reports false on platforms where process sessions are not inspected.
func Session(int) (int, bool) {
	return 0, false
}
