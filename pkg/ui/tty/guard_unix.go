//go:build linux || darwin || freebsd || netbsd || openbsd || dragonfly || solaris || illumos || aix

package tty

import (
	"errors"
	"os"
	"os/exec"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"

	"github.com/nickheyer/icebath/v2/pkg/proc"
)

// shellGuard is the guard script for a POSIX shell. It uses descriptor 3 for the control lines, 4 for its answer, 5 for the capture, 6 for
// the real stderr, and 7 and 8 for the terminal input and output, and it gets the shell program as $0. The script ignores the signals meant
// for the program. A mover copies the capture into the holder's input and never stops early, and the controller reads the control lines
// and adds its own lines to that same input: the marker and a letter. The letter is d when the control reports that the session ended, t
// two seconds after that or when the control closes, and x when the program is gone without a d, followed by a letter for each failed
// step. The program writes the marker and e to stderr at a clean end, and the mover adds the marker and c when the capture ends. The holder
// keeps every byte until it sees d together with e or c, or sees t or x. Then it shows the bytes it kept, answers unless the program is
// gone, and passes the rest through with the markers cut out until its input ends. When the controller ends with q, or is gone, the holder
// shows nothing. A timer is a child subshell that sends ALRM to the controller while the controller sleeps in wait. The controller signals
// only children that it has not reaped, and a timer that gets USR2 kills its own sleep only when the signal cut its wait short, which is
// before the timer reaps that sleep.
const shellGuard = `trap '' INT TERM HUP QUIT TSTP TTIN TTOU WINCH PIPE
m=$` + guardMarkerEnv + `
reap() {
	wait "$1"
	[ $? -le 128 ] || wait "$1"
}
alarm() {
	stop=
	trap 'stop=1' USR2
	for t in "$2" "$3"; do
		[ -z "$stop" ] || return
		sleep "$t" &
		s=$!
		if [ -n "$stop" ]; then
			kill -s KILL "$s" 2>/dev/null
			return
		fi
		wait "$s"
		slept=$?
		if [ -n "$stop" ]; then
			[ "$slept" -le 128 ] || kill -s KILL "$s" 2>/dev/null
			return
		fi
		[ "$slept" -ne 0 ] || break
	done
	kill -s ALRM "$1" 2>/dev/null
}
{
	self=$(exec "$0" -c 'echo "$PPID"')
	timed=
	trap 'timed=1' ALRM
	{ cat <&5; printf '%sc\n' "$m"; } &
	mover=$!
	modes= undo= end=
	while IFS= read -r line <&3; do
		case $line in
		m*) modes=${line#m} ;;
		u*) undo=${line#u} ;;
		d|q) end=$line; break ;;
		esac
	done
	case $end in
	d)
		printf '%sd\n' "$m"
		( while IFS= read -r line <&3; do :; done ) >/dev/null &
		closed=$!
		( alarm "$self" 2 2 ) >/dev/null &
		timer=$!
		wait "$closed"
		[ -n "$timed" ] || kill -s USR2 "$timer" 2>/dev/null
		reap "$timer"
		printf '%st\n' "$m"
		reap "$closed"
		;;
	'')
		lost=
		printf '%b' "$undo" >&8 || lost=u
		[ -z "$modes" ] || stty $modes <&7 >/dev/null 2>&1 || lost=${lost}m
		( alarm "$self" 0.3 1 ) >/dev/null &
		timer=$!
		wait "$mover"
		[ -n "$timed" ] || kill -s USR2 "$timer" 2>/dev/null
		reap "$timer"
		printf '%sx%s\n' "$m" "$lost"
		;;
	esac
} | {
	nl='
'
	held= live= ended= seen= ack= shown=1 lost=
	while :; do
		line=
		if IFS= read -r line; then end=$nl; else end=; [ -n "$line" ] || break; fi
		case $line in
		*"$m"[dectx]*)
			text=${line%%"$m"*}
			rest=${line#*"$m"}
			kind=${rest%"${rest#?}"}
			if [ -n "$live" ]; then
				printf '%s' "$text" >&6 || shown=
			else
				held=$held$text
			fi
			case $kind in
			d) ended=1 ;;
			e|c) seen=1 ;;
			x) lost=${rest#?} ;;
			esac
			if [ -z "$live" ]; then
				if [ "$kind" = t ] || [ "$kind" = x ] || { [ -n "$ended" ] && [ -n "$seen" ]; }; then
					printf '%s' "$held" >&6 || shown=
					held= live=1
					[ "$kind" = x ] || printf '\001' >&4 || ack=1
				fi
			fi
			;;
		*)
			if [ -n "$live" ]; then
				printf '%s' "$line$end" >&6 || shown=
			else
				held=$held$line$end
			fi
			;;
		esac
	done
	[ -n "$live" ] || exit 0
	fails=
	case $lost in *u*) fails='writing the terminal undo: the terminal could not be written' ;; esac
	case $lost in *m*) fails=${fails:+$fails$nl}'restoring the terminal modes: stty did not take them' ;; esac
	[ -z "$ack" ] || fails=${fails:+$fails$nl}'acknowledging the end: the program no longer reads the answer'
	[ -n "$shown" ] || fails=${fails:+$fails$nl}'showing captured stderr: the real stderr could not be written'
	[ -n "$fails" ] || exit 0
	printf 'icebath: terminal guard: %s\n' "$fails" >&6
	exit 1
}
`

