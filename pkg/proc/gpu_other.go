//go:build !linux && !darwin && !windows

package proc

// systemGPUs returns nil on platforms without OS-level GPU enumeration.
func systemGPUs() []GPU {
	return nil
}
