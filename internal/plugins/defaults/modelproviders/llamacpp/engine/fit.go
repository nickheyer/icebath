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

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
)

// Memory bandwidth in GB a second of discrete graphics, of shared memory, and of the computer's memory a spilled model reads from
const (
	discreteBandwidth = 1000.0
	sharedBandwidth   = 210.0
	hostBandwidth     = 80.0
)

// pleasant is the tokens a second below which a model stops being pleasant to work with, which the pick for a computer stays above.
const pleasant = 20.0

const (
	// offersWanted is how many repositories of the hub's GGUF listing the catalog offers.
	offersWanted = 16
	// offersFresh is how long the offers are used before the hub is read again.
	offersFresh = 6 * time.Hour
	// offerReaders is how many repositories are read at a time.
	offerReaders = 4
)

// Offer is one repository of Hugging Face's GGUF listing as the catalog offers it: its place in the hub's own order, its builds, its
// projector of images, and what a header of its network says.
type Offer struct {
	Repo      Repo         `json:"repo"`
	Rank      int          `json:"rank"`
	License   string       `json:"license,omitempty"`
	Builds    []remoteFile `json:"builds"`
	Projector *remoteFile  `json:"projector,omitempty"`
	Sketch    *Sketch      `json:"sketch,omitempty"`
}

// Title returns the name the offer's header gives its model, otherwise its repository.
func (o Offer) Title() string {
	if o.Sketch != nil && o.Sketch.Facts.Name != "" {
		return o.Sketch.Facts.Name
	}
	return o.Repo.ID
}

// keptOffers is the offers as the profile's cache file has them.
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

// chatTask reports whether a repository's task on Hugging Face is one a chat model has. An unstated task counts as one.
func chatTask(task string) bool {
	task = strings.ToLower(task)
	return task == "" || strings.Contains(task, "text-generation") || strings.Contains(task, "image-text-to-text") ||
		strings.Contains(task, "conversational") || strings.Contains(task, "any-to-any")
}

// RefreshOffers reads the catalog from Hugging Face now: the GGUF repositories of chat models in the hub's own order, most downloaded
// first, each with its builds told apart by their headers and the header of its network read for its memory. They are kept in the
// profile's cache folder.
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
		return errors.New("Hugging Face did not list any GGUF chat model that icebath could read.")
	}
	data, err := json.MarshalIndent(kept, "", "  ")
	if err != nil {
		return err
	}
	return fsx.Write(offersPath(cfg), data, 0o644)
}

// offers returns the catalog kept in the profile's cache folder. With network allowed, a catalog older than its freshness is read again
// in the background, and a profile with no catalog yet waits for its first read.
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
			log.Debug().Err(err).Msg("The local models catalog could not be read from Hugging Face")
		}
	}
	if len(kept.Offers) > 0 {
		go read(context.WithoutCancel(ctx))
		return kept.Offers
	}
	read(ctx)
	return readOffers(cfg).Offers
}

// Fit is what one offer of the catalog is on this computer.
type Fit struct {
	Offer Offer
	// Build is the build that fits, otherwise the smallest, and Size the bytes its download brings with its projector.
	Build remoteFile
	Size  int64
	Fits  bool
	// Spilled, Window and Speed are whether its weights spill to the computer's memory, the window it starts at, and the tokens a second
	// it is expected to write.
	Spilled bool
	Window  int
	Speed   float64
	// Why says in a sentence the window it gets and how it runs, or why it does not fit.
	Why string
	// Recommended marks the pick for this computer, and Reason says why.
	Recommended bool
	Reason      string
	// Downloaded is the model id of its build on disk. It is empty while no build is downloaded.
	Downloaded string
	// Needs is the engine build it needs, when the one in use refused its architecture. It is empty when the build in use runs it.
	Needs string
	// Sees reports that the repository ships a projector of images for it.
	Sees bool
}

// Speeds returns the tokens a second each model of the folder wrote as the server measured them, by model id.
func (e *Engine) Speeds() map[string]float64 {
	out := map[string]float64{}
	if data, err := os.ReadFile(filepath.Join(e.Dir(), "speeds.json")); err == nil {
		_ = json.Unmarshal(data, &out)
	}
	return out
}

// noteSpeed keeps the tokens a second a model wrote as the server measured them.
func (e *Engine) noteSpeed(model string, speed float64) {
	if speed <= 0 || math.IsNaN(speed) || math.IsInf(speed, 0) {
		return
	}
	err := fsx.UpdateJSON(filepath.Join(e.Dir(), "speeds.json"), 0o644, func(all *map[string]float64) error {
		if *all == nil {
			*all = map[string]float64{}
		}
		if math.Abs((*all)[model]-speed) < 0.05 {
			return nil
		}
		(*all)[model] = speed
		return nil
	})
	if err != nil {
		log.Debug().Err(err).Str("model", model).Msg("A local model's measured speed could not be saved")
	}
}

// estimated returns the tokens a second a build is expected to write here: the memory's bandwidth over the bytes each token reads.
func estimated(p Profile, size int64, b Budget, spilled bool) float64 {
	bandwidth := discreteBandwidth
	switch {
	case spilled:
		bandwidth = hostBandwidth
	case b.Shared:
		bandwidth = sharedBandwidth
	}
	decode := p.Decode
	if decode <= 0 {
		decode = 1
	}
	return bandwidth * 1e9 / math.Max(1, float64(size)*decode)
}

// choice is one build of an offer priced on this computer.
type choice struct {
	build   remoteFile
	profile Profile
	plan    Plan
	rough   bool
}

// choose returns the build of an offer this computer takes: the largest that runs wholly on the graphics, otherwise the largest that fits
// with the computer's memory, otherwise the smallest, which does not fit.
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

// Fits returns every offer of the catalog priced for this computer, in the hub's order, the pick for it marked: the most downloaded that
// runs wholly on its graphics at a pleasant speed with the engine in use. network lets a catalog that is old or missing be read from
// Hugging Face.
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
			f.Why = fmt.Sprintf("Needs more memory than this computer has: even its smallest build, %s, needs more than the graphics and the "+
				"computer's memory together.", c.build.Head.Quant)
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
			f.Why = fmt.Sprintf("Fits by its size, %s, until its header is read", Size(c.build.Size))
		case trained > 0 && f.Window >= trained:
			f.Why = fmt.Sprintf("Runs at its full trained window, %dK", trained/1024)
		case trained > 0:
			f.Why = fmt.Sprintf("Starts at a window of %dK and grows toward %dK as a session needs", f.Window/1024, trained/1024)
		default:
			f.Why = fmt.Sprintf("Starts at a window of %dK", f.Window/1024)
		}
		if f.Spilled {
			f.Why += ", larger than the graphics' memory, so it runs slower."
		} else {
			f.Why += ", entirely on the graphics."
		}
		if !c.rough && !c.profile.ComputeMeasured {
			f.Why += " The estimate leaves out its compute buffers until a first load measures them."
		}
		out = append(out, f)
	}
	recommend(out)
	return out
}

// recommend marks the pick of the fits: the first in the hub's order that runs entirely on the graphics at a pleasant speed with the
// engine in use.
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
		f.Reason = "It is the most downloaded model on Hugging Face that runs entirely on this computer's graphics."
		if skipped {
			f.Reason = fmt.Sprintf("It is the most downloaded model on Hugging Face that runs fast enough here. More downloaded models write "+
				"fewer than %.0f tokens a second.", pleasant)
		}
		return
	}
}

// build returns the build number of the engine in use, otherwise of the one a start would take, otherwise of the first of the ladder as
// it is pinned. It is 0 when there is no engine.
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
