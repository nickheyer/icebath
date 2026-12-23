package terminal

import (
	"cmp"
	"strings"

	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// StdinPath returns a temporary sandbox path for staging stdin when a backend does not support stdin pipes.
func StdinPath(temp string) string {
	return cmp.Or(strings.TrimRight(temp, "/"), "/") + "/.icebath-stdin-" + strs.Random(16)
}

// FromFile prepends stdin redirection from path and deletes the staged file before running script.
func FromFile(script, path string) string {
	quoted := strs.Quote(path)
	return "exec 0< " + quoted + " || exit $?\nrm -f -- " + quoted + " || exit $?\n" + script
}
