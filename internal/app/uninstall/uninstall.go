package uninstall

import (
	"context"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/uninstall"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/termsetup"
)

type left struct{}

func Register(host *uninstall.Uninstall) {
	host.Register(left{})
}

// Leftovers returns the key settings /terminal-setup added to each terminal app's configuration on this computer. Each is taken out with
// the program the same way undoing the setup takes it out, which backs up the file and leaves the rest of the configuration unchanged.
func (left) Leftovers(ctx context.Context, _ *config.Config) []uninstall.Leftover {
	sys := termsetup.Here(ctx)
	var out []uninstall.Leftover
	for _, t := range termsetup.Terminals {
		plan := termsetup.Undo(t, sys)
		if plan.Refused != "" || len(plan.Changes) == 0 {
			continue
		}
		out = append(out, uninstall.Leftover{Title: t.Name + " key settings", Where: strings.Join(strs.Unique(plan.Files()), ", "),
			Part: uninstall.Program, Remove: func(ctx context.Context) error {
				return termsetup.Apply(ctx, termsetup.Undo(t, termsetup.Here(ctx)))
			}})
	}
	return out
}
