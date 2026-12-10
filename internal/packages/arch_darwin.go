package packages

import "golang.org/x/sys/unix"

// emulatedOnArm64 reports whether this process is running under Rosetta on Apple Silicon.
func emulatedOnArm64() bool {
	v, err := unix.SysctlUint32("sysctl.proc_translated")
	return err == nil && v == 1
}
