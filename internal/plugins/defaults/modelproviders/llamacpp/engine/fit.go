package engine

import (
	"cmp"
	"fmt"
	"math"
	"runtime"
	"slices"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/llamacpp/catalog"
)

// Memory bandwidth in GB a second of discrete graphics, of shared memory, and of the computer's memory a spilled model reads from
const (
	discreteBandwidth = 1000.0
	sharedBandwidth   = 210.0
	hostBandwidth     = 80.0
)

// Tokens a second below which a model stops being pleasant to work with, which the pick for a computer stays above
const pleasant = 20.0

// Speeds measured on known hardware, by system, engine, graphics, model, build and draft depth, which stand in for the estimate there
var measured = map[[6]string]float64{
	{"windows", "cuda", "NVIDIA RTX Spark N1X", "qwen3.8-27b", "UD-Q4_K_M", "2"}: 21.9,
}

// The model known hardware ships to run, by system, engine and graphics
var shippedWith = map[[3]string]string{
	{"windows", "cuda", "NVIDIA RTX Spark N1X"}: "qwen3.8-27b",
}

// What one model of the catalog is on this computer
type Fit struct {
	Entry catalog.Entry
	// The build that fits, otherwise the smallest
	Variant catalog.Variant
	Fits    bool
	// Its weights spill to the computer's memory, the window it starts at, and the tokens a second it is expected to write
	Spilled bool
	Window  int
	Speed   float64
	// What it is here, a sentence: the window it gets and how it runs, or why it does not fit
	Why string
	// It is the pick for this computer, and why
	Recommended bool
	Reason      string
	// The model id of the build on disk, empty while none is downloaded
	Downloaded string
	// The engine build it needs, when the one in use is older. Empty when it runs
	Needs string
}

// Profile of a catalog build from the layer facts the catalog gives, as it prices a model before a download
func profileOf(entry catalog.Entry, v catalog.Variant) Profile {
	var layers []Layer
	for range entry.FullLayers {
		layers = append(layers, Layer{Kind: Full, PerToken: entry.PerLayer})
	}
	for range entry.SlidingLayers {
		layers = append(layers, Layer{Kind: Sliding, PerToken: entry.PerLayer})
	}
	for range entry.RecurrentLayers {
		layers = append(layers, Layer{Kind: Recurrent})
	}
	p := Profile{Name: v.Model(), Weights: v.Size() - v.Lazy, Lazy: v.Lazy, Trained: entry.Trained, Layers: layers,
		SlidingWindow: entry.SlidingWindow, MoE: entry.MoE, Architecture: entry.Architecture, Vocab: entry.Vocab, Scale: 1.0, FFN: map[int]int64{}}
	if entry.Drafts() {
		p.Scale = 1.2
	}
	return p
}

// Plan of a catalog build on the budget, its companions priced as overhead
func launchOf(entry catalog.Entry, v catalog.Variant, b Budget) Plan {
	return PlanLaunch(Loaded(profileOf(entry, v), b), b, entry.Drafts(), Overhead+entry.CompanionBytes(), 0)
}

// The build of the entry this computer takes, its last, and whether physics lets it run here
func choose(entry catalog.Entry, b Budget) (catalog.Variant, Plan, bool) {
	v := entry.Variants[len(entry.Variants)-1]
	plan := launchOf(entry, v, b)
	return v, plan, plan.Decision != nil
}

// The graphics the tables of measured hardware name, empty for others
func known(b Budget) string {
	if strings.Contains(b.GPU, "N1X") {
		return "NVIDIA RTX Spark N1X"
	}
	return ""
}

// Tokens a second a build is expected to write here: measured on known hardware, otherwise the memory's bandwidth over the bytes each token
// reads
func speed(entry catalog.Entry, v catalog.Variant, b Budget, spilled bool, backend string) float64 {
	if b.Shared && entry.MTP && !spilled {
		if s, ok := measured[[6]string{runtime.GOOS, backend, known(b), entry.ID, v.Quant, fmt.Sprint(entry.Depth())}]; ok {
			return s
		}
	}
	bandwidth := discreteBandwidth
	switch {
	case spilled:
		bandwidth = hostBandwidth
	case b.Shared:
		bandwidth = sharedBandwidth
	}
	return bandwidth * 1e9 / math.Max(1, float64(v.Size())*entry.Decode())
}

