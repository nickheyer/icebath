package hatchery

import (
	"bytes"
	"cmp"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/png"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/HugoSmits86/nativewebp"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/generation"
	"github.com/nickheyer/icebath/v2/internal/monitoring"
	petconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/companions/pet/config"
	petmonitoring "github.com/nickheyer/icebath/v2/internal/plugins/defaults/companions/pet/monitoring"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/companions/pet/store"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/pet"
	"github.com/nickheyer/icebath/v2/pkg/pet/hatch"
	"github.com/nickheyer/icebath/v2/pkg/pictures"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Hatch states: Drawing and Hatching generate images, Picking and Ready await user action, Stopped can resume, and the rest are
// terminal.
const (
	Drawing   = "drawing"
	Picking   = "picking"
	Hatching  = "hatching"
	Ready     = "ready"
	Stopped   = "stopped"
	Failed    = "failed"
	Cancelled = "cancelled"
	Kept      = "kept"
	Discarded = "discarded"
)

// File names within a hatch directory.
const (
	record    = "hatch.json"
	running   = "running.lock"
	sheetFile = "sheet.webp"
	drawnFile = "-drawn.png"
)

// Retention durations for ended, idle, and unreadable hatch directories.
const (
	endedKept = 24 * time.Hour
	idleKept  = 7 * 24 * time.Hour
	lostKept  = time.Hour
)

// Timeouts for single image generation and cooperative cancellation.
const (
	pictureTime = 5 * time.Minute
	stopTime    = 30 * time.Second
)

// Hatch stores persistent state for a pet hatching job in hatch.json.
type Hatch struct {
	ID       string    `json:"id"`
	Profile  string    `json:"profile"`
	Concept  string    `json:"concept"`
	Style    string    `json:"style"`
	Looks    int       `json:"looks"`
	Title    string    `json:"title"`
	Looking  bool      `json:"looking"`
	Service  string    `json:"service"`
	Model    string    `json:"model"`
	Price    string    `json:"price,omitempty"`
	State    string    `json:"state"`
	Drawn    []int     `json:"drawn"`
	Picked   int       `json:"picked"`
	Rows     []string  `json:"rows,omitempty"`
	Done     int       `json:"done"`
	Total    int       `json:"total"`
	Step     string    `json:"step,omitempty"`
	Error    string    `json:"error,omitempty"`
	Warnings []string  `json:"warnings,omitempty"`
	Images   int       `json:"images"`
	Pet      string    `json:"pet,omitempty"`
	Created  time.Time `json:"created"`
	Updated  time.Time `json:"updated"`
}

// Ended reports whether the hatch is in a terminal state.
func (h Hatch) Ended() bool {
	return h.State == Failed || h.State == Cancelled || h.State == Kept || h.State == Discarded
}

// Quote estimates image counts and pricing before starting a hatch.
type Quote struct {
	Service, Title, Model, Price string
	Least, Most                  int
	Problem                      string
}

// Hatchery manages persistent hatch records, background generation jobs, and change notifications.
type Hatchery struct {
	dir      string
	pets     *store.Store
	services *generation.Generation
	monitor  *monitoring.Monitoring
	mu       sync.Mutex
	runs     map[string]*run
	changed  chan struct{}
	turn     sync.Mutex
	lost     map[string]string
}

// run tracks an active background hatch job in this process.
type run struct {
	stop context.CancelFunc
	done chan struct{}
}

func New(pets *store.Store, services *generation.Generation, mo *monitoring.Monitoring) *Hatchery {
	return &Hatchery{dir: pets.Hatching(), pets: pets, services: services, monitor: mo, runs: map[string]*run{}, changed: make(chan struct{}),
		lost: map[string]string{}}
}

// folder returns the storage directory for hatch id.
func (h *Hatchery) folder(id string) string { return filepath.Join(h.dir, id) }

// valid reports whether id is a valid 16-character hex hatch identifier.
func valid(id string) bool {
	if len(id) != 16 {
		return false
	}
	_, err := hex.DecodeString(id)
	return err == nil
}

// errNoHatch is returned when a hatch ID does not exist.
var errNoHatch = errors.New("Hatch not found. It may have expired after ending.")

// Get loads a hatch record, reporting active-state hatches without a running lock as Stopped (or Failed if saving failed).
func (h *Hatchery) Get(id string) (Hatch, error) {
	if !valid(id) {
		return Hatch{}, errNoHatch
	}
	data, err := os.ReadFile(filepath.Join(h.folder(id), record))
	if err != nil {
		return Hatch{}, errNoHatch
	}
	var it Hatch
	if err := json.Unmarshal(data, &it); err != nil {
		return Hatch{}, fmt.Errorf("Invalid hatch record: %v.", err)
	}
	if !it.Ended() && !h.held(id) {
		h.mu.Lock()
		reason, lost := h.lost[id]
		h.mu.Unlock()
		switch {
		case lost:
			it.State, it.Error, it.Step = Failed, reason, ""
		case it.State == Drawing || it.State == Hatching:
			it.State, it.Step = Stopped, "Hatching stopped when icebath closed."
		}
	}
	return it, nil
}

// held reports whether any process owns the running lock for hatch id.
func (h *Hatchery) held(id string) bool {
	h.mu.Lock()
	_, ours := h.runs[id]
	h.mu.Unlock()
	if ours {
		return true
	}
	release, free, err := fsx.TryLock(filepath.Join(h.folder(id), running))
	if err != nil || !free {
		return err == nil
	}
	release()
	return false
}

// List returns all hatches for profile sorted newest first after pruning expired directories.
func (h *Hatchery) List(profile string) []Hatch {
	h.sweep()
	entries, _ := os.ReadDir(h.dir)
	var out []Hatch
	for _, entry := range entries {
		if !entry.IsDir() || !valid(entry.Name()) {
			continue
		}
		if it, err := h.Get(entry.Name()); err == nil && it.Profile == profile {
			out = append(out, it)
		}
	}
	slices.SortFunc(out, func(a, b Hatch) int { return b.Created.Compare(a.Created) })
	return out
}

// sweep deletes expired, idle, and orphaned unreadable hatch directories.
func (h *Hatchery) sweep() {
	entries, _ := os.ReadDir(h.dir)
	for _, entry := range entries {
		if !entry.IsDir() || !valid(entry.Name()) {
			continue
		}
		id := entry.Name()
		it, err := h.Get(id)
		if err != nil {
			if info, statErr := entry.Info(); statErr == nil && time.Since(info.ModTime()) > lostKept && !h.held(id) {
				os.RemoveAll(h.folder(id))
			}
			continue
		}
		if it.State == Drawing || it.State == Hatching {
			continue
		}
		if age := time.Since(it.Updated); it.Ended() && age > endedKept || age > idleKept {
			os.RemoveAll(h.folder(id))
		}
	}
}

// tell wakes all active watchers after a hatch update.
func (h *Hatchery) tell() {
	h.mu.Lock()
	close(h.changed)
	h.changed = make(chan struct{})
	h.mu.Unlock()
}

// save writes the hatch record to disk and notifies watchers.
func (h *Hatchery) save(it *Hatch) error {
	it.Updated = time.Now()
	data, err := json.MarshalIndent(it, "", "  ")
	if err != nil {
		return err
	}
	err = fsx.Write(filepath.Join(h.folder(it.ID), record), append(data, '\n'), 0o600)
	h.tell()
	return err
}

// service resolves and validates the configured image service for hatching.
func (h *Hatchery) service(cfg *config.Config) (generation.Service, error) {
	if name := strings.TrimSpace(cfg.GetString(petconfig.HatchService)); name != "" {
		service, ok := h.services.Service(cfg, generation.Image, name)
		switch {
		case !ok:
			return generation.Service{}, fmt.Errorf("Image service %s configured for hatching is not installed. Choose another in /settings under Pet.", name)
		case !service.Set(cfg):
			return generation.Service{}, fmt.Errorf("%s is not configured yet. Configure it in /images, or choose another service for hatching.", service.Title)
		}
		return service, draws(cfg, service)
	}
	service, err := h.services.Active(cfg, generation.Image)
	if err != nil || !service.Set(cfg) {
		return generation.Service{}, errors.New("Hatching requires an image service. Configure OpenAI, OpenRouter, or another provider in /images.")
	}
	return service, draws(cfg, service)
}

// draws verifies that the image service supports reference images.
func draws(cfg *config.Config, service generation.Service) error {
	if service.Images.Takes == nil || service.Images.Takes(cfg).References < 1 {
		return fmt.Errorf("Hatching requires an image service that accepts reference images, and %s does not. Choose OpenAI, OpenRouter, "+
			"FAL, or Krea in /images.", service.Title)
	}
	return nil
}

// model returns the active model title and price for service.
func model(ctx context.Context, cfg *config.Config, service generation.Service) (string, string) {
	id := service.Model(cfg, generation.Image)
	if id == "" && service.Images.Default != nil {
		id = service.Images.Default(ctx, cfg)
	}
	if service.Images.Models != nil {
		for _, m := range service.Images.Models(ctx, cfg) {
			if m.ID == id {
				return cmp.Or(m.Title, id), m.Price
			}
		}
	}
	return id, ""
}

// Quote returns estimated image counts and pricing for hatching with the current settings.
func (h *Hatchery) Quote(ctx context.Context, cfg *config.Config, looks int, looking bool) Quote {
	looks = looksOf(cfg, looks)
	least, most := hatch.Pictures(looks, looking)
	quote := Quote{Least: least, Most: most}
	service, err := h.service(cfg)
	if err != nil {
		quote.Problem = err.Error()
		return quote
	}
	quote.Service, quote.Title = service.Name, service.Title
	quote.Model, quote.Price = model(ctx, cfg, service)
	return quote
}

// looksOf clamps looks to [1, petconfig.MostLooks], defaulting to the configured setting.
func looksOf(cfg *config.Config, looks int) int {
	if looks <= 0 {
		looks = cfg.GetInt(petconfig.HatchLooks)
	}
	return max(1, min(petconfig.MostLooks, looks))
}

// Start begins a new hatch job for profile if no other hatch is active.
func (h *Hatchery) Start(ctx context.Context, cfg *config.Config, concept, style string, looks int, title string, looking bool) (Hatch,
	error) {
	concept = strings.TrimSpace(concept)
	if concept == "" {
		return Hatch{}, errors.New("Provide a pet description to hatch, such as /hatch a sleepy fox in a scarf.")
	}
	service, err := h.service(cfg)
	if err != nil {
		return Hatch{}, err
	}
	style = strings.ToLower(cmp.Or(strings.TrimSpace(style), cfg.GetString(petconfig.HatchStyle), "auto"))
	if !slices.Contains(hatch.Styles, style) {
		return Hatch{}, fmt.Errorf("Invalid style %q. Valid styles: %s.", style, strings.Join(hatch.Styles, ", "))
	}
	h.turn.Lock()
	defer h.turn.Unlock()
	for _, other := range h.List(cfg.Profile()) {
		if !other.Ended() {
			return Hatch{}, fmt.Errorf("%s is still hatching. Finish or discard it in /hatch first.", other.Title)
		}
	}
	var random [8]byte
	rand.Read(random[:])
	it := Hatch{ID: hex.EncodeToString(random[:]), Profile: cfg.Profile(), Concept: concept, Style: style, Looks: looksOf(cfg, looks),
		Title: cmp.Or(strings.TrimSpace(title), pet.TitleOf(concept), "Pet"), Service: service.Title, State: Drawing, Picked: -1,
		Looking: looking, Total: hatch.Steps(looking), Step: "Drawing initial looks.", Created: time.Now()}
	it.Model, it.Price = model(ctx, cfg, service)
	if err := os.MkdirAll(h.folder(it.ID), 0o700); err != nil {
		return Hatch{}, fmt.Errorf("Failed to create hatch directory: %v.", err)
	}
	started, err := h.run(cfg, it.ID, func() (Hatch, error) { return it, h.save(&it) }, h.looks)
	if err != nil {
		os.RemoveAll(h.folder(it.ID))
		return Hatch{}, err
	}
	return started, nil
}

// run acquires the running lock, saves the initial state change, and executes work asynchronously.
func (h *Hatchery) run(cfg *config.Config, id string, saved func() (Hatch, error), work func(ctx context.Context, cfg *config.Config,
	id string)) (Hatch, error) {
	h.mu.Lock()
	_, ours := h.runs[id]
	h.mu.Unlock()
	if ours {
		return Hatch{}, errors.New("This hatch is already running.")
	}
	release, free, err := fsx.TryLock(filepath.Join(h.folder(id), running))
	if err != nil {
		return Hatch{}, fmt.Errorf("Failed to lock hatch: %v.", err)
	}
	if !free {
		return Hatch{}, errors.New("Another icebath process is running this hatch.")
	}
	ctx, stop := context.WithCancel(context.Background())
	r := &run{stop: stop, done: make(chan struct{})}
	h.mu.Lock()
	h.runs[id] = r
	delete(h.lost, id)
	h.mu.Unlock()
	done := func() {
		h.mu.Lock()
		delete(h.runs, id)
		h.mu.Unlock()
		stop()
		release()
		close(r.done)
		h.tell()
	}
	it, err := saved()
	if err != nil {
		done()
		return Hatch{}, fmt.Errorf("Failed to save hatch record: %v.", err)
	}
	go func() {
		defer done()
		work(ctx, cfg, id)
	}()
	return it, nil
}

// looks generates missing candidate looks and transitions the hatch to Picking.
func (h *Hatchery) looks(ctx context.Context, cfg *config.Config, id string) {
	it, err := h.Get(id)
	if err != nil {
		return
	}
	draw, err := h.drawer(cfg, id)
	if err != nil {
		h.fail(id, err)
		return
	}
	var mu sync.Mutex
	var unsaved error
	_, err = hatch.Looks(ctx, draw, it.Concept, it.Style, it.Looks, func(i int) bool { return slices.Contains(it.Drawn, i) }, func(look hatch.Look) {
		if look.Err != nil || ctx.Err() != nil {
			return
		}
		mu.Lock()
		defer mu.Unlock()
		if err := h.keepLook(id, look); err != nil {
			unsaved = err
			return
		}
		h.change(id, func(it *Hatch) {
			it.Drawn = append(it.Drawn, look.Index)
			sort.Ints(it.Drawn)
			it.Step = fmt.Sprintf("Generated %d of %d looks.", len(it.Drawn), it.Looks)
		})
	})
	if ctx.Err() != nil {
		return
	}
	if err != nil {
		h.fail(id, err)
		return
	}
	if now, err := h.Get(id); err == nil && len(now.Drawn) == 0 {
		h.fail(id, fmt.Errorf("Failed to save looks: %v", cmp.Or(unsaved, error(errNoLook))))
		return
	}
	h.finish(id, func(it *Hatch) {
		it.State, it.Step = Picking, "Select a look to hatch."
		if len(it.Drawn) == 1 {
			it.Step = "Hatch this look, or generate another."
		}
	})
}

// errNoLook is returned when the image service produces no look images.
var errNoLook = errors.New("image service returned no look images")

// keepLook saves both the background-keyed PNG and original drawn PNG for a candidate look, cleaning up on failure.
func (h *Hatchery) keepLook(id string, look hatch.Look) error {
	keyed, drawn := filepath.Join(h.folder(id), lookFile(look.Index)), filepath.Join(h.folder(id), drawnLook(look.Index))
	if err := fsx.Write(drawn, look.Drawn, 0o600); err != nil {
		return err
	}
	if err := fsx.Write(keyed, look.PNG, 0o600); err != nil {
		os.Remove(drawn)
		return err
	}
	return nil
}

// lookFile and drawnLook return the file names for keyed and unkeyed candidate looks.
func lookFile(i int) string  { return "look-" + strconv.Itoa(i) + ".png" }
func drawnLook(i int) string { return "look-" + strconv.Itoa(i) + drawnFile }

// rowFile returns the PNG file name for a single animation row frame.
func rowFile(state string, i int) string { return "row-" + state + "-" + strconv.Itoa(i) + ".png" }

// finish persists a phase-completion state update, failing the hatch if the record cannot be written.
func (h *Hatchery) finish(id string, edit func(it *Hatch)) bool {
	if _, err := h.change(id, edit); err != nil {
		h.fail(id, fmt.Errorf("Failed to save hatch record: %v", err))
		return false
	}
	return true
}

// change reads, updates, and persists the hatch record under the mutex.
func (h *Hatchery) change(id string, edit func(it *Hatch)) (Hatch, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	data, err := os.ReadFile(filepath.Join(h.folder(id), record))
	if err != nil {
		return Hatch{}, err
	}
	var it Hatch
	if err := json.Unmarshal(data, &it); err != nil {
		return Hatch{}, err
	}
	edit(&it)
	it.Updated = time.Now()
	data, err = json.MarshalIndent(it, "", "  ")
	if err != nil {
		return Hatch{}, err
	}
	err = fsx.Write(filepath.Join(h.folder(id), record), append(data, '\n'), 0o600)
	if err == nil {
		delete(h.lost, id)
	}
	close(h.changed)
	h.changed = make(chan struct{})
	return it, err
}

// fail records a terminal failure reason in the hatch record (or in memory if saving fails) and notifies monitoring.
func (h *Hatchery) fail(id string, err error) {
	reason := strs.Full(hatch.Explain(err))
	it, saveErr := h.change(id, func(it *Hatch) {
		it.State, it.Error, it.Step = Failed, reason, ""
	})
	if saveErr != nil {
		h.mu.Lock()
		h.lost[id] = reason
		h.mu.Unlock()
		h.tell()
	}
	h.ended(it, "failed")
}

// ended emits the pet.hatched monitoring metric event.
func (h *Hatchery) ended(it Hatch, outcome string) {
	if h.monitor != nil {
		h.monitor.Tell(monitoring.Event{Name: petmonitoring.Hatched, Labels: map[string]string{"outcome": outcome},
			Values: map[string]float64{"images": float64(it.Images)}})
	}
}

// drawer returns a generation callback wrapped with pictureTime timeout and image counting.
func (h *Hatchery) drawer(cfg *config.Config, id string) (hatch.Draw, error) {
	service, err := h.service(cfg)
	if err != nil {
		return nil, err
	}
	job := &generation.Job{Config: cfg}
	return func(ctx context.Context, prompt string, from []byte, aspect string) ([]byte, error) {
		ctx, cancel := context.WithTimeout(ctx, pictureTime)
		defer cancel()
		request := generation.ImageRequest{Prompt: prompt, Aspect: aspect, Model: service.Model(cfg, generation.Image)}
		if from != nil {
			request.Image = generation.DataURL("image/png", from)
		}
		result := service.Images.Generate(ctx, job, request)
		if !result.OK {
			if errors.Is(ctx.Err(), context.DeadlineExceeded) {
				return nil, fmt.Errorf("%s timed out after %d minutes.", service.Title, int(pictureTime.Minutes()))
			}
			return nil, errors.New(cmp.Or(strings.TrimSpace(result.Error), service.Title+" returned no image."))
		}
		h.change(id, func(it *Hatch) { it.Images++ })
		data, _, err := job.Read(ctx, result.Media)
		if err != nil {
			return nil, fmt.Errorf("Failed to read image from %s: %v", service.Title, err)
		}
		return data, nil
	}, nil
}

// Look returns the background-keyed PNG bytes for candidate look i.
func (h *Hatchery) Look(id string, i int) ([]byte, error) {
	if !valid(id) {
		return nil, errNoHatch
	}
	return os.ReadFile(filepath.Join(h.folder(id), lookFile(i)))
}

// Sheet returns the hatched sprite sheet WebP bytes.
func (h *Hatchery) Sheet(id string) ([]byte, error) {
	if !valid(id) {
		return nil, errNoHatch
	}
	return os.ReadFile(filepath.Join(h.folder(id), sheetFile))
}

// Pick selects a candidate look and starts generating its animation rows and sprite sheet.
func (h *Hatchery) Pick(cfg *config.Config, id string, look int) (Hatch, error) {
	h.turn.Lock()
	defer h.turn.Unlock()
	it, err := h.Get(id)
	if err != nil {
		return Hatch{}, err
	}
	switch {
	case it.State != Picking:
		return Hatch{}, errors.New("Hatch is not waiting for a look selection.")
	case !slices.Contains(it.Drawn, look):
		return Hatch{}, fmt.Errorf("Look %d does not exist. Check the Hatch page for available looks.", look+1)
	}
	return h.run(cfg, id, func() (Hatch, error) {
		return h.change(id, func(it *Hatch) { it.State, it.Picked, it.Done, it.Step = Hatching, look, 0, "Drawing moves." })
	}, h.rows)
}

// Another generates one more candidate look for a hatch in the Picking state.
func (h *Hatchery) Another(cfg *config.Config, id string) (Hatch, error) {
	h.turn.Lock()
	defer h.turn.Unlock()
	it, err := h.Get(id)
	if err != nil {
		return Hatch{}, err
	}
	if it.State != Picking {
		return Hatch{}, errors.New("Hatch is not waiting for a look selection.")
	}
	if it.Looks >= len(hatch.BaseVariations) {
		return Hatch{}, fmt.Errorf("Hatch reached the %d look limit. Select a look, or start a new hatch with another description.",
			len(hatch.BaseVariations))
	}
	return h.run(cfg, id, func() (Hatch, error) {
		return h.change(id, func(it *Hatch) {
			it.Looks++
			it.State, it.Step = Drawing, "Drawing another look."
		})
	}, h.looks)
}

// rows generates missing animation rows from the selected look, composes the sprite sheet, and marks the hatch Ready.
func (h *Hatchery) rows(ctx context.Context, cfg *config.Config, id string) {
	it, err := h.Get(id)
	if err != nil {
		return
	}
	base, err := os.ReadFile(filepath.Join(h.folder(id), drawnLook(it.Picked)))
	if err != nil {
		h.fail(id, fmt.Errorf("Selected look image is missing: %v", err))
		return
	}
	draw, err := h.drawer(cfg, id)
	if err != nil {
		h.fail(id, err)
		return
	}
	drawn := map[string][]*image.NRGBA{}
	for _, state := range it.Rows {
		if frames := h.frames(id, state); frames != nil {
			drawn[state] = frames
		}
	}
	keep := func(state string, frames []*image.NRGBA) {
		for i, frame := range frames {
			var buf bytes.Buffer
			if png.Encode(&buf, frame) != nil || fsx.Write(filepath.Join(h.folder(id), rowFile(state, i)), buf.Bytes(), 0o600) != nil {
				return
			}
		}
		h.change(id, func(it *Hatch) {
			if !slices.Contains(it.Rows, state) {
				it.Rows = append(it.Rows, state)
			}
		})
	}
	progress := func(step hatch.Step) {
		h.change(id, func(it *Hatch) {
			switch step.Kind {
			case hatch.StepRow:
				it.Done = max(it.Done, step.Done)
				it.Step = "Generated " + hatch.Words(step.State) + " moves."
				if step.Failed != nil {
					it.Step = "Failed to generate " + hatch.Words(step.State) + " moves."
				}
			case hatch.StepCompose:
				it.Step = "Composing sprite sheet."
			}
		})
	}
	sheet, validation, err := hatch.Hatch(ctx, draw, base, it.Style, it.Looking, drawn, keep, progress)
	if ctx.Err() != nil {
		return
	}
	if err != nil {
		h.fail(id, err)
		return
	}
	var buf bytes.Buffer
	if err := nativewebp.Encode(&buf, sheet, &nativewebp.Options{CompressionLevel: nativewebp.BestCompression}); err != nil {
		h.fail(id, fmt.Errorf("Failed to encode sprite sheet: %v", err))
		return
	}
	if err := fsx.Write(filepath.Join(h.folder(id), sheetFile), buf.Bytes(), 0o600); err != nil {
		h.fail(id, fmt.Errorf("Failed to save sprite sheet: %v", err))
		return
	}
	h.finish(id, func(it *Hatch) {
		it.State, it.Done, it.Warnings, it.Step = Ready, it.Total, validation.Warnings, "Hatched. Keep or discard the pet."
	})
}

// frames loads all saved PNG frames for state, returning nil if any frame is missing or unreadable. The hatch folder is in the profile
// and its files can be replaced, so each frame is read through the guarded pictures reader, which refuses one past pet.MaxPixels from
// its header before decoding it.
func (h *Hatchery) frames(id, state string) []*image.NRGBA {
	count := hatch.FramesOf(state)
	if count == 0 {
		return nil
	}
	frames := make([]*image.NRGBA, 0, count)
	for i := range count {
		data, err := os.ReadFile(filepath.Join(h.folder(id), rowFile(state, i)))
		if err != nil {
			return nil
		}
		img, _, err := pictures.Read(data, pet.MaxPixels)
		if err != nil {
			return nil
		}
		frames = append(frames, pet.NRGBA(img))
	}
	return frames
}

// Keep installs the hatched pet into the user's pet store and deletes temporary hatch images.
func (h *Hatchery) Keep(id, title string) (Hatch, store.Installed, error) {
	h.turn.Lock()
	defer h.turn.Unlock()
	it, err := h.Get(id)
	if err != nil {
		return Hatch{}, store.Installed{}, err
	}
	if it.State != Ready {
		return Hatch{}, store.Installed{}, errors.New("Hatch has no ready pet to save.")
	}
	sheet, err := h.Sheet(id)
	if err != nil {
		return Hatch{}, store.Installed{}, fmt.Errorf("Hatch sprite sheet is missing: %v.", err)
	}
	title = cmp.Or(strings.TrimSpace(title), it.Title)
	manifest := pet.NewManifest("", title, it.Concept, "").Named("", "", "", pet.Generator)
	installed, err := h.pets.Keep(manifest, sheet, ".webp", title)
	if err != nil {
		return Hatch{}, store.Installed{}, err
	}
	kept, err := h.change(id, func(it *Hatch) {
		it.State, it.Pet, it.Title, it.Step = Kept, installed.Name, title, ""
	})
	if err != nil {
		// Pet is already saved in the store; report it as Kept even if the record write failed.
		it.State, it.Pet, it.Title, it.Step = Kept, installed.Name, title, ""
		kept = it
	}
	h.ended(kept, "kept")
	h.prune(id)
	return kept, installed, nil
}

// Discard cancels an active hatch or discards a waiting, stopped, or failed hatch and removes its images.
func (h *Hatchery) Discard(id string) (Hatch, error) {
	h.turn.Lock()
	defer h.turn.Unlock()
	it, err := h.Get(id)
	if err != nil {
		return Hatch{}, err
	}
	if it.State == Drawing || it.State == Hatching {
		return h.cancel(it)
	}
	if it.Ended() && it.State != Failed {
		return it, nil
	}
	failed := it.State == Failed
	if it, err = h.change(id, func(it *Hatch) { it.State, it.Step = Discarded, "" }); err != nil {
		return Hatch{}, fmt.Errorf("Failed to save hatch record: %v.", err)
	}
	// Failed hatches already reported their outcome to monitoring.
	if !failed {
		h.ended(it, "discarded")
	}
	h.prune(id)
	return it, nil
}

// Cancel cancels an active or waiting hatch and deletes its intermediate images.
func (h *Hatchery) Cancel(id string) (Hatch, error) {
	h.turn.Lock()
	defer h.turn.Unlock()
	it, err := h.Get(id)
	if err != nil {
		return Hatch{}, err
	}
	return h.cancel(it)
}

// cancel stops the active run, waits up to stopTime for it to exit, and deletes intermediate images.
func (h *Hatchery) cancel(it Hatch) (Hatch, error) {
	if it.Ended() {
		return it, nil
	}
	id := it.ID
	h.mu.Lock()
	r, ours := h.runs[id]
	h.mu.Unlock()
	if !ours && (it.State == Drawing || it.State == Hatching) {
		return Hatch{}, errors.New("Another icebath process is running this hatch. Stop it there.")
	}
	if ours {
		r.stop()
		select {
		case <-r.done:
		case <-time.After(stopTime):
		}
	}
	it, err := h.change(id, func(it *Hatch) { it.State, it.Step = Cancelled, "" })
	if err != nil {
		return Hatch{}, fmt.Errorf("Failed to save hatch record: %v.", err)
	}
	h.ended(it, "cancelled")
	h.prune(id)
	return it, nil
}

// prune deletes intermediate images while keeping hatch.json for active UI watchers.
func (h *Hatchery) prune(id string) {
	entries, _ := os.ReadDir(h.folder(id))
	for _, entry := range entries {
		if name := entry.Name(); name != record && name != running {
			os.Remove(filepath.Join(h.folder(id), name))
		}
	}
}

// Resume restarts a stopped or failed hatch from saved intermediate images.
func (h *Hatchery) Resume(cfg *config.Config, id string) (Hatch, error) {
	h.turn.Lock()
	defer h.turn.Unlock()
	it, err := h.Get(id)
	if err != nil {
		return Hatch{}, err
	}
	for _, other := range h.List(it.Profile) {
		if other.ID != id && !other.Ended() {
			return Hatch{}, fmt.Errorf("%s is still hatching. Finish or discard it in /hatch first.", other.Title)
		}
	}
	switch {
	case it.State == Stopped && it.Picked < 0, it.State == Failed && it.Picked < 0:
		return h.run(cfg, id, func() (Hatch, error) {
			return h.change(id, func(it *Hatch) { it.State, it.Error, it.Step = Drawing, "", "Drawing initial looks." })
		}, h.looks)
	case it.State == Stopped, it.State == Failed:
		return h.run(cfg, id, func() (Hatch, error) {
			return h.change(id, func(it *Hatch) { it.State, it.Error, it.Step = Hatching, "", "Drawing moves." })
		}, h.rows)
	}
	return Hatch{}, errors.New("Only stopped or failed hatches can be resumed.")
}

// hatchLook is the fallback polling interval when watching a hatch owned by another process.
const hatchLook = 5 * time.Second

// Watch streams hatch state updates until the hatch reaches a terminal state or ctx is canceled.
func (h *Hatchery) Watch(ctx context.Context, id string, send func(it Hatch) error) error {
	files := fsx.NewWatch(filepath.Join(h.folder(id), record))
	defer files.Close()
	var last Hatch
	first := true
	for {
		h.mu.Lock()
		changed := h.changed
		_, ours := h.runs[id]
		h.mu.Unlock()
		it, err := h.Get(id)
		if err != nil {
			return err
		}
		if first || !it.Updated.Equal(last.Updated) || it.State != last.State {
			if err := send(it); err != nil || it.Ended() {
				return err
			}
		}
		last, first = it, false
		// Poll periodically when another process owns the run or file watching is unavailable.
		var look <-chan time.Time
		if !files.Works() || !ours && (it.State == Drawing || it.State == Hatching) {
			look = time.After(hatchLook)
		}
		select {
		case <-ctx.Done():
			return nil
		case <-changed:
		case <-files.Changed():
		case <-look:
		}
	}
}
