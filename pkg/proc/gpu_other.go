//go:build !linux && !darwin && !windows

package proc

// Graphics processors this system's own record names, which it keeps none of icebath reads: none, an NVIDIA one found by its driver alone
func systemGPUs() []GPU {
	return nil
}
