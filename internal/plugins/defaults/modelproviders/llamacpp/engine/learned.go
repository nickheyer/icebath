package engine

import (
	"encoding/json"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/pkg/fsx"
)

// Arch is what the server's log taught about one architecture, as the model files state its name: the engine build that could not load
// it, the split of sliding and full attention layers its loader made, and the compute buffers its loads allocated.
type Arch struct {
	// Refused is the newest engine build that refused to load the architecture, 0 when no build refused it.
	Refused   int       `json:"refused_build,omitempty"`
	RefusedAt time.Time `json:"refused_at,omitzero"`
	// Sliding and Attending are the sliding window layers and all attending layers of the caches a load allocated.
	Sliding   int `json:"sliding,omitempty"`
	Attending int `json:"attending,omitempty"`
	// Compute has the compute buffers loads allocated, the newest last.
	Compute []Measure `json:"compute,omitempty"`
}

// Measure is one load's compute buffers: the window, microbatch and contexts it was loaded with, the bytes the server allocated, and the
// bytes of the logits the estimate already counts.
type Measure struct {
	Window   int   `json:"window"`
	Ubatch   int   `json:"ubatch"`
	Contexts int   `json:"contexts"`
	Bytes    int64 `json:"bytes"`
	Logits   int64 `json:"logits"`
}

// Rate returns the compute buffer bytes for each token of a microbatch and each token of the window that the loads measured: the slope
// between the smallest and largest window measured, or for a single window the bytes past the logits spread over that window. ok is false
// when no load measured the architecture.
func (a Arch) Rate() (int64, bool) {
	if len(a.Compute) == 0 {
		return 0, false
	}
	per := func(m Measure) float64 { return float64(m.Bytes) / float64(max(1, m.Ubatch*m.Contexts)) }
	low := slices.MinFunc(a.Compute, func(x, y Measure) int { return x.Window - y.Window })
	high := slices.MaxFunc(a.Compute, func(x, y Measure) int { return x.Window - y.Window })
	if high.Window > low.Window {
		return int64(math.Max(0, math.Round((per(high)-per(low))/float64(high.Window-low.Window)))), true
	}
	beyond := float64(max(0, high.Bytes-high.Logits)) / float64(max(1, high.Ubatch*high.Contexts))
	return int64(math.Round(beyond / float64(max(1, high.Window)))), true
}

// Needs returns the engine build an architecture needs, newer than the build that refused it, when the build in use is that one or
// older. It is empty when the build runs it or no build refused it.
func (a Arch) Needs(build int) string {
	if a.Refused == 0 || build > a.Refused {
		return ""
	}
	return "b" + strconv.Itoa(a.Refused+1)
}

// architectures has what the server's logs taught of each architecture, kept in a file every icebath of the settings folder shares.
type architectures struct {
	mu      sync.Mutex
	version string
	all     map[string]Arch
}

func (e *Engine) architecturesPath() string {
	return filepath.Join(e.Dir(), "architectures.json")
}

// Architectures returns what the server's logs taught of each architecture, read again once another icebath changed the file.
func (e *Engine) Architectures() map[string]Arch {
	e.archs.mu.Lock()
	defer e.archs.mu.Unlock()
	version, settled := fsx.Settled(e.architecturesPath())
	if e.archs.all == nil || version != e.archs.version || !settled {
		all := map[string]Arch{}
		if data, err := os.ReadFile(e.architecturesPath()); err == nil {
			_ = json.Unmarshal(data, &all)
		}
		e.archs.all, e.archs.version = all, ""
		if settled {
			e.archs.version = version
		}
	}
	out := make(map[string]Arch, len(e.archs.all))
	for name, a := range e.archs.all {
		out[name] = a
	}
	return out
}

// learnArch changes what is kept of an architecture under the file's lock.
func (e *Engine) learnArch(name string, change func(a *Arch)) {
	if name == "" {
		return
	}
	err := fsx.UpdateJSON(e.architecturesPath(), 0o644, func(all *map[string]Arch) error {
		if *all == nil {
			*all = map[string]Arch{}
		}
		a := (*all)[name]
		change(&a)
		(*all)[name] = a
		return nil
	})
	if err != nil {
		log.Warn().Err(err).Str("architecture", name).Msg("A local model architecture's load facts could not be saved")
	}
	e.archs.mu.Lock()
	e.archs.all = nil
	e.archs.mu.Unlock()
}

// withArch returns the profile with what the server's logs taught of its architecture: the split of sliding layers where the file does not
// state each layer, and the compute buffers its loads measured.
func withArch(p Profile, archs map[string]Arch) Profile {
	a, ok := archs[p.Architecture]
	if !ok {
		return p
	}
	if (p.SlidingUnstated || p.SlidingPeriod) && a.Attending > 0 && a.Sliding > 0 {
		attending := p.attending()
		count := a.Sliding
		if attending != a.Attending {
			count = int(math.RoundToEven(float64(attending) * float64(a.Sliding) / float64(a.Attending)))
		}
		if count != p.sliding() {
			p = p.slid(count)
		}
		p.SlidingUnstated = false
	}
	p.ComputeRate, p.ComputeMeasured = a.Rate()
	return p
}

