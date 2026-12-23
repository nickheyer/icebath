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

	"github.com/lotekrelay/icebath/v2/pkg/fsx"
)

// lazyRegexp compiles expr the first time it is asked for and returns that regexp on every call.
func lazyRegexp(expr string) func() *regexp.Regexp {
	return sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(expr) })
}

// Arch stores per-architecture load behavior learned from server logs.
type Arch struct {
	// Refused is the newest engine build that rejected the architecture, or 0 if none.
	Refused   int       `json:"refused_build,omitempty"`
	RefusedAt time.Time `json:"refused_at,omitzero"`
	// Sliding and Attending record sliding-window and total attending layer counts.
	Sliding   int `json:"sliding,omitempty"`
	Attending int `json:"attending,omitempty"`
	// Compute stores measured compute buffer allocations, newest last.
	Compute []Measure `json:"compute,omitempty"`
}

// Measure records compute buffer memory for a single model load.
type Measure struct {
	Window   int   `json:"window"`
	Ubatch   int   `json:"ubatch"`
	Contexts int   `json:"contexts"`
	Bytes    int64 `json:"bytes"`
	Logits   int64 `json:"logits"`
}

// Rate returns compute buffer bytes per microbatch token and context token, or false if unmeasured.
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

// Needs returns the minimum required engine build (for example, "b101") if build rejected the architecture, or empty.
func (a Arch) Needs(build int) string {
	if a.Refused == 0 || build > a.Refused {
		return ""
	}
	return "b" + strconv.Itoa(a.Refused+1)
}

// architectures caches learned per-architecture facts shared across icebath processes.
type architectures struct {
	mu      sync.Mutex
	version string
	all     map[string]Arch
}

func (e *Engine) architecturesPath() string {
	return filepath.Join(e.Dir(), "architectures.json")
}

// Architectures returns a copy of learned architecture facts, reloading if the file changed.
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

// learnArch updates persisted facts for an architecture under a file lock.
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
		log.Warn().Err(err).Str("architecture", name).Msg("Failed to save learned architecture facts")
	}
	e.archs.mu.Lock()
	e.archs.all = nil
	e.archs.mu.Unlock()
	// Models and catalog fits both say which engine build an architecture needs.
	e.shift()
	e.restock()
}

// withArch applies learned sliding-layer split and compute buffer rate to p.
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

// Log patterns for unknown architectures, loaded architecture, KV cache allocations, and compute buffers, compiled on first use.
var (
	unknownArch   = lazyRegexp(`unknown model architecture: '([^']+)'`)
	archLine      = lazyRegexp(`print_info: arch\s*=\s*(\S+)`)
	cacheLine     = lazyRegexp(`size\s*=\s*([0-9.]+) MiB \(\s*(\d+) cells,\s*(\d+) layers`)
	slidingCache  = lazyRegexp(`creating\s+SWA KV cache`)
	fullCache     = lazyRegexp(`creating non-SWA KV cache`)
	computeBuffer = lazyRegexp(`compute buffer size\s*=\s*([0-9.]+) MiB`)
)

// logSize returns the current byte size of the server log file.
func (e *Engine) logSize() int64 {
	if info, err := os.Stat(e.LogPath()); err == nil {
		return info.Size()
	}
	return 0
}

// logSince returns up to 4 MiB of server log output starting at offset.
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

// learnLoad parses server logs from a load attempt to record unknown architectures, KV split, and compute buffer size.
func (e *Engine) learnLoad(model Model, build int, since int64, loaded bool) []string {
	text := e.logSince(since)
	var refused []string
	for _, m := range unknownArch().FindAllStringSubmatch(text, -1) {
		if name := m[1]; !slices.Contains(refused, name) {
			refused = append(refused, name)
			e.learnArch(name, func(a *Arch) { a.Refused, a.RefusedAt = max(a.Refused, build), time.Now() })
		}
	}
	if !loaded || model.Facts.Architecture == "" {
		return refused
	}
	archs := archLine().FindAllStringSubmatch(text, -1)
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

// loadLines extracts sliding/attending KV layer counts and compute buffer MiB from server log lines.
func loadLines(text string, window int) (sliding, attending int, compute float64) {
	slidingNext := false
	swa, full, caches, buffers := slidingCache(), fullCache(), cacheLine(), computeBuffer()
	for _, line := range splitLines(text) {
		switch {
		case swa.MatchString(line):
			slidingNext = true
		case full.MatchString(line):
			slidingNext = false
		}
		if m := caches.FindStringSubmatch(line); m != nil && strings.Contains(line, "kv_cache") {
			cells, _ := strconv.Atoi(m[2])
			layers, _ := strconv.Atoi(m[3])
			attending += layers
			if slidingNext || window > 0 && cells < window {
				sliding += layers
			}
			slidingNext = false
		}
		if m := buffers.FindStringSubmatch(line); m != nil {
			n, _ := strconv.ParseFloat(m[1], 64)
			compute += n
		}
	}
	return sliding, attending, compute
}

// refusedText returns an error message when the active llama.cpp build does not support the model architecture.
func refusedText(names []string, version string) string {
	return fmt.Sprintf("llama.cpp %s does not support the %s architecture. Update the engine with /programs update and load the model again.", version,
		strings.Join(names, " and "))
}
