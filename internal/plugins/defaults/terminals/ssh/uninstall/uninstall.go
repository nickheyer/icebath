package uninstall

import (
	"context"
	"os/exec"
	"path/filepath"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/terminals/ssh/terminal"
	"github.com/nickheyer/icebath/v2/internal/uninstall"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/proc"
)

// Longest the master of one connection gets to end
const exitWait = 5 * time.Second

type left struct{}

func Register(registry *uninstall.Registry) {
	registry.Register(left{})
}

// The ControlMaster connections to the SSH hosts commands ran on, which stay open a while after their last command, and the folder of
// their sockets in the temporary folder: each master is told to exit, then the folder goes with the program
func (left) Leftovers(context.Context, *config.Config) []uninstall.Leftover {
	dir := terminal.SocketDir()
	if !fsx.Lexists(dir) {
		return nil
	}
	return []uninstall.Leftover{{Title: "SSH connections kept open", Where: dir, Part: uninstall.Program, Runs: true, Paths: []string{dir},
		Remove: func(ctx context.Context) error {
			ssh, err := exec.LookPath("ssh")
			if err != nil {
				return nil
			}
			sockets, _ := filepath.Glob(filepath.Join(dir, "*.sock"))
			for _, socket := range sockets {
				exiting, cancel := context.WithTimeout(ctx, exitWait)
				proc.Helper(exiting, []string{"SSH_AUTH_SOCK"}, ssh, "-o", "ControlPath="+socket, "-O", "exit", "icebath").Run()
				cancel()
			}
			return nil
		}}}
}
