package engine

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
)

// Approximate memory bandwidth in GB/s for discrete GPU, unified memory, the CPU engine, and spilled system RAM. The CPU engine decodes at
// roughly half the unified-memory rate on workstation and desktop processors.
const (
	discreteBandwidth = 1000.0
	sharedBandwidth   = 210.0
	cpuBandwidth      = 105.0
	hostBandwidth     = 80.0
)

// pleasant is the minimum tokens/sec threshold for recommending a model.
const pleasant = 20.0

const (
	// offersWanted is the maximum number of catalog entries to keep.
	offersWanted = 16
	// offersFresh is the cache TTL for the Hugging Face catalog.
	offersFresh = 6 * time.Hour
	// offerReaders limits concurrent repository header inspections.
	offerReaders = 4
)

// Offer represents a Hugging Face GGUF repository in the catalog with its rank, builds, projector, and cached network sketch.
type Offer struct {
	Repo      Repo         `json:"repo"`
	Rank      int          `json:"rank"`
	License   string       `json:"license,omitempty"`
	Builds    []remoteFile `json:"builds"`
	Projector *remoteFile  `json:"projector,omitempty"`
	Sketch    *Sketch      `json:"sketch,omitempty"`
}

// Title returns the model display name from its sketch, or the repository ID.
func (o Offer) Title() string {
	if o.Sketch != nil && o.Sketch.Facts.Name != "" {
		return o.Sketch.Facts.Name
	}
	return o.Repo.ID
}

// keptOffers is the on-disk catalog cache structure.
type keptOffers struct {
	At     time.Time `json:"at"`
	Offers []Offer   `json:"offers"`
}

func offersPath(cfg *config.Config) string {
	return cacheFile(cfg, "local_models_offers.json")
}

func readOffers(cfg *config.Config) keptOffers {
	var kept keptOffers
	if data, err := os.ReadFile(offersPath(cfg)); err == nil {
		_ = json.Unmarshal(data, &kept)
	}
	return kept
}

// chatTask reports whether a Hugging Face pipeline tag corresponds to a chat-capable model.
func chatTask(task string) bool {
	task = strings.ToLower(task)
	return task == "" || strings.Contains(task, "text-generation") || strings.Contains(task, "image-text-to-text") ||
		strings.Contains(task, "conversational") || strings.Contains(task, "any-to-any")
}

// RefreshOffers fetches the top GGUF chat repositories from Hugging Face, inspects their headers, and caches the catalog.
func (e *Engine) RefreshOffers(ctx context.Context, cfg *config.Config) error {
	listing, err := ggufListing(ctx, cfg, url.Values{}, 4)
	if err != nil {
		return err
	}
	var repos []Repo
	for _, l := range listing {
		if chatTask(l.Pipeline) && len(repos) < offersWanted*2 {
			repos = append(repos, l.repo())
		}
	}
	b := e.Budget(true)
	found := make([]*Offer, len(repos))
	var wg sync.WaitGroup
	slots := make(chan struct{}, offerReaders)
	for i, repo := range repos {
		wg.Add(1)
		go func() {
			defer wg.Done()
			slots <- struct{}{}
			defer func() { <-slots }()
			s, err := e.study(ctx, cfg, repo.ID)
			if err != nil || len(s.Builds) == 0 {
				return
			}
			o := &Offer{Repo: repo, Builds: s.Builds, Projector: s.Projector(), License: e.License(ctx, cfg, repo.ID)}
			if sk, ok := e.networkSketch(ctx, cfg, s, b); ok {
				o.Sketch = &sk
			}
			found[i] = o
		}()
	}
	wg.Wait()
	kept := keptOffers{At: time.Now()}
	for _, o := range found {
		if o != nil && len(kept.Offers) < offersWanted {
			o.Rank = len(kept.Offers) + 1
			kept.Offers = append(kept.Offers, *o)
		}
	}
	if len(kept.Offers) == 0 {
		return errors.New("No readable GGUF chat models found on Hugging Face.")
	}
	data, err := json.MarshalIndent(kept, "", "  ")
	if err != nil {
		return err
	}
	if err := fsx.Write(offersPath(cfg), data, 0o644); err != nil {
		return err
	}
	e.restock()
	return nil
}

