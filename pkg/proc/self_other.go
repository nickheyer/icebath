//go:build !unix && !windows

package proc

// ReadSelf returns unknown (-1) metrics on platforms without OS process accounting (js, wasip1).
func ReadSelf() Self {
	return unknown()
}