// guardCommand returns the guard command. The system shell runs the script with the shell itself as $0, and the controller runs $0 once
// to learn its own process ID.
func guardCommand() *exec.Cmd {
	shell := proc.Shell()
	return exec.Command(shell, "-c", shellGuard, shell)
}

// Second descriptor for the stderr the program started with
func dupStderr() (*os.File, error) {
	fd, err := unix.Dup(2)
	if err != nil {
		return nil, err
	}
	unix.CloseOnExec(fd)
	return os.NewFile(uintptr(fd), "stderr"), nil
}

// Points descriptor 2 at the capture pipe and closes the pipe end, the runtime's own crash reports landing there too
func redirectStderr(w *os.File) error {
	return errors.Join(unix.Dup2(int(w.Fd()), 2), w.Close())
}

// Points descriptor 2 back at the stderr the program started with and closes the second descriptor
func restoreStderr(real *os.File) error {
	return errors.Join(unix.Dup2(int(real.Fd()), 2), real.Close())
}

// Starts the guard with the files at descriptors 3 onward, in the program's process group so job control stops both
func spawnGuard(cmd *exec.Cmd, files []*os.File) error {
	cmd.ExtraFiles = files
	return cmd.Start()
}

// saveOrig stores in t.orig the modes that the program found on the input end, written as stty arguments that restore everything raw
// mode changes.
func (t *ttyState) saveOrig() error {
	tio, err := unix.IoctlGetTermios(int(t.in.Fd()), ioctlGetTermios)
	if err != nil {
		return err
	}
	var args []string
	flag := func(on bool, name string) {
		if !on {
			name = "-" + name
		}
		args = append(args, name)
	}
	flag(tio.Iflag&unix.IGNBRK != 0, "ignbrk")
	flag(tio.Iflag&unix.BRKINT != 0, "brkint")
	flag(tio.Iflag&unix.PARMRK != 0, "parmrk")
	flag(tio.Iflag&unix.ISTRIP != 0, "istrip")
	flag(tio.Iflag&unix.INLCR != 0, "inlcr")
	flag(tio.Iflag&unix.IGNCR != 0, "igncr")
	flag(tio.Iflag&unix.ICRNL != 0, "icrnl")
	flag(tio.Iflag&unix.IXON != 0, "ixon")
	flag(tio.Oflag&unix.OPOST != 0, "opost")
	flag(tio.Lflag&unix.ECHO != 0, "echo")
	flag(tio.Lflag&unix.ECHONL != 0, "echonl")
	flag(tio.Lflag&unix.ICANON != 0, "icanon")
	flag(tio.Lflag&unix.ISIG != 0, "isig")
	flag(tio.Lflag&unix.IEXTEN != 0, "iexten")
	flag(tio.Cflag&unix.PARENB != 0, "parenb")
	size := "cs8"
	switch tio.Cflag & unix.CSIZE {
	case unix.CS5:
		size = "cs5"
	case unix.CS6:
		size = "cs6"
	case unix.CS7:
		size = "cs7"
	}
	args = append(args, size, "min", strconv.Itoa(int(tio.Cc[unix.VMIN])), "time", strconv.Itoa(int(tio.Cc[unix.VTIME])))
	t.orig = strings.Join(args, " ")
	return nil
}
