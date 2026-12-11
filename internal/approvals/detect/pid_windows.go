//go:build windows

package detect

// harmlessSignals lists the kill signals that leave the gateway running: Windows has no SIGUSR2, so only 0, which sends nothing.
func harmlessSignals() []string {
	return []string{"0"}
}
