package terminal

import (
	"context"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/nickheyer/icebath/v2/pkg/strs"
)

const (
	// Interval between reads of a sandbox job's log.
	pollEvery = 2 * time.Second
	// How long a sandbox job's polls may fail to reach it (the computer it runs on restarting its app, a connection blip, a permission
	// asked again) before it is reported lost.
	unreachableGiveUp = 2 * time.Minute
)

// Unreacher is an Environment whose far side can refuse or miss a command, such as the user's own computer through their app, so a
// background job's poll that got such an answer never reached the job and is no exit.
type Unreacher interface {
	Unreached(result *Result) bool
}

// Asker is an Environment on a computer whose owner allows each piece of work, such as the user's own computer through their app.
// Unasked reports whether a command run under ctx would start there without asking the owner: under the grant of the tool call ctx
// belongs to, or under one the owner left standing.
type Asker interface {
	Unasked(ctx context.Context) bool
}

// pollEnv reads new log bytes and the exit status of a sandbox job until it exits, the environment is lost, or icebath shuts down.
func (r *Jobs) pollEnv(j *Job, logfile, pid, exit string) {
	ctx := r.t.ctx
	start := newStartup(j.marker)
	quotedLog, quotedPid, quotedExit := strs.Quote(logfile), strs.Quote(pid), strs.Quote(exit)
	offset := 0
	add := func(delta string) bool {
		if delta == "" {
			return true
		}
		// A kill that landed after this read already published its output snapshot, so the output stays as the kill reported it.
		if !j.addIfRunning(delta) {
			return false
		}
		r.matchPatterns(j, delta)
		return true
	}
	end := func(code *int, reason, source string) {
		add(start.flush())
		r.finish(j, code, reason, source, true)
	}
	lost := func() {
		code := -1
		end(&code, "lost", "backend_lost")
	}
	unreacher, _ := j.env.(Unreacher)
	var unreachedSince time.Time
	// unreached reports whether a reply never reached the job (skip the tick) and whether that lasted past the give-up window (the job is
	// lost, with a note in its output).
	unreached := func(result *Result) (bool, bool) {
		if unreacher == nil || !unreacher.Unreached(result) {
			unreachedSince = time.Time{}
			return false, false
		}
		if unreachedSince.IsZero() {
			unreachedSince = time.Now()
		}
		if time.Since(unreachedSince) < unreachableGiveUp {
			return true, false
		}
		j.add(fmt.Sprintf("\n[the computer running this process is not reachable: %s]\n", strings.TrimSpace(result.Output)))
		return true, true
	}
	// run executes command for this tick, reporting whether the tick goes on; a failed or lost execution ends the job as lost.
	run := func(command string, timeout time.Duration) (*Result, bool) {
		result, err := j.env.Execute(ctx, command, Exec{Cwd: "/", Timeout: timeout, Raw: true})
		if err != nil {
			if ctx.Err() == nil {
				lost()
			}
			return nil, false
		}
		switch skip, gone := unreached(result); {
		case gone:
			lost()
			return nil, false
		case skip:
			return nil, true
		}
		return result, true
	}
	for !j.Exited() {
		select {
		case <-ctx.Done():
			return
		case <-time.After(pollEvery):
		}
		// One exec per tick, because sandboxes rate-limit exec starts. Absolute paths and "/" survive the job deleting its folder.
		result, more := run(logDelta(quotedLog, offset, quotedPid, quotedExit), 10*time.Second)
		if !more {
			return
		}
		if result == nil {
			continue
		}
		reply, readable := parseLogDelta(result.Output)
		if readable {
			if reply.offset < offset {
				// The log was rotated or truncated, so the output held no longer lines up with it.
				j.mu.Lock()
				gone := j.exited
				if !gone {
					j.output = ""
					j.scrub.flush()
				}
				j.mu.Unlock()
				if gone {
					return
				}
			}
			offset = reply.size
			if !add(start.feed(reply.delta)) {
				return
			}
			if reply.code != nil {
				end(reply.code, "exited", "")
				return
			}
			continue
		}
		// A backend that mangles the combined reply still gets the exit through separate liveness and exit-file reads.
		check, more := run(fmt.Sprintf("kill -0 \"$(cat %s 2>/dev/null)\" 2>/dev/null; echo $?", quotedPid), 5*time.Second)
		if !more {
			return
		}
		if check == nil || stillRunning(check.Output) {
			continue
		}
		status, more := run("cat "+quotedExit+" 2>/dev/null", 5*time.Second)
		if !more {
			return
		}
		if status == nil {
			continue
		}
		code := recordedCode(status.Output)
		end(&code, "exited", "")
		return
	}
}

// logHeader matches the first line of a logDelta reply: log size, read offset, and "run" or "exit:<code>". ASCII digits only, bounded so
// a mangled reply cannot overflow.
var logHeader = regexp.MustCompile(`^([0-9]{1,18}) ([0-9]{1,18}) (?:(run)|exit:([0-9]{0,9}))$`)

