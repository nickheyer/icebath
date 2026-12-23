package terminal

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

const (
	// How often a log reader looks for output its job appended.
	logTail = 200 * time.Millisecond
	// Largest single read of an output log.
	logChunk = 64 * 1024
)

// outputDir returns the profile folder holding the output logs of jobs that may outlive icebath.
func outputDir(cfg *config.Config) string {
	return filepath.Join(cfg.ProfileDir(cfg.Profile()), "logs", "process-output")
}

// profileLive reports whether cfg's profile folder still exists, so a write for a job of a deleted profile never recreates it.
func profileLive(cfg *config.Config) bool {
	return cfg != nil && fsx.IsDir(cfg.ProfileDir(cfg.Profile()))
}

// logFor returns the log file a local pipe-mode job writes its output to, or "" when it keeps a pipe. A pipe's read end belongs to this
// process, so when icebath ends while a job it leaves running still writes, the job's next write gets SIGPIPE and everything it printed
// is lost. A job icebath does not own (one that survives icebath, as every job of a server does) writes to a profile log instead, with
// its exit status recorded beside it, so the process that adopts it next tails the same file and collects the exit. A hosted profile
// writes nothing on this computer. Logs whose exit was recorded longer ago than results are kept are removed here; a quiet job can run
// longer than that, so only a recorded exit retires a log.
func (r *Jobs) logFor(cfg *config.Config, id string, persist bool) string {
	if r.owns(persist) || !profileLive(cfg) {
		return ""
	}
	if _, hosted := Hosted(cfg); hosted {
		return ""
	}
	dir := outputDir(cfg)
	if err := fsx.MakeUserDir(dir, 0o700); err != nil {
		log.Warn().Err(err).Msg("Could not create the background process output folder, so the process writes to a pipe")
		return ""
	}
	exits, _ := filepath.Glob(filepath.Join(dir, "proc_*.exit"))
	for _, exit := range exits {
		if st, err := os.Stat(exit); err == nil && time.Since(st.ModTime()) > receiptAge {
			os.Remove(strings.TrimSuffix(exit, ".exit") + ".log")
			os.Remove(exit)
		}
	}
	return filepath.Join(dir, id+".log")
}

// adoptable returns a checkpointed log path when it names a job log in cfg's own output folder, else "".
func adoptable(cfg *config.Config, path string) string {
	if path == "" || filepath.Dir(path) != outputDir(cfg) || filepath.Ext(path) != ".log" ||
		!receiptName().MatchString(strings.TrimSuffix(filepath.Base(path), ".log")) {
		return ""
	}
	return path
}

// exitPath returns the file beside an output log where the job's shell records its exit status.
func exitPath(logPath string) string {
	return strings.TrimSuffix(logPath, ".log") + ".exit"
}

// openLog opens an output log for appending, readable only by this user, as the job's standard output and error.
func openLog(logPath string) (*os.File, error) {
	return os.OpenFile(logPath, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o600)
}

// recordExit prefixes script so its shell writes its exit status beside the log as it exits: a process that adopts the job after its
// spawner is gone has no process handle to wait on.
func recordExit(logPath, script string) string {
	return "__icebath_exit_file=" + strs.Quote(filepath.ToSlash(exitPath(logPath))) +
		"; trap 'printf \"%s\\n\" \"$?\" > \"$__icebath_exit_file\"' EXIT\n" + script
}

// recordedExit returns the exit status a job's shell recorded beside its log, or nil when none was recorded.
func recordedExit(logPath string) *int {
	data, err := os.ReadFile(exitPath(logPath))
	if err != nil {
		return nil
	}
	code, err := strconv.Atoi(strings.TrimSpace(strings.TrimPrefix(string(data), "\ufeff")))
	if err != nil {
		return nil
	}
	return &code
}

// tailLog reads j's output log until its process ends. A job this process spawned takes its exit from its process handle; an adopted
// job takes the exit its shell recorded, or is lost (-1) when none was recorded because it was killed past the trap. A reconcile that
// saw the process exit asks the reader to finish instead of reading the file itself.
func (r *Jobs) tailLog(j *Job) {
	start := newStartup(j.marker)
	dec := &decoder{}
	add := func(chunk string) {
		if chunk = start.feed(chunk); chunk != "" {
			r.ingest(j, chunk, false)
		}
	}
	j.selectable = true
	running := func() bool {
		if j.finishRequested.isSet() {
			return false
		}
		if j.proc != nil {
			_, done := j.proc.Poll()
			return !done
		}
		return fate(j.Pid, j.start) == "running"
	}
	var exited <-chan struct{}
	if j.proc != nil {
		exited = j.proc.Done()
	}
	if f, err := os.Open(j.outputLog); err != nil {
		log.Warn().Str("log", j.outputLog).Err(err).Msg("Background process output log is unreadable")
	} else {
		tick := time.NewTicker(logTail)
		buf := make([]byte, logChunk)
		drained := 0
		for {
			// Decided before the read: once the process is gone, every byte it wrote is readable.
			alive := running()
			n, err := f.Read(buf)
			if n > 0 {
				add(dec.decode(buf[:n]))
				if !alive {
					// An orphaned descendant may keep appending after the process ended, so the final drain is bounded.
					drained += n
				}
				if drained < finalDrainMax {
					continue
				}
			}
			if err != nil && !errors.Is(err, io.EOF) {
				log.Warn().Str("log", j.outputLog).Err(err).Msg("Background process output log stopped being readable")
				break
			}
			if !alive {
				break
			}
			select {
			case <-r.t.ctx.Done():
				// Shutting down: the job keeps running and the next icebath process adopts its log.
				tick.Stop()
				f.Close()
				return
			case <-exited:
				exited = nil
			case <-tick.C:
			}
		}
		tick.Stop()
		f.Close()
	}
	if j.proc != nil {
		r.finishReader(j, dec, start, add, func() error { _, err := j.proc.Wait(0); return err }, func() *int {
			code, done := j.proc.Poll()
			if !done {
				return nil
			}
			return &code
		})
		return
	}
	add(dec.finish())
	add(start.flush())
	if code := recordedExit(j.outputLog); code != nil {
		r.finish(j, code, "exited", "", true)
		return
	}
	code := -1
	r.finish(j, &code, "lost", "backend_lost", true)
}
