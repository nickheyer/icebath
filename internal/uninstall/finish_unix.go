//go:build !windows

package uninstall

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"syscall"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/proc"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// finishScript is the cleanup's POSIX shell script. Its arguments are the log, the process to wait for, and then rm:<path> for a path
// to remove with everything in it and rmdir:<path> for a folder to remove when empty. It reads standard input until icebath exits, then
// waits at most an hour for the window that asked. rm never follows a link at the path it removes.
const finishScript = `log=$1
wait=$2
shift 2
cat >/dev/null
if [ "$wait" -gt 0 ] 2>/dev/null;then
	n=0
	while kill -0 "$wait" 2>/dev/null && [ "$n" -lt 3600 ];do
		sleep 1
		n=$((n + 1))
	done
fi
{
	printf 'Uninstall cleanup on %s\n' "$(date)"
	for item in "$@";do
		path=${item#*:}
		case $item in
		rm:*)
			if [ -e "$path" ] || [ -L "$path" ];then
				rm -rf -- "$path" 2>/dev/null
				if [ -e "$path" ] || [ -L "$path" ];then
					printf '%s could not be removed\n' "$path"
				else
					printf 'Removed %s\n' "$path"
				fi
			else
				printf '%s was already removed\n' "$path"
			fi
			;;
		rmdir:*)
			rmdir -- "$path" 2>/dev/null && printf 'Removed empty folder %s\n' "$path"
			;;
		esac
	done
} >>"$log" 2>&1
`

// probeWait limits how long the check that systemd can start a scope may take.
const probeWait = 5 * time.Second

// launch starts the shell that runs the cleanup script in its own session, so closing the terminal icebath ran in does not end it. Inside a
// systemd unit, stopping the unit ends every process in its control group regardless of session, so there the shell runs in its own
// transient scope when systemd can start a scope.
func launch(work finish, stdin *os.File) error {
	shell := proc.Shell()
	argv := []string{shell, "-c", finishScript, shell, work.log, strconv.Itoa(work.wait)}
	for _, path := range work.paths {
		argv = append(argv, "rm:"+path)
	}
	for _, dir := range work.prune {
		argv = append(argv, "rmdir:"+dir)
	}
	env := proc.Machine()
	if scope, ok := scoped(env); ok {
		argv = append(scope, argv...)
	}
	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Env = proc.Environ(env)
	cmd.Stdin = stdin
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		return err
	}
	return cmd.Process.Release()
}

// scoped returns the systemd-run arguments that start the cleanup in a transient scope, and false when this process does not run inside a
// systemd unit or systemd cannot start a scope here. It adds the variables that reach the user's systemd to env.
func scoped(env map[string]string) ([]string, bool) {
	if os.Getenv("INVOCATION_ID") == "" {
		return nil, false
	}
	binary, err := exec.LookPath("systemd-run")
	if err != nil {
		log.Warn().Msg("An uninstall cleanup was left in its service's control group because systemd-run was not found, so stopping the " +
			"service can end it")
		return nil, false
	}
	base := []string{binary}
	if os.Geteuid() != 0 {
		base = append(base, "--user")
		runtime := env["XDG_RUNTIME_DIR"]
		if runtime == "" {
			runtime = filepath.Join("/run/user", strconv.Itoa(os.Getuid()))
			env["XDG_RUNTIME_DIR"] = runtime
		}
		if env["DBUS_SESSION_BUS_ADDRESS"] == "" {
			if bus := filepath.Join(runtime, "bus"); fsx.Lexists(bus) {
				env["DBUS_SESSION_BUS_ADDRESS"] = "unix:path=" + bus
			}
		}
	}
	base = append(base, "--scope", "--quiet", "--collect")
	ctx, cancel := context.WithTimeout(context.Background(), probeWait)
	defer cancel()
	probe := exec.CommandContext(ctx, binary, append(base[1:], "--unit", "icebath-uninstall-probe-"+strs.Random(8), "--", proc.Shell(), "-c",
		"exit 0")...)
	probe.Env = proc.Environ(env)
	if err := probe.Run(); err != nil {
		log.Warn().Err(err).Msg("An uninstall cleanup was left in its service's control group because systemd did not start a scope, so " +
			"stopping the service can end it")
		return nil, false
	}
	return append(base, "--unit", "icebath-uninstall-"+strs.Random(8), "--"), true
}
