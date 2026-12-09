//go:build !windows

package doctor

// No service manager of this system has recovery actions to read: install.Supervised reports the kind install.Service on Windows alone,
// so judged never asks here
func restartsOnFailure(string) (bool, error) {
	return false, nil
}
