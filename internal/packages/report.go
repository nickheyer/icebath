package packages

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/logs"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Tone says what a Reporter output line is.
type Tone int

const (
	// A plain line with no particular role.
	TonePlain Tone = iota
	// Step heading.
	ToneStep
	// A step or check that succeeded.
	ToneGood
	// A problem that did not stop the operation.
	ToneWarn
	// A failure.
	ToneBad
	// Supplemental detail such as a file path.
	ToneDetail
)

// Reporter receives progress and outcome lines during package operations.
type Reporter interface {
	// Appends a status or outcome line.
	Line(text string, tone Tone)
	// Replaces the ephemeral progress status, a no-op when the receiver takes no Status updates.
	Status(text string)
	// Reports whether the receiver takes ephemeral Status updates. A receiver that does not gets progress as lines instead.
	Live() bool
}

// Stages of a program's progress updates.
const (
	// StageStep is a labelled step of the run, such as resolving Python packages.
	StageStep = "step"
	// StageDownload is downloading an archive of a program, with its bytes counted.
	StageDownload = "download"
	// StageUnpack is unpacking a downloaded archive.
	StageUnpack = "unpack"
	// StageVerify is checking that an installed program works.
	StageVerify = "verify"
)

// Advance is one typed progress update. It replaces the previous one of the run.
type Advance struct {
	// Stage says what the update is about: StageStep, StageDownload, StageUnpack or StageVerify.
	Stage string
	// Program is the program or Python set the update is about, empty for a step of the whole run.
	Program string
	// Done and Total count the bytes of a download, zero for the other stages.
	Done, Total int64
	// Text says the update in one line, empty when the update clears the progress.
	Text string
}

// Progressing is a Reporter that takes typed progress updates, which it gets instead of Status text when a program downloads, unpacks
// or is checked, or a labelled step starts.
type Progressing interface {
	Reporter
	Progress(update Advance)
}

// Recorder is a Reporter that takes the record of a run as the run makes it, so its receiver shows each outcome without reading lines.
type Recorder interface {
	Reporter
	// Stepped tells the outcome of one program or Python set.
	Stepped(step Step)
	// Warned tells a problem that did not fail the run.
	Warned(message string)
	// Refused tells why the run refused to install a program.
	Refused(detail string)
}

// quiet is a no-op Reporter used for non-interactive operations.
type quiet struct{}

func (quiet) Line(string, Tone) {}
func (quiet) Status(string)     {}
func (quiet) Live() bool        { return false }

// reporter returns r if non-nil, or a no-op Reporter.
func reporter(r Reporter) Reporter {
	if r == nil {
		return quiet{}
	}
	return r
}

// told sends update to r: typed to a Progressing receiver, as Status text to a live one, and as a detail line to any other. An update
// that clears the progress reaches only the first two.
func told(r Reporter, update Advance) {
	switch typed, ok := r.(Progressing); {
	case ok:
		typed.Progress(update)
	case r.Live():
		r.Status(update.Text)
	case update.Text != "":
		r.Line(update.Text, ToneDetail)
	}
}

// failed reports err to r and records the failure in the active receipt.
func failed(ctx context.Context, r Reporter, name string, err error) {
	r.Line(err.Error(), ToneBad)
	if ie, ok := errors.AsType[*InstallError](err); ok && ie.Log != "" && receiptOf(ctx) != nil {
		r.Line("/programs log shows the full output.", ToneDetail)
	}
	receiptOf(ctx).failed(name, err)
}

// progress formats download, unpack, and verification updates as typed updates, Status updates or lines.
type progress struct {
	r        Reporter
	name     string
	last     int64
	lastTime time.Time
	// Tracks whether any stage progress was emitted.
	fetched bool
}

func newProgress(r Reporter, name string) *progress {
	return &progress{r: reporter(r), name: name}
}

// tell sends one update of stage about the program.
func (p *progress) tell(stage string, done, total int64, line string) {
	told(p.r, Advance{Stage: stage, Program: p.name, Done: done, Total: total, Text: line})
}

// streaming reports whether the receiver takes updates as they come rather than as lines.
func (p *progress) streaming() bool {
	_, typed := p.r.(Progressing)
	return typed || p.r.Live()
}

// report formats a stage transition or throttled download percentage update.
func (p *progress) report(stage string, done, total int64, label string) {
	p.fetched = true
	switch stage {
	case StageUnpack:
		p.last, p.lastTime = 0, time.Time{}
		suffix := ""
		if label != "" {
			suffix = " " + label
		}
		p.tell(StageUnpack, 0, 0, fmt.Sprintf("Unpacking %s%s...", p.name, suffix))
		return
	case StageVerify:
		p.tell(StageVerify, 0, 0, fmt.Sprintf("Checking %s...", p.name))
		return
	}
	if total <= 0 {
		return
	}
	if done < total {
		if p.streaming() {
			if now := time.Now(); !p.lastTime.IsZero() && now.Sub(p.lastTime) < 100*time.Millisecond {
				return
			} else {
				p.lastTime = now
			}
		} else if done-p.last < 4<<20 {
			return
		}
	}
	p.last = done
	p.tell(StageDownload, done, total, fmt.Sprintf("Downloading %s: %s%%, %s of %s", p.name,
		strs.Number(math.Round(float64(done)/float64(total)*1000)/10), strs.Size(float64(done)), strs.Size(float64(total))))
}

// finish clears the progress status.
func (p *progress) finish() {
	if p.streaming() {
		p.tell(StageStep, 0, 0, "")
	}
}