// logReply is one parsed logDelta reply. code is nil while the job runs; once it exited it is the recorded code, or -1 when the wrapper
// recorded none.
type logReply struct {
	size   int
	offset int
	code   *int
	delta  string
}

// parseLogDelta parses a logDelta reply, reporting false when it has no usable header (the command failed, or the shell lacks a tool),
// so the caller drops it rather than act on a half-read value.
func parseLogDelta(raw string) (logReply, bool) {
	header, delta, _ := strings.Cut(raw, "\n")
	m := logHeader.FindStringSubmatch(strings.TrimSpace(header))
	if m == nil {
		return logReply{}, false
	}
	size, err := strconv.Atoi(m[1])
	if err != nil {
		return logReply{}, false
	}
	offset, err := strconv.Atoi(m[2])
	if err != nil {
		return logReply{}, false
	}
	reply := logReply{size: size, offset: offset, delta: delta}
	if m[3] == "" {
		code := -1
		if m[4] != "" {
			if n, err := strconv.Atoi(m[4]); err == nil {
				code = n
			}
		}
		reply.code = &code
	}
	return reply, true
}

// logDelta builds a shell command that reads only the log bytes written since offset (reading the whole file every poll would resend
// all output over the backend) and reports the job's status in the same exec, since sandboxes rate-limit exec starts. It prints one
// header line "<size> <offset> <status>" and then the bytes in [offset, size). The status is "run" while kill -0 on the pid file succeeds,
// else "exit:<code>" ("exit:" alone when the exit file is missing); it sits ahead of the delta, so log content cannot forge it.
//
// The status is taken before the size: the wrapper writes the exit file only after the command returned, so once the wrapper is gone its
// output is in the log and the delta of that reply is the last of it. The size is read before the tail and the tail cut at that size, so
// a growing file never sends a byte twice; a file that shrank was rotated or truncated, so the offset drops to 0. While the job runs, the
// window end is pulled back to a UTF-8 character boundary (each reply is decoded on its own, so a character split across replies would
// break watch patterns at the seam): up to 3 trailing continuation bytes wait for the next poll. After an exit no poll follows, so nothing
// is held back.
func logDelta(path string, offset int, pid, exit string) string {
	return fmt.Sprintf(`if kill -0 "$(cat %s 2>/dev/null)" 2>/dev/null; then T=run; `, pid) +
		fmt.Sprintf(`else T="exit:$(cat %s 2>/dev/null | tr -dc '0-9')"; fi; `, exit) +
		fmt.Sprintf("O=%d; ", offset) +
		fmt.Sprintf("S=$({ wc -c < %s; } 2>/dev/null | tr -dc '0-9'); ", path) +
		"S=${S:-0}; " +
		`if [ "$S" -lt "$O" ]; then O=0; fi; ` +
		`case "$T" in exit:*) ;; *) ` +
		`N=0; P=$S; while [ "$P" -gt "$O" ] && [ "$N" -lt 3 ]; do ` +
		fmt.Sprintf("B=$(tail -c +$P %s 2>/dev/null | head -c 1 | od -An -to1 | tr -dc '0-9'); ", path) +
		`case "$B" in 2[0-7][0-7]) P=$((P-1)); N=$((N+1));; *) break;; esac; done; ` +
		`if [ "$N" -gt 0 ] || [ "$P" -eq "$S" ]; then ` +
		fmt.Sprintf("B=$(tail -c +$P %s 2>/dev/null | head -c 1 | od -An -to1 | tr -dc '0-9'); ", path) +
		`case "$B" in 3[0-3][0-7]) L=2;; 3[4-5][0-7]) L=3;; 3[6-7][0-7]) L=4;; *) L=1;; esac; ` +
		`if [ "$L" -gt $((N+1)) ]; then S=$((P-1)); fi; fi; ` +
		`esac; ` +
		`echo "$S $O $T"; ` +
		fmt.Sprintf(`if [ "$S" -gt "$O" ]; then tail -c +$((O+1)) %s 2>/dev/null | head -c $((S-O)); fi`, path)
}

// stillRunning reports whether a `kill -0 ...; echo $?` reply says the job is alive; an empty reply counts as alive.
func stillRunning(output string) bool {
	out := strings.TrimSpace(output)
	lines := strings.Split(out, "\n")
	return out == "" || strings.TrimSpace(lines[len(lines)-1]) == "0"
}

// recordedCode returns the exit code the last line of an exit file's contents records, or -1 when none was recorded.
func recordedCode(output string) int {
	text := strings.TrimSpace(output)
	if text == "" {
		return -1
	}
	lines := strings.Split(text, "\n")
	code, err := strconv.Atoi(strings.TrimSpace(lines[len(lines)-1]))
	if err != nil {
		return -1
	}
	return code
}