// Lines of llama.cpp's log that a load writes: an architecture its build does not know, the architecture it loads, the caches it
// allocates and the compute buffers it reserves.
var (
	unknownArch   = regexp.MustCompile(`unknown model architecture: '([^']+)'`)
	archLine      = regexp.MustCompile(`print_info: arch\s*=\s*(\S+)`)
	cacheLine     = regexp.MustCompile(`size\s*=\s*([0-9.]+) MiB \(\s*(\d+) cells,\s*(\d+) layers`)
	slidingCache  = regexp.MustCompile(`creating\s+SWA KV cache`)
	fullCache     = regexp.MustCompile(`creating non-SWA KV cache`)
	computeBuffer = regexp.MustCompile(`compute buffer size\s*=\s*([0-9.]+) MiB`)
)

// logSize returns the bytes of the server's log now, where a load's own lines start.
func (e *Engine) logSize() int64 {
	if info, err := os.Stat(e.LogPath()); err == nil {
		return info.Size()
	}
	return 0
}

// logSince returns the server's log from the offset on, at most 4 MiB of it.
func (e *Engine) logSince(offset int64) string {
	f, err := os.Open(e.LogPath())
	if err != nil {
		return ""
	}
	defer f.Close()
	if info, err := f.Stat(); err == nil && info.Size() < offset {
		offset = 0
	}
	if _, err := f.Seek(offset, io.SeekStart); err != nil {
		return ""
	}
	data, _ := io.ReadAll(io.LimitReader(f, 4<<20))
	return string(data)
}

// learnLoad reads what the server's log wrote while the model loaded: an architecture the build refused, which is kept with the build, and
// for a load that succeeded alone, the split of its caches and its compute buffers, kept for the model's architecture. A load that also
// loaded a draft model teaches the refusal only, since its lines can't be told apart.
func (e *Engine) learnLoad(model Model, build int, since int64, loaded bool) []string {
	text := e.logSince(since)
	var refused []string
	for _, m := range unknownArch.FindAllStringSubmatch(text, -1) {
		if name := m[1]; !slices.Contains(refused, name) {
			refused = append(refused, name)
			e.learnArch(name, func(a *Arch) { a.Refused, a.RefusedAt = max(a.Refused, build), time.Now() })
		}
	}
	if !loaded || model.Facts.Architecture == "" {
		return refused
	}
	archs := archLine.FindAllStringSubmatch(text, -1)
	if len(archs) != 1 || archs[0][1] != model.Facts.Architecture {
		return refused
	}
	decision, ok := e.Decisions()[model.ID]
	if !ok || decision.Value("model-draft") != "" {
		return refused
	}
	window, _ := strconv.Atoi(decision.Value("ctx-size"))
	ubatch, _ := strconv.Atoi(decision.Value("ubatch-size"))
	if ubatch == 0 {
		ubatch = 512
	}
	drafts := decision.Value("spec-type") != ""
	contexts := 1
	if drafts {
		contexts = 2
	}
	sliding, attending, compute := loadLines(text, window)
	vocab := model.Facts.Vocab
	e.learnArch(model.Facts.Architecture, func(a *Arch) {
		if attending > 0 {
			a.Sliding, a.Attending = sliding, attending
		}
		if compute > 0 && window > 0 {
			measure := Measure{Window: window, Ubatch: ubatch, Contexts: contexts, Bytes: int64(compute * (1 << 20)),
				Logits: logits(vocab, drafts, ubatch > draftUbatch)}
			a.Compute = slices.DeleteFunc(a.Compute, func(m Measure) bool { return m.Window == window })
			a.Compute = append(a.Compute, measure)
			if len(a.Compute) > 8 {
				a.Compute = a.Compute[len(a.Compute)-8:]
			}
		}
	})
	return refused
}

// loadLines returns what a load's lines of the log say: the sliding window layers and all attending layers of the caches it allocated, and
// the MiB of compute buffers it reserved. A cache counts as sliding when a line before it says so, or when it has fewer cells than the
// window.
func loadLines(text string, window int) (sliding, attending int, compute float64) {
	slidingNext := false
	for _, line := range splitLines(text) {
		switch {
		case slidingCache.MatchString(line):
			slidingNext = true
		case fullCache.MatchString(line):
			slidingNext = false
		}
		if m := cacheLine.FindStringSubmatch(line); m != nil && strings.Contains(line, "kv_cache") {
			cells, _ := strconv.Atoi(m[2])
			layers, _ := strconv.Atoi(m[3])
			attending += layers
			if slidingNext || window > 0 && cells < window {
				sliding += layers
			}
			slidingNext = false
		}
		if m := computeBuffer.FindStringSubmatch(line); m != nil {
			n, _ := strconv.ParseFloat(m[1], 64)
			compute += n
		}
	}
	return sliding, attending, compute
}

// refusedText returns the sentence that says the build in use can't load the architectures, with the update path.
func refusedText(names []string, version string) string {
	return fmt.Sprintf("llama.cpp %s does not know the %s architecture. Update the engine in Programs, then load the model again.", version,
		strings.Join(names, " and "))
}