// offers returns cached catalog entries, refreshing in the background when stale (or blocking on initial fetch).
func (e *Engine) offers(ctx context.Context, cfg *config.Config, network bool) []Offer {
	kept := readOffers(cfg)
	if !network || time.Since(kept.At) < offersFresh {
		return kept.Offers
	}
	path := offersPath(cfg)
	e.mu.Lock()
	reading := e.reading[path]
	if !reading {
		e.reading[path] = true
	}
	e.mu.Unlock()
	if reading {
		return kept.Offers
	}
	read := func(ctx context.Context) {
		defer func() {
			e.mu.Lock()
			delete(e.reading, path)
			e.mu.Unlock()
		}()
		if err := e.RefreshOffers(ctx, cfg); err != nil {
			log.Debug().Err(err).Msg("Failed to refresh local models catalog from Hugging Face")
		}
	}
	if len(kept.Offers) > 0 {
		go read(context.WithoutCancel(ctx))
		return kept.Offers
	}
	read(ctx)
	return readOffers(cfg).Offers
}

// Fit evaluates how an Offer fits the current hardware.
type Fit struct {
	Offer Offer
	// Selected build (or smallest if none fit) and total download size including projector.
	Build remoteFile
	Size  int64
	Fits  bool
	// Whether weights spill to RAM, launch context window, and estimated decode speed in tok/s.
	Spilled bool
	Window  int
	Speed   float64
	// Human-readable summary of fit and context behavior.
	Why string
	// True if this model is recommended for the hardware, with Reason explaining why.
	Recommended bool
	Reason      string
	// Local model ID if already downloaded, or empty.
	Downloaded string
	// Minimum engine build required if the current engine rejected this architecture.
	Needs string
	// True if the repository includes an image projector.
	Sees bool
}

// Speeds returns measured tok/s per local model ID.
func (e *Engine) Speeds() map[string]float64 {
	out := map[string]float64{}
	if data, err := os.ReadFile(filepath.Join(e.Dir(), "speeds.json")); err == nil {
		_ = json.Unmarshal(data, &out)
	}
	return out
}

// noteSpeed persists a model's measured decode speed.
func (e *Engine) noteSpeed(model string, speed float64) {
	if speed <= 0 || math.IsNaN(speed) || math.IsInf(speed, 0) {
		return
	}
	moved := false
	err := fsx.UpdateJSON(filepath.Join(e.Dir(), "speeds.json"), 0o644, func(all *map[string]float64) error {
		if *all == nil {
			*all = map[string]float64{}
		}
		if math.Abs((*all)[model]-speed) < 0.05 {
			return nil
		}
		(*all)[model], moved = speed, true
		return nil
	})
	switch {
	case err != nil:
		log.Debug().Err(err).Str("model", model).Msg("Failed to save measured model speed")
	case moved:
		// Catalog fits of a downloaded model show its measured speed.
		e.restock()
	}
}

// estimated predicts decode speed in tok/s from memory bandwidth and active bytes per token.
func estimated(p Profile, size int64, b Budget, spilled bool) float64 {
	bandwidth := discreteBandwidth
	switch {
	case spilled:
		bandwidth = hostBandwidth
	case b.GPU == "":
		bandwidth = cpuBandwidth
	case b.Shared:
		bandwidth = sharedBandwidth
	}
	decode := p.Decode
	if decode <= 0 {
		decode = 1
	}
	return bandwidth * 1e9 / math.Max(1, float64(size)*decode)
}

// choice pairs a candidate build with its profile and launch plan.
type choice struct {
	build   remoteFile
	profile Profile
	plan    Plan
	rough   bool
}

