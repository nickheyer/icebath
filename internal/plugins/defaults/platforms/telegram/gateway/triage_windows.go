//go:build windows

package gateway

import (
	"context"
	"errors"
	"os"
	"os/exec"

	"github.com/lotekrelay/icebath/v2/internal/terminal"
	"github.com/lotekrelay/icebath/v2/pkg/proc"
)

// triageCommand builds the command that runs a triage script. Windows cannot start a shell script by itself, so the script runs under
// bash: icebath's own Git bash first, then the Git for Windows installs, then the bash on the script's PATH. No console window opens.
func triageCommand(ctx context.Context, hosts *Hosts, script string, args []string, env map[string]string) (*exec.Cmd, error) {
	path := os.Getenv("PATH")
	if key, ok := terminal.PathKey(env); ok {
		path = env[key]
	}
	bash := ""
	if hosts.Packages != nil {
		bash = hosts.Packages.Bash("", path)
	}
	if bash == "" {
		return nil, errors.New("Gmail triage scripts run with bash, which is not installed. Install Git with /programs install git, or install Git for Windows.")
	}
	command := exec.CommandContext(ctx, bash, append([]string{script}, args...)...)
	proc.HideWindow(command)
	return command, nil
}
