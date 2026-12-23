package uninstall

import (
	"context"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/gateway"
	"github.com/lotekrelay/icebath/v2/internal/uninstall"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
)

type left struct{}

func Register(host *uninstall.Uninstall) {
	host.Register(left{})
}

// Leftovers returns the chat account lock directory so uninstall deletes it both now and after exit.
func (left) Leftovers(context.Context, *config.Config) []uninstall.Leftover {
	dir := gateway.AccountLocks()
	if !fsx.Lexists(dir) {
		return nil
	}
	return []uninstall.Leftover{{Title: "Chat account lock folder", Where: dir, Part: uninstall.Program, Paths: []string{dir}, Again: true}}
}
