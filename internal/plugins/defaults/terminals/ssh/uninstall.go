package ssh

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

// exitWait limits how long one connection's master process gets to exit.
const exitWait = 5 * time.Second

type left struct{}

func registerUninstall(registry *uninstall.Registry) {
	registry.Register(left{})
}

// Leftovers returns the shared SSH connections to the hosts commands ran on, which stay open for a while after their last command, with
// their socket folder in the temporary folder. Each connection's master process is asked to exit, then the folder is removed with the
// program.
func (left) Leftovers(context.Context, *config.Config) []uninstall.Leftover {
	dir := terminal.SocketDir()
	if !fsx.Lexists(dir) {
		return nil
	}
	return []uninstall.Leftover{{Title: "SSH shared connections", Where: dir, Part: uninstall.Program, Runs: true, Paths: []string{dir},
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
