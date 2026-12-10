//go:build !linux

package proc

// Counts of the processes the kernel killed for lack of memory, which only Linux keeps: -1 for both, and false
func OOMKills() (group, host int64, ok bool) {
	return -1, -1, false
}

// What tells apart the control group whose kills OOMKills counts, which only Linux has: false
func OOMGroup() (uint64, bool) {
	return 0, false
}