// Every model of the catalog priced for this computer, the pick for it marked: the one known hardware ships with, otherwise the best that
// runs wholly on its graphics at a pleasant speed
func (e *Engine) Fits() []Fit {
	b := e.Budget(true)
	backend, _ := e.serving()
	if backend == "" {
		backend = "cpu"
		if steps := e.Ladder(); len(steps) > 0 {
			backend = steps[0].Backend.Name
		}
	}
	build := e.build()
	downloaded := map[string]string{}
	for _, m := range e.Models() {
		if m.Entry != "" && m.Problem == "" {
			downloaded[m.Entry] = m.ID
		}
	}
	var out []Fit
	for _, entry := range e.Catalog().Entries() {
		f := Fit{Entry: entry, Downloaded: downloaded[entry.ID]}
		if build > 0 && !runs(build, entry.MinEngine) {
			f.Needs = entry.MinEngine
		}
		v, plan, fits := choose(entry, b)
		f.Variant, f.Fits = v, fits
		if !fits {
			smallest := slices.MinFunc(entry.Variants, func(x, y catalog.Variant) int { return cmp.Compare(x.Size(), y.Size()) })
			f.Variant = smallest
			f.Why = fmt.Sprintf("Needs more memory than this computer has: even its smallest build, %s, holds more than the graphics and the "+
				"computer's memory together.", smallest.Quant)
			out = append(out, f)
			continue
		}
		f.Window, f.Spilled = plan.Decision.Window, plan.Decision.Spilled()
		f.Speed = speed(entry, v, b, f.Spilled, backend)
		switch {
		case f.Window >= entry.Trained:
			f.Why = fmt.Sprintf("Runs at the whole window it was trained for, %dK", entry.Trained/1024)
		default:
			f.Why = fmt.Sprintf("Starts at a window of %dK and grows toward %dK as a session needs", f.Window/1024, entry.Trained/1024)
		}
		if f.Spilled {
			f.Why += ", larger than the graphics' memory, so it runs slower."
		} else {
			f.Why += ", wholly on the graphics."
		}
		out = append(out, f)
	}
	pick, reason := recommend(out, b, backend)
	for i := range out {
		if out[i].Entry.ID == pick {
			out[i].Recommended, out[i].Reason = true, reason
		}
	}
	return out
}

// The pick of the fits for the computer and why, empty when no model runs wholly on its graphics at a pleasant speed
func recommend(fits []Fit, b Budget, backend string) (string, string) {
	var resident []Fit
	for _, f := range fits {
		if f.Entry.Recommended() && f.Fits && !f.Spilled && f.Needs == "" {
			resident = append(resident, f)
		}
	}
	if own, ok := shippedWith[[3]string{runtime.GOOS, backend, known(b)}]; ok {
		if slices.ContainsFunc(resident, func(f Fit) bool { return f.Entry.ID == own }) {
			return own, "It is the model this computer was made to run."
		}
	}
	var best *Fit
	for i := range resident {
		f := &resident[i]
		if f.Speed < pleasant {
			continue
		}
		if best == nil || f.Entry.Quality > best.Entry.Quality || f.Entry.Quality == best.Entry.Quality && f.Variant.Size() < best.Variant.Size() {
			best = f
		}
	}
	if best == nil {
		return "", ""
	}
	for _, f := range resident {
		if f.Entry.Quality > best.Entry.Quality {
			return best.Entry.ID, fmt.Sprintf("The best model fast enough here. Better ones write fewer than %.0f tokens a second.", pleasant)
		}
	}
	return best.Entry.ID, "The best model that runs wholly on the graphics of this computer."
}

// Build number of the engine in use, otherwise of the one a start would take, otherwise of the first of the ladder as it is pinned; 0 for
// none
func (e *Engine) build() int {
	if r, ok := e.Running(); ok {
		return buildOf(r.Version)
	}
	if pick, ok := e.Pick(); ok {
		return buildOf(pick.Version)
	}
	for _, step := range e.Ladder() {
		if !step.Out {
			return buildOf(e.pinned(step.Backend))
		}
	}
	return 0
}
