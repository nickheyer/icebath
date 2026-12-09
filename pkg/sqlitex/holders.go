package sqlitex

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/nickheyer/icebath/v2/pkg/fsx"
)

// foreignBudget bounds one scan of the files other processes have open. One question about one process can wait in the kernel for good,
// such as a look at a file on a network share whose server went away, so the scan runs on a goroutine of its own and the caller stops
// waiting at the budget. A scan cut short can't prove that nothing holds the database, so it ends as an unsure holder
const foreignBudget = 30 * time.Second

// foreignDeleted is the text Linux puts after the path of an open file whose name was removed
const foreignDeleted = " (deleted)"

// Holder is a process that has a database or one of the files SQLite keeps beside it open, or, when Unsure, something a scan of open
// files could not inspect, which may have them open
type Holder struct {
	// PID is the process id. An unsure entry that names no process has a zero PID
	PID int
	// Target is the file the process has open, as the system names it, or why the scan could not inspect a process or a file when the
	// entry is unsure
	Target string
	// Unsure reports that the scan could not inspect a process, a file it has open, or the open files of every process
	Unsure bool
}

// Foreign lists the other processes of this computer that have the database at path, its write-ahead log, its shared memory or its
// rollback journal open, so a task that rewrites the file can refuse to run under them. The path is made absolute with its links
// followed, because the system names an open file by the path its links lead to. A process counts by the identity of the file it holds,
// whatever path the system gives for it, and so does one that holds a removed or replaced copy of one of those files on the database's
// device. This process is never listed.
//
// The scan fails closed: what it can't read comes back as an unsure Holder rather than as quiet. A file of the database it can't look at,
// a list of processes it can't read, a system that names no open files of other processes, and a scan that ran past foreignBudget are
// unsure entries with no PID. A process whose open files can't be read is an unsure entry only when suspect reports that it may hold the
// database, because a user can't read the open files of most processes of other users. A nil suspect counts none of them.
//
// Linux reads /proc. macOS asks the kernel for the open files of each process. Windows asks the Restart Manager, which names every
// process using a file, once for each file of the database. Every other system gives one unsure entry
func Foreign(path string, suspect func(pid int) bool) []Holder {
	if suspect == nil {
		suspect = func(int) bool { return false }
	}
	var stop atomic.Bool
	done := make(chan []Holder, 1)
	go func() { done <- foreignScan(path, suspect, &stop) }()
	timer := time.NewTimer(foreignBudget)
	defer timer.Stop()
	select {
	case found := <-done:
		return found
	case <-timer.C:
		// The scan stops at its next check, which comes as soon as the kernel answers the question it waits on
		stop.Store(true)
		return []Holder{{Unsure: true, Target: fmt.Sprintf("the scan of the files other processes have open took longer than %s, so it "+
			"was stopped", foreignBudget)}}
	}
}

// foreignFamily returns the database path made absolute with its links followed, then the write-ahead log, the shared memory and the
// rollback journal beside it
func foreignFamily(path string) []string {
	resolved := fsx.Resolved(path)
	family := []string{resolved}
	for _, sidecar := range sidecars {
		family = append(family, resolved+sidecar)
	}
	return family
}

// foreignKnown reports whether the file system reported an identity for a file: a zero device or a zero file number is one it did not
// report, as some network file systems do for every file, which says nothing about which open file is that file (upstream
// stat_db_file_identity)
func foreignKnown(dev, ino uint64) bool {
	return dev != 0 && ino != 0
}

// foreignGone reports whether a look at a process or one of its open files failed because the process ended or closed the file meanwhile,
// which leaves nothing that holds the database
func foreignGone(err error) bool {
	return errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ESRCH) || errors.Is(err, syscall.EBADF)
}

// Describe names a process for a person, the way a refusal lists the processes in its way: PID 123 (icebath server), the base name of its
// program and its arguments with every run of white space made one space, or PID 123 (command line unavailable) when the system does not
// give its command line
func Describe(pid int) string {
	argv := Argv(pid)
	if len(argv) == 0 {
		return fmt.Sprintf("PID %d (command line unavailable)", pid)
	}
	words := append([]string{foreignBase(argv[0])}, argv[1:]...)
	return fmt.Sprintf("PID %d (%s)", pid, strings.Join(strings.Fields(strings.Join(words, " ")), " "))
}

// foreignBase returns the base name of the program a command line starts with, empty for an empty first word
func foreignBase(program string) string {
	if program == "" {
		return ""
	}
	return filepath.Base(program)
}

// SameProgram reports whether the command line runs the program this process runs: the base name of its first word is the base name of
// this process's program file, without regard to case or to a .exe ending. It is the judgement for a process whose open files can't be
// read when the caller knows nothing more of it, as a process running another program does not hold a database this program keeps
func SameProgram(argv []string) bool {
	if len(argv) == 0 || argv[0] == "" {
		return false
	}
	exe, err := os.Executable()
	if err != nil {
		return false
	}
	return foreignProgram(argv[0]) == foreignProgram(exe)
}

// foreignProgram returns the base name of a program file, in lower case and without a .exe ending
func foreignProgram(path string) string {
	return strings.TrimSuffix(strings.ToLower(foreignBase(path)), ".exe")
}

// LiveWriter reports whether a process other than the caller may be writing the database at path, so a repair, a vacuum or a checkpoint
// of the file has no proof that it has the file alone. Any holder Foreign finds counts, unsure ones too, because the lock probe after it
// can't see a reader of a rollback journal database and can't run at all on a damaged file, the states those tasks run in. With no
// holder found, one connection asks for the file alone: the exclusive locking mode, then BEGIN IMMEDIATE and ROLLBACK, waiting for
// nobody. SQLite answering that the database is busy or locked means another connection has it, in another process or in this one. A
// file that is missing or damaged, with no holder found, is written by nobody. A context that ends before the probe answers proves
// nothing, so it counts as a writer. The caller closes its own connections to the file first, as they would count too
func LiveWriter(ctx context.Context, path string, suspect func(pid int) bool) bool {
	if len(Foreign(path, suspect)) > 0 {
		return true
	}
	addr, err := URI(path, "mode=rw&_pragma=busy_timeout(0)")
	if err != nil {
		return false
	}
	conn, release, err := open(ctx, addr)
	if err != nil {
		return busy(err) || ctx.Err() != nil
	}
	defer release()
	// The locking mode goes back to normal before the connection closes, so the file is never left pinned
	defer conn.ExecContext(context.WithoutCancel(ctx), "PRAGMA locking_mode=NORMAL")
	for _, statement := range []string{"PRAGMA locking_mode=EXCLUSIVE", "BEGIN IMMEDIATE", "ROLLBACK"} {
		if _, err := conn.ExecContext(ctx, statement); err != nil {
			return busy(err) || ctx.Err() != nil
		}
	}
	return false
}