// choose picks the largest build that fits entirely on GPU, otherwise the largest that fits with RAM spill, or the smallest build.
func (e *Engine) choose(o Offer, read map[string]Sketch, b Budget, archs map[string]Arch, mtp bool) (choice, bool) {
	network, known := Sketch{}, o.Sketch != nil
	if known {
		network = *o.Sketch
	}
	extra := Overhead
	if o.Projector != nil {
		extra += o.Projector.Size
	}
	drafts := mtp && known && network.NextN > 0
	var prices []choice
	for _, f := range o.Builds {
		c := choice{build: f}
		if p, ok := priced(f, read, network, known); ok {
			c.profile = Loaded(withArch(p, archs), b)
			c.plan = PlanLaunch(c.profile, b, drafts, extra, 0)
		} else {
			c.rough = true
			c.profile = Profile{Name: f.Model(), Weights: f.Size, Scale: 1.0}
			need := f.Size + roughExtra
			if need <= b.Usable+b.RAM {
				c.plan = Plan{Decision: &Decision{Window: Floor, Spill: max(0, need-b.Usable)}, Profile: c.profile}
			}
		}
		prices = append(prices, c)
	}
	if len(prices) == 0 {
		return choice{}, false
	}
	for _, c := range prices {
		if c.plan.Decision != nil && !c.plan.Decision.Spilled() {
			return c, true
		}
	}
	for _, c := range prices {
		if c.plan.Decision != nil {
			return c, true
		}
	}
	return slices.MinFunc(prices, func(x, y choice) int { return cmp.Compare(x.build.Size, y.build.Size) }), true
}

// Fits evaluates all catalog offers against the current hardware and marks the best GPU-resident model above the speed threshold.
func (e *Engine) Fits(ctx context.Context, cfg *config.Config, network bool) []Fit {
	offers := e.offers(ctx, cfg, network)
	b := e.Budget(true)
	build := e.build()
	archs := e.Architectures()
	read := readHeaders(cfg).Sketches
	mtp := e.specs()["draft-mtp"]
	speeds := e.Speeds()
	downloaded := map[string]string{}
	for _, m := range e.Models() {
		if m.Repo != "" && m.Problem == "" {
			downloaded[m.Repo] = m.ID
		}
	}
	var out []Fit
	for _, o := range offers {
		c, ok := e.choose(o, read, b, archs, mtp)
		if !ok {
			continue
		}
		f := Fit{Offer: o, Build: c.build, Size: c.build.Size, Downloaded: downloaded[o.Repo.ID], Sees: o.Projector != nil}
		if o.Projector != nil {
			f.Size += o.Projector.Size
		}
		if o.Sketch != nil {
			f.Needs = archs[o.Sketch.Head.Architecture].Needs(build)
		}
		if c.plan.Decision == nil {
			f.Why = fmt.Sprintf("Exceeds available memory: even the smallest build (%s) requires more than GPU and system memory combined.",
				c.build.Head.Quant)
			out = append(out, f)
			continue
		}
		f.Fits, f.Window, f.Spilled = true, c.plan.Decision.Window, c.plan.Decision.Spilled()
		f.Speed = estimated(c.profile, c.build.Size, b, f.Spilled)
		if measured, ok := speeds[f.Downloaded]; ok && f.Downloaded != "" {
			f.Speed = measured
		}
		trained := c.profile.Trained
		switch {
		case c.rough:
			f.Why = fmt.Sprintf("Estimated fit from file size (%s) before reading header", Size(c.build.Size))
		case trained > 0 && f.Window >= trained:
			f.Why = fmt.Sprintf("Runs at full %dK context", trained/1024)
		case trained > 0:
			f.Why = fmt.Sprintf("Starts at %dK context and grows up to %dK as needed", f.Window/1024, trained/1024)
		default:
			f.Why = fmt.Sprintf("Starts at %dK context", f.Window/1024)
		}
		if f.Spilled {
			f.Why += ", spilling into system RAM (slower)."
		} else {
			f.Why += ", fully on GPU."
		}
		if !c.rough && !c.profile.ComputeMeasured {
			f.Why += " Compute buffers are not included until measured on first load."
		}
		out = append(out, f)
	}
	recommend(out)
	return out
}

// recommend marks the highest-ranked model that fits fully on GPU without architecture errors and meets the speed threshold.
func recommend(fits []Fit) {
	skipped := false
	for i := range fits {
		f := &fits[i]
		if !f.Fits || f.Spilled || f.Needs != "" {
			continue
		}
		if f.Speed < pleasant {
			skipped = true
			continue
		}
		f.Recommended = true
		f.Reason = "Most downloaded Hugging Face model that fits fully on this GPU."
		if skipped {
			f.Reason = fmt.Sprintf("Most downloaded Hugging Face model above %.0f tok/s on this hardware.", pleasant)
		}
		return
	}
}

// build returns the llama.cpp build number for the active, selected, or pinned engine, or 0 if unavailable.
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
