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

// How a line of what an operation did reads
type Tone int

const (
	TonePlain Tone = iota
	// The heading of a step
	ToneStep
	ToneGood
	ToneWarn
	ToneBad
	// Said by the way, such as where a file is
	ToneDim
)

// Where an operation tells the user what it does
type Reporter interface {
	// A line of what happened, in its tone
	Line(text string, tone Tone)
	// What goes on now, shown in place of the last status until the next line. Nobody sees it off a terminal
	Status(text string)
	// Whether a terminal shows the statuses, and how wide it is
	Terminal() (bool, int)
}

// Reporter that says nothing, for features installing on their own
type quiet struct{}

func (quiet) Line(string, Tone)     {}
func (quiet) Status(string)         {}
func (quiet) Terminal() (bool, int) { return false, 0 }

// The reporter, one saying nothing for none
func reporter(r Reporter) Reporter {
	if r == nil {
		return quiet{}
	}
	return r
}

// A failure of the run said as its lines, what went wrong with what to do, and kept as a step of its receipt with the log of all the
// program that failed said, which History opens
func failed(ctx context.Context, r Reporter, name string, err error) {
	r.Line(err.Error(), ToneBad)
	if ie, ok := errors.AsType[*InstallError](err); ok && ie.Log != "" && receiptOf(ctx) != nil {
		r.Line("History shows all it said.", ToneDim)
	}
	receiptOf(ctx).failed(name, err)
}

// Download, unpack and check of one package as the user watches: redrawn in place on a terminal, a line every 4 MB off one
type progress struct {
	r        Reporter
	name     string
	last     int64
	lastTime time.Time
	// Something was fetched, so the install says when it is done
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

// One step of the install: download with its bytes, unpack or verify with the archive it is on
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

// Clears the progress so the verdict line starts clean
func (p *progress) finish() {
	if live, _ := p.r.Terminal(); live {
		p.r.Status("")
	}
}

// A step a user watches behind one status line that names it, said as done once it succeeds. Its failure is said by what it returns
type liveStep struct {
	r     Reporter
	label string
	// What the success line says, the label when empty
	done string
	live bool
}

// Opens the status of a labelled step. An empty label runs silently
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

// Clears the status without a verdict, for a step that failed or runs again
func (s *liveStep) discard() {
	if s.live {
		s.r.Status("")
	}
}

// Ends the status, saying the step is done when it succeeded
func (s *liveStep) close(ok bool) {
	s.discard()
	if ok && s.label != "" {
		s.r.Line(cmp.Or(s.done, s.label)+".", ToneGood)
	}
}

// Logs of failed steps kept in the logs folder
const logsKept = 20

// Folder the whole output of the failed steps of a profile's runs is kept in, among the logs of the profile. The shared logs folder while
// no profile is in use
func logsDir(cfg *config.Config) string {
	if cfg.Profile() != "" {
		return filepath.Join(cfg.ProfileDir(cfg.Profile()), "logs", "programs")
	}
	return filepath.Join(cfg.Dir(), "logs", "programs")
}

// Folder of the logs of the failed steps of the profile of the settings, those of this host's when there are none
func (h *Packages) logsDir(cfg *config.Config) string {
	return logsDir(cmp.Or(cfg, h.config))
}

// Keeps the whole output of a failed step a feature of the profile ran, such as the npm install of a language server or the system
// packages of the agent desktop, in the profile's logs folder where Log reads it. The file, empty when there is no output or it could not
// be written
func Keep(cfg *config.Config, step, output string) string {
	return keepLog(logsDir(cfg), step, output)
}

// Keeps the whole output of a failed step in a file of its own in the folder, masked and made as every log of icebath is, the oldest past
// the limit removed. The file, empty when there is no output or it could not be written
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

// Logs of the failed steps of the profile of the settings, the newest last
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

// Whole output of a failed step from its log, refusing a file outside the logs folder of the profile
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
		return "", errors.New("That file is not a log icebath keeps.")
	}
	data, err := os.ReadFile(file)
	if err != nil {
		return "", err
	}
	return strings.ToValidUTF8(string(data), "�"), nil
}

// Whether the children of the profile's operations run with their most detailed output, which the log of a failure keeps: forced by the
// ICEBATH_VERBOSE of its environment or implied by CI there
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
