//go:build !windows

package uninstall

import (
	"os/exec"
	"strconv"
	"syscall"

	"github.com/nickheyer/icebath/v2/pkg/proc"
)

// POSIX script that finishes an uninstall: its standard input ends once icebath ended, then it waits for the window that asked, at most an
// hour, and goes through its arguments after the log and that process: rm:<path> removed whole, rmdir:<path> removed when empty
const finishScript = `log=$1
wait=$2
shift 2
cat >/dev/null
if [ "$wait" -gt 0 ] 2>/dev/null; then
	n=0
	while kill -0 "$wait" 2>/dev/null && [ "$n" -lt 3600 ]; do
		sleep 1
		n=$((n + 1))
	done
fi
{
	printf 'What the uninstall of icebath removed once icebath ended, %s\n' "$(date)"
	for item in "$@"; do
		path=${item#*:}
		case $item in
		rm:*)
			if [ -e "$path" ] || [ -L "$path" ]; then
				rm -rf -- "$path" 2>/dev/null
				if [ -e "$path" ] || [ -L "$path" ]; then
					printf 'Could not remove %s\n' "$path"
				else
					printf 'Removed %s\n' "$path"
				fi
			else
				printf 'Already gone: %s\n' "$path"
			fi
			;;
		rmdir:*)
			rmdir -- "$path" 2>/dev/null && printf 'Removed the empty folder %s\n' "$path"
			;;
		esac
	done
} >>"$log" 2>&1
`

// The shell that runs the script, in a session of its own so the end of the terminal icebath ran in does not end it
func finisher(work finish) *exec.Cmd {
	shell := proc.Shell()
	args := []string{"-c", finishScript, shell, work.log, strconv.Itoa(work.wait)}
	for _, path := range work.paths {
		args = append(args, "rm:"+path)
	}
	for _, dir := range work.prune {
		args = append(args, "rmdir:"+dir)
	}
	cmd := exec.Command(shell, args...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	return cmd
}
