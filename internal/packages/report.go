package packages

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/logs"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Tone classifies the severity or emphasis of a Reporter output line.
type Tone int

const (
	TonePlain Tone = iota
	// Step heading.
	ToneStep
	ToneGood
	ToneWarn
	ToneBad
	// Supplemental detail such as a file path.
	ToneDim
)

// Reporter receives live progress and status output during package operations.
type Reporter interface {
	// Appends a status or outcome line.
	Line(text string, tone Tone)
	// Updates an ephemeral single-line status (no-op outside a terminal).
	Status(text string)
	// Reports whether output is an interactive terminal and its column width.
	Terminal() (bool, int)
}

// quiet is a no-op Reporter used for non-interactive operations.
type quiet struct{}

func (quiet) Line(string, Tone)     {}
func (quiet) Status(string)         {}
func (quiet) Terminal() (bool, int) { return false, 0 }

// reporter returns r if non-nil, or a no-op Reporter.
func reporter(r Reporter) Reporter {
	if r == nil {
		return quiet{}
	}
	return r
}

// failed reports err to r and records the failure in the active receipt.
func failed(ctx context.Context, r Reporter, name string, err error) {
	r.Line(err.Error(), ToneBad)
	if ie, ok := errors.AsType[*InstallError](err); ok && ie.Log != "" && receiptOf(ctx) != nil {
		r.Line("See History for full output.", ToneDim)
	}
	receiptOf(ctx).failed(name, err)
}

// progress formats download, unpack, and verification updates for interactive and non-interactive reporters.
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

func (p *progress) show(line string) {
	if live, _ := p.r.Terminal(); live {
		p.r.Status(line)
		return
	}
	p.r.Line(line, ToneDim)
}

// report formats a stage transition or throttled download percentage update.
func (p *progress) report(stage string, done, total int64, label string) {
	p.fetched = true
	switch stage {
	case "unpack":
		p.last, p.lastTime = 0, time.Time{}
		suffix := ""
		if label != "" {
			suffix = " " + label
		}
		p.show(fmt.Sprintf("Unpacking %s%s...", p.name, suffix))
		return
	case "verify":
		p.show(fmt.Sprintf("Checking %s...", p.name))
		return
	}
	if total <= 0 {
		return
	}
	if done < total {
		if live, _ := p.r.Terminal(); live {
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
	p.show(fmt.Sprintf("Downloading %s: %s%%, %s of %s", p.name, strs.Number(math.Round(float64(done)/float64(total)*1000)/10), strs.Size(float64(done)),
		strs.Size(float64(total))))
}

// finish clears any active terminal status line.
func (p *progress) finish() {
	if live, _ := p.r.Terminal(); live {
		p.r.Status("")
	}
}

// liveStep displays an in-progress status line and prints a completion line on success.
type liveStep struct {
	r     Reporter
	label string
	// Completion message; defaults to label when empty.
	done string
	live bool
}

// newLiveStep starts a liveStep status display; empty labels produce no output.
func newLiveStep(r Reporter, label, done string) *liveStep {
	r = reporter(r)
	s := &liveStep{r: r, label: label, done: done}
	s.live, _ = r.Terminal()
	s.live = s.live && label != ""
	switch {
	case s.live:
		r.Status(label + "...")
	case label != "":
		r.Line(label+"...", ToneDim)
	}
	return s
}

// discard clears the active status line without printing a completion message.
func (s *liveStep) discard() {
	if s.live {
		s.r.Status("")
	}
}

// close finishes the status display and prints the completion message if ok.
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
		return "", errors.New("path is not an icebath package log file")
	}
	data, err := os.ReadFile(file)
	if err != nil {
		return "", err
	}
	return strings.ToValidUTF8(string(data), "�"), nil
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
