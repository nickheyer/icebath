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

// finishScript is the POSIX cleanup script. Arguments: log path, wait PID, then rm:<path> or rmdir:<path> entries. It waits for
// stdin EOF (icebath exit) and up to one hour for the wait PID, which counts as running while it can be signaled or while ps lists it
// (a process owned by another user refuses the signal). It does not follow symlinks on rm.
const finishScript = `log=$1
wait=$2
shift 2
cat >/dev/null
if [ "$wait" -gt 0 ] 2>/dev/null;then
	n=0
	while { kill -0 "$wait" 2>/dev/null || ps -p "$wait" >/dev/null 2>&1; } && [ "$n" -lt 3600 ];do
		sleep 1
		n=$((n + 1))
	done
fi
run_cleanup() {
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
			if rmdir -- "$path" 2>/dev/null;then
				printf 'Removed empty folder %s\n' "$path"
			fi
			;;
		esac
	done
}
if [ -n "$log" ] && [ ! -L "$log" ];then
	run_cleanup "$@" >>"$log" 2>&1
else
	run_cleanup "$@" >/dev/null 2>&1
fi
`

// probeWait limits how long the systemd scope check may run.
const probeWait = 5 * time.Second

// launch starts the cleanup script in a new session so closing the terminal does not terminate it. Inside a systemd unit, it uses a
// transient scope if supported.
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

// scoped returns systemd-run arguments for a transient scope, or false if not in a systemd unit or scope creation fails. It populates
// user systemd environment variables in env.
func scoped(env map[string]string) ([]string, bool) {
	if os.Getenv("INVOCATION_ID") == "" {
		return nil, false
	}
	binary, err := exec.LookPath("systemd-run")
	if err != nil {
		log.Warn().Msg("Uninstall cleanup remains in the service cgroup because systemd-run was not found; stopping the service may cancel it")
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
		log.Warn().Err(err).Msg("Uninstall cleanup remains in the service cgroup because systemd failed to start a scope; stopping the service may cancel it")
		return nil, false
	}
	return append(base, "--unit", "icebath-uninstall-"+strs.Random(8), "--"), true
}
