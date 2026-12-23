//go:build !linux && !darwin

package report

import "github.com/lotekrelay/icebath/v2/pkg/fsx"

// stopped is false here: this system offers no way to tell a stopped lock holder from a running one, so its lock stays reserved.
func stopped(*fsx.Record) bool {
	return false
}
