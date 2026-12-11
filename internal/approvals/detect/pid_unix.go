//go:build !windows

package detect

import (
	"strconv"
	"syscall"
)

// harmlessSignals lists the kill signals that leave the gateway running: 0 sends nothing, and SIGUSR2 dumps its stacks.
func harmlessSignals() []string {
	return []string{"0", "USR2", strconv.Itoa(int(syscall.SIGUSR2))}
}