// liveStep reports an in-progress step as a progress update and sends a completion line on success.
type liveStep struct {
	r     Reporter
	label string
	// Completion message, the label when empty
	done string
	live bool
}

// newLiveStep starts a liveStep. An empty label produces no output.
func newLiveStep(r Reporter, label, done string) *liveStep {
	r = reporter(r)
	s := &liveStep{r: r, label: label, done: done}
	_, typed := r.(Progressing)
	s.live = (typed || r.Live()) && label != ""
	if label != "" {
		told(r, Advance{Stage: StageStep, Text: label + "..."})
	}
	return s
}

// discard clears the step's progress without sending a completion message.
func (s *liveStep) discard() {
	if s.live {
		told(s.r, Advance{Stage: StageStep})
	}
}

// close finishes the step and sends the completion message if ok.
func (s *liveStep) close(ok bool) {
	s.discard()
	if ok && s.label != "" {
		s.r.Line(cmp.Or(s.done, s.label)+".", ToneGood)
	}
}

// Maximum failure logs retained per profile.
const logsKept = 20

// logsDir returns the package failure logs directory for cfg, or the shared logs directory without a profile.
func logsDir(cfg *config.Config) string {
	if cfg.Profile() != "" {
		return filepath.Join(cfg.ProfileDir(cfg.Profile()), "logs", "programs")
	}
	return filepath.Join(cfg.Dir(), "logs", "programs")
}

// logsDir returns the package failure logs directory for cfg or the host config.
func (h *Packages) logsDir(cfg *config.Config) string {
	return logsDir(cmp.Or(cfg, h.config))
}

// Keep writes masked failure output for a step to the profile's package logs directory and returns the file path.
func Keep(cfg *config.Config, step, output string) string {
	return keepLog(logsDir(cfg), step, output)
}

// keepLog writes masked output to a timestamped log file in dir and prunes old logs beyond logsKept.
func keepLog(dir, step, output string) string {
	if strings.TrimSpace(output) == "" {
		return ""
	}
	path := filepath.Join(dir, fmt.Sprintf("%s-%s-%s.log", time.Now().UTC().Format("20060102T150405Z"), step, strs.Random(8)))
	if logs.Note(path, output) != nil {
		return ""
	}
	entries, _ := os.ReadDir(dir)
	var kept []string
	for _, e := range entries {
		if !e.IsDir() && strings.HasSuffix(e.Name(), ".log") {
			kept = append(kept, e.Name())
		}
	}
	slices.Sort(kept)
	for _, stale := range kept[:max(0, len(kept)-logsKept)] {
		os.Remove(filepath.Join(dir, stale))
	}
	return path
}

// Kept returns sorted paths of retained package log files for cfg, oldest first.
func Kept(cfg *config.Config) []string {
	dir := logsDir(cfg)
	entries, _ := os.ReadDir(dir)
	var out []string
	for _, e := range entries {
		if !e.IsDir() && strings.HasSuffix(e.Name(), ".log") {
			out = append(out, filepath.Join(dir, e.Name()))
		}
	}
	slices.Sort(out)
	return out
}

// Log reads a retained log file inside the profile's package logs directory.
func (h *Packages) Log(cfg *config.Config, path string) (string, error) {
	dir, err := filepath.Abs(h.logsDir(cfg))
	if err != nil {
		return "", err
	}
	file, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	if filepath.Dir(file) != dir || !strings.HasSuffix(file, ".log") {
		return "", errors.New("That is not the log of a program step of this profile. /programs history names the logs.")
	}
	data, err := os.ReadFile(file)
	if errors.Is(err, fs.ErrNotExist) {
		return "", errors.New("That log is gone: the profile keeps the logs of its last " + strconv.Itoa(logsKept) + " failed steps.")
	}
	if err != nil {
		return "", fmt.Errorf("Failed to read the log: %w", err)
	}
	return strings.ToValidUTF8(string(data), "�"), nil
}

// How much of the end of a failure log the outcome of a failed step carries: at most tailLines lines of the last tailBytes bytes.
const (
	tailLines = 30
	tailBytes = 8 << 10
)

// Tail returns the end of the failure log at path, at most tailLines lines, so the outcome of a failed step says why it failed without
// a second request. It is empty when there is no log or it cannot be read.
func Tail(path string) string {
	if path == "" {
		return ""
	}
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return ""
	}
	from := max(info.Size()-tailBytes, 0)
	data := make([]byte, info.Size()-from)
	if _, err := f.ReadAt(data, from); err != nil && !errors.Is(err, io.EOF) {
		return ""
	}
	lines := strings.Split(strings.TrimRight(strings.ToValidUTF8(string(data), "�"), "\n"), "\n")
	if from > 0 && len(lines) > 1 {
		// The first line read is cut somewhere in its middle.
		lines = lines[1:]
	}
	return strings.Join(lines[max(len(lines)-tailLines, 0):], "\n")
}

// verbose reports whether child tool output should be verbose via ICEBATH_VERBOSE or CI env vars.
func verbose(cfg *config.Config) bool {
	switch v := strings.ToLower(strings.TrimSpace(cfg.Getenv("ICEBATH_VERBOSE"))); v {
	case "1", "true", "yes", "on":
		return true
	case "0", "false", "no", "off":
		return false
	}
	for _, key := range []string{"CI", "GITHUB_ACTIONS"} {
		switch v := strings.ToLower(strings.TrimSpace(cfg.Getenv(key))); v {
		case "", "0", "false", "no", "off":
		default:
			return true
		}
	}
	return false
}
