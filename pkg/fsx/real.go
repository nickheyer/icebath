package fsx

import "path/filepath"

// realHops is how many junctions in a row are followed before a path counts as leading in a ring.
const realHops = 64

// Real resolves all symlinks and Windows junctions along path, failing like filepath.EvalSymlinks
// if any component is missing. Go's EvalSymlinks skips Windows junctions even though the OS
// follows them, which would otherwise let junction-based paths bypass containment and path checks.
func Real(path string) (string, error) {
	real, err := filepath.EvalSymlinks(path)
	if err != nil {
		return "", err
	}
	return unjoined(real)
}
