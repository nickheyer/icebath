package uninstall

import (
	"context"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/gateway"
	"github.com/nickheyer/icebath/v2/internal/uninstall"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
)

type left struct{}

func Register(host *uninstall.Uninstall) {
	host.Register(left{})
}

// Leftovers returns the chat account lock folder in this user's icebath cache, which keeps two profiles in any settings folder from
// connecting the same chat account. It is removed with the program, and once more after icebath closes, because a connected window
// can lock an account again until then.
func (left) Leftovers(context.Context, *config.Config) []uninstall.Leftover {
	dir := gateway.AccountLocks()
	if !fsx.Lexists(dir) {
		return nil
	}
	return []uninstall.Leftover{{Title: "Chat account lock folder", Where: dir, Part: uninstall.Program, Paths: []string{dir}, Again: true}}
}
