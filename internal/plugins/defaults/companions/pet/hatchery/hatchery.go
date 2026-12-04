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
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// How a hatch stands
const (
	// First looks are being drawn, they are drawn and wait for the user to pick one, the moves of the look picked are being drawn,
	// and the pet is made and waits to be kept or let go
	Drawing  = "drawing"
	Picking  = "picking"
	Hatching = "hatching"
	Ready    = "ready"
	// The server ended while it drew, and it goes on from what it saved once asked
	Stopped = "stopped"
	// Ended: it failed, the user cancelled it, kept the pet or let it go
	Failed    = "failed"
	Cancelled = "cancelled"
	Kept      = "kept"
	Discarded = "discarded"
)

// Files of a hatch in its folder
const (
	record    = "hatch.json"
	running   = "running.lock"
	sheetFile = "sheet.webp"
)

// How long an ended hatch keeps its folder, and a hatch nobody touched in a while
const (
	endedKept = 24 * time.Hour
	idleKept  = 7 * 24 * time.Hour
)

// One hatch: what was asked, how it stands and what it drew so far, as hatch.json keeps it
type Hatch struct {
	ID string `json:"id"`
	// Profile it was asked in, whose image service draws it
	Profile string `json:"profile"`
	// The words that describe the pet, the style asked for, the first looks asked for, the title the pet gets, and whether it draws the
	// ways the pet looks too
	Concept string `json:"concept"`
	Style   string `json:"style"`
	Looks   int    `json:"looks"`
	Title   string `json:"title"`
	Looking bool   `json:"looking"`
	// Image service and model it draws with, and the price of a picture as the service lists it, empty when it lists none
	Service string `json:"service"`
	Model   string `json:"model"`
	Price   string `json:"price,omitempty"`
	State   string `json:"state"`
	// First looks drawn, by their place, and the one picked, -1 before one is
	Drawn  []int `json:"drawn"`
	Picked int   `json:"picked"`
	// Rows drawn, by their state, and how far the rows went: done of total
	Rows  []string `json:"rows,omitempty"`
	Done  int      `json:"done"`
	Total int      `json:"total"`
	// What goes on now in words, and why it failed
	Step  string `json:"step,omitempty"`
	Error string `json:"error,omitempty"`
	// What the check of the sheet found worth knowing
	Warnings []string `json:"warnings,omitempty"`
	// Pictures drawn so far, which the service charges for
	Images int `json:"images"`
	// Name of the pet once it is kept
	Pet     string    `json:"pet,omitempty"`
	Created time.Time `json:"created"`
	Updated time.Time `json:"updated"`
}

// Whether the hatch ended for good
func (h Hatch) Ended() bool {
	return h.State == Failed || h.State == Cancelled || h.State == Kept || h.State == Discarded
}

// What a hatch is going to cost, said before it starts
type Quote struct {
	// Service and model it would draw with, and the price of one picture as the service lists it, empty when it lists none
	Service, Title, Model, Price string
	// Pictures it draws at least and at most, three tries of a row being the most
	Least, Most int
	// Why it can't draw at all with the settings, in words. Empty when it can
	Problem string
}

// The hatches of the settings folder and the ones this process runs
type Hatchery struct {
	dir      string
	pets     *store.Store
	services *generation.Generation
	monitor  *monitoring.Monitoring
	mu       sync.Mutex
	// Hatches this process runs, each with what stops it
	runs map[string]*run
	// Closed and made again each time a hatch changed, which the watchers wait on
	changed chan struct{}
}

// A hatch this process runs
type run struct {
	stop context.CancelFunc
}

func New(pets *store.Store, services *generation.Generation, mo *monitoring.Monitoring) *Hatchery {
	return &Hatchery{dir: pets.Hatching(), pets: pets, services: services, monitor: mo, runs: map[string]*run{}, changed: make(chan struct{})}
}

// Folder of a hatch
func (h *Hatchery) folder(id string) string { return filepath.Join(h.dir, id) }

// Whether the text can be the id of a hatch, so it never reaches outside the folder of the hatches
func valid(id string) bool {
	if len(id) != 16 {
		return false
	}
	_, err := hex.DecodeString(id)
	return err == nil
}

// The hatch of the id as it stands: one drawn by no process any more, as after the server ended, read as stopped
func (h *Hatchery) Get(id string) (Hatch, error) {
	if !valid(id) {
		return Hatch{}, errors.New("There is no hatch of that id.")
	}
	data, err := os.ReadFile(filepath.Join(h.folder(id), record))
	if err != nil {
		return Hatch{}, errors.New("There is no hatch of that id. It may have ended a while ago.")
	}
	var it Hatch
	if err := json.Unmarshal(data, &it); err != nil {
		return Hatch{}, fmt.Errorf("The record of the hatch does not read: %v.", err)
	}
	if (it.State == Drawing || it.State == Hatching) && !h.held(id) {
		it.State, it.Step = Stopped, "icebath stopped while it was drawn. Go on to finish it."
	}
	return it, nil
}

// Whether a process draws the hatch now, which holds the lock of its folder for as long as it does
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

// The hatches of the profile, newest first. Ended ones past a day and untouched ones past a week swept away first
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

// Removes the folders of hatches that ended over a day ago and of those nobody touched in a week, a hatch being drawn kept
func (h *Hatchery) sweep() {
	entries, _ := os.ReadDir(h.dir)
	for _, entry := range entries {
		if !entry.IsDir() || !valid(entry.Name()) {
			continue
		}
		it, err := h.Get(entry.Name())
		if err != nil || it.State == Drawing || it.State == Hatching {
			continue
		}
		if age := time.Since(it.Updated); it.Ended() && age > endedKept || age > idleKept {
			os.RemoveAll(h.folder(it.ID))
		}
	}
}

// Writes the record of the hatch and tells the watchers it changed
func (h *Hatchery) save(it *Hatch) error {
	it.Updated = time.Now()
	data, err := json.MarshalIndent(it, "", "  ")
	if err != nil {
		return err
	}
	err = fsx.Write(filepath.Join(h.folder(it.ID), record), append(data, '\n'), 0o600)
	h.mu.Lock()
	close(h.changed)
	h.changed = make(chan struct{})
	h.mu.Unlock()
	return err
}

// The image service the settings hatch with: the one Image service names, otherwise the profile's. An error in words when it is not set up
// or draws from no picture, which the moves of a pet are drawn from
func (h *Hatchery) service(cfg *config.Config) (generation.Service, error) {
	if name := strings.TrimSpace(cfg.GetString(petconfig.HatchService)); name != "" {
		service, ok := h.services.Service(cfg, generation.Image, name)
		switch {
		case !ok:
			return generation.Service{}, fmt.Errorf("The image service %s set for hatching is not installed. Pick another in /settings, under Pet.", name)
		case !service.Set(cfg):
			return generation.Service{}, fmt.Errorf("%s is not set up yet. Set it up in /images, or pick another service for hatching.", service.Title)
		}
		return service, draws(cfg, service)
	}
	service, err := h.services.Active(cfg, generation.Image)
	if err != nil || !service.Set(cfg) {
		return generation.Service{}, errors.New("No image service is set up, and hatching draws the pet with one. Set one up in /images, " +
			"such as OpenAI or OpenRouter.")
	}
	return service, draws(cfg, service)
}

// Why the service can't draw the moves of a pet: it takes no picture to draw from
func draws(cfg *config.Config, service generation.Service) error {
	if service.Images.Takes == nil || service.Images.Takes(cfg).References < 1 {
		return fmt.Errorf("%s can't draw from a picture, which hatching needs to keep the pet the same in every move. Pick a service that "+
			"can in /images, such as OpenAI, OpenRouter, FAL or Krea.", service.Title)
	}
	return nil
}

// Model the service draws with for the settings, and its price as the service lists it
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

// What a hatch of so many first looks costs with the settings: the service and model, the price of a picture, how many it draws, or why
// it can't draw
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

// First looks a hatch draws: those asked for, otherwise the setting, within one and four
func looksOf(cfg *config.Config, looks int) int {
	if looks <= 0 {
		looks = cfg.GetInt(petconfig.HatchLooks)
	}
	return max(1, min(petconfig.MostLooks, looks))
}

// Starts a hatch of the pet the words describe in the profile: its first looks drawn in the background, each saved as it comes
func (h *Hatchery) Start(ctx context.Context, cfg *config.Config, concept, style string, looks int, title string, looking bool) (Hatch,
	error) {
	concept = strings.TrimSpace(concept)
	if concept == "" {
		return Hatch{}, errors.New("Describe the pet to hatch, such as /hatch a sleepy fox in a scarf.")
	}
	service, err := h.service(cfg)
	if err != nil {
		return Hatch{}, err
	}
	style = strings.ToLower(cmp.Or(strings.TrimSpace(style), cfg.GetString(petconfig.HatchStyle), "auto"))
	if !slices.Contains(hatch.Styles, style) {
		return Hatch{}, fmt.Errorf("There is no style %s. The styles are %s.", style, strings.Join(hatch.Styles, ", "))
	}
	var random [8]byte
	rand.Read(random[:])
	it := Hatch{ID: hex.EncodeToString(random[:]), Profile: cfg.Profile(), Concept: concept, Style: style, Looks: looksOf(cfg, looks),
		Title: cmp.Or(strings.TrimSpace(title), pet.TitleOf(concept), "Pet"), Service: service.Name, State: Drawing, Picked: -1,
		Looking: looking, Total: hatch.Steps(looking), Step: "Drawing the first looks...", Created: time.Now()}
	it.Model, it.Price = model(ctx, cfg, service)
	if err := os.MkdirAll(h.folder(it.ID), 0o700); err != nil {
		return Hatch{}, err
	}
	return h.run(cfg, it.ID, func() (Hatch, error) { return it, h.save(&it) }, h.looks)
}

// Takes the lock of the hatch for this process, saves what starts it and runs the work in the background until it returns or is
// cancelled: the lock is held before the hatch says it is drawn, so no other process draws it too and no reading takes it for stopped
func (h *Hatchery) run(cfg *config.Config, id string, saved func() (Hatch, error), work func(ctx context.Context, cfg *config.Config,
	id string)) (Hatch, error) {
	h.mu.Lock()
	_, ours := h.runs[id]
	h.mu.Unlock()
	if ours {
		return Hatch{}, errors.New("This hatch is being drawn already.")
	}
	release, free, err := fsx.TryLock(filepath.Join(h.folder(id), running))
	if err != nil {
		return Hatch{}, err
	}
	if !free {
		return Hatch{}, errors.New("Another icebath draws this hatch now.")
	}
	ctx, stop := context.WithCancel(context.Background())
	h.mu.Lock()
	h.runs[id] = &run{stop: stop}
	h.mu.Unlock()
	done := func() {
		h.mu.Lock()
		delete(h.runs, id)
		h.mu.Unlock()
		stop()
		release()
	}
	it, err := saved()
	if err != nil {
		done()
		return Hatch{}, err
	}
	go func() {
		defer done()
		work(ctx, cfg, id)
	}()
	return it, nil
}

// Draws the first looks the hatch lacks, saving each as it comes, then waits for the user to pick one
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
	_, err = hatch.Looks(ctx, draw, it.Concept, it.Style, it.Looks, func(i int) bool { return slices.Contains(it.Drawn, i) }, func(look hatch.Look) {
		if look.Err != nil || ctx.Err() != nil {
			return
		}
		mu.Lock()
		defer mu.Unlock()
		if os.WriteFile(filepath.Join(h.folder(id), lookFile(look.Index)), look.PNG, 0o600) != nil {
			return
		}
		h.change(id, func(it *Hatch) {
			it.Drawn = append(it.Drawn, look.Index)
			sort.Ints(it.Drawn)
			it.Step = fmt.Sprintf("Drew %d of %d first looks...", len(it.Drawn), it.Looks)
		})
	})
	if ctx.Err() != nil {
		return
	}
	if err != nil {
		h.fail(id, err)
		return
	}
	h.change(id, func(it *Hatch) {
		it.State, it.Step = Picking, "Pick the look to hatch."
		if len(it.Drawn) == 1 {
			it.Step = "Hatch this look, or draw another."
		}
	})
}

// File of a first look
func lookFile(i int) string { return "look-" + strconv.Itoa(i) + ".png" }

// File of a frame of a row
func rowFile(state string, i int) string { return "row-" + state + "-" + strconv.Itoa(i) + ".png" }

// Changes the record of the hatch and saves it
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
	close(h.changed)
	h.changed = make(chan struct{})
	return it, err
}

// Marks the hatch failed with why, in words a user acts on, and tells monitoring
func (h *Hatchery) fail(id string, err error) {
	it, _ := h.change(id, func(it *Hatch) {
		it.State, it.Error, it.Step = Failed, strs.Full(hatch.Explain(err)), ""
	})
	h.ended(it, "failed")
}

// Tells monitoring a hatch ended and how, with the pictures it drew
func (h *Hatchery) ended(it Hatch, outcome string) {
	if h.monitor != nil {
		h.monitor.Tell(monitoring.Event{Name: petmonitoring.Hatched, Labels: map[string]string{"outcome": outcome},
			Values: map[string]float64{"images": float64(it.Images)}})
	}
}

// Draws one picture through the image service of the settings, each picture counted on the hatch as it is drawn
func (h *Hatchery) drawer(cfg *config.Config, id string) (hatch.Draw, error) {
	service, err := h.service(cfg)
	if err != nil {
		return nil, err
	}
	job := &generation.Job{Config: cfg}
	return func(ctx context.Context, prompt string, from []byte, aspect string) ([]byte, error) {
		request := generation.ImageRequest{Prompt: prompt, Aspect: aspect, Model: service.Model(cfg, generation.Image)}
		if from != nil {
			request.Image = generation.DataURL("image/png", from)
		}
		result := service.Images.Generate(ctx, job, request)
		h.change(id, func(it *Hatch) { it.Images++ })
		if !result.OK {
			return nil, errors.New(cmp.Or(strings.TrimSpace(result.Error), service.Title+" drew nothing."))
		}
		data, _, err := job.Read(ctx, result.Media)
		return data, err
	}, nil
}

// The picture of a first look of the hatch, as PNG
func (h *Hatchery) Look(id string, i int) ([]byte, error) {
	if !valid(id) {
		return nil, errors.New("There is no hatch of that id.")
	}
	return os.ReadFile(filepath.Join(h.folder(id), lookFile(i)))
}

// The sheet of the pet a hatch made, as WebP
func (h *Hatchery) Sheet(id string) ([]byte, error) {
	if !valid(id) {
		return nil, errors.New("There is no hatch of that id.")
	}
	return os.ReadFile(filepath.Join(h.folder(id), sheetFile))
}

// Draws the moves of the look picked: each row in the background, saved as it comes, then the sheet made and checked, to be kept
func (h *Hatchery) Pick(cfg *config.Config, id string, look int) (Hatch, error) {
	it, err := h.Get(id)
	if err != nil {
		return Hatch{}, err
	}
	if it.State != Picking || !slices.Contains(it.Drawn, look) {
		return Hatch{}, errors.New("That look can't be picked: the hatch is not waiting for one, or has no look of that number.")
	}
	return h.run(cfg, id, func() (Hatch, error) {
		return h.change(id, func(it *Hatch) { it.State, it.Picked, it.Done, it.Step = Hatching, look, 0, "Drawing the moves..." })
	}, h.rows)
}

// Draws one more first look of a hatch waiting for a pick, as many in all as there are ways a look is told apart from the others
func (h *Hatchery) Another(cfg *config.Config, id string) (Hatch, error) {
	it, err := h.Get(id)
	if err != nil {
		return Hatch{}, err
	}
	if it.State != Picking {
		return Hatch{}, errors.New("The hatch is not waiting for a look to be picked.")
	}
	if it.Looks >= len(hatch.BaseVariations) {
		return Hatch{}, errors.New("The hatch has drawn as many looks as it can. Pick one, or start again with other words.")
	}
	return h.run(cfg, id, func() (Hatch, error) {
		return h.change(id, func(it *Hatch) {
			it.Looks++
			it.State, it.Step = Drawing, "Drawing another look..."
		})
	}, h.looks)
}

// Draws the rows the hatch has not drawn yet, saving each as it comes, then makes the sheet
func (h *Hatchery) rows(ctx context.Context, cfg *config.Config, id string) {
	it, err := h.Get(id)
	if err != nil {
		return
	}
	base, err := h.Look(id, it.Picked)
	if err != nil {
		h.fail(id, fmt.Errorf("the look picked is gone: %w", err))
		return
	}
	draw, err := h.drawer(cfg, id)
	if err != nil {
		h.fail(id, err)
		return
	}
	drawn := map[string][]*image.NRGBA{}
	for _, state := range it.Rows {
		if frames := h.frames(id, state); len(frames) > 0 {
			drawn[state] = frames
		}
	}
	keep := func(state string, frames []*image.NRGBA) {
		for i, frame := range frames {
			var buf bytes.Buffer
			if png.Encode(&buf, frame) != nil || os.WriteFile(filepath.Join(h.folder(id), rowFile(state, i)), buf.Bytes(), 0o600) != nil {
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
				it.Step = fmt.Sprintf("Drew the %s row, %d of %d...", step.State, step.Done, step.Total)
				if step.Failed != nil {
					it.Step = fmt.Sprintf("The %s row could not be drawn, %d of %d...", step.State, step.Done, step.Total)
				}
			case hatch.StepCompose:
				it.Step = "Putting the sheet together..."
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
		h.fail(id, fmt.Errorf("the sheet could not be written: %w", err))
		return
	}
	if err := os.WriteFile(filepath.Join(h.folder(id), sheetFile), buf.Bytes(), 0o600); err != nil {
		h.fail(id, fmt.Errorf("the sheet could not be written: %w", err))
		return
	}
	h.change(id, func(it *Hatch) {
		it.State, it.Done, it.Warnings, it.Step = Ready, it.Total, validation.Warnings, "Hatched. Keep the pet, or let it go."
	})
}

// Frames of a row the hatch drew before, in their order. None when a frame is missing
func (h *Hatchery) frames(id, state string) []*image.NRGBA {
	var frames []*image.NRGBA
	for i := 0; ; i++ {
		data, err := os.ReadFile(filepath.Join(h.folder(id), rowFile(state, i)))
		if err != nil {
			return frames
		}
		img, err := png.Decode(bytes.NewReader(data))
		if err != nil {
			return nil
		}
		frames = append(frames, pet.NRGBA(img))
	}
}

// Keeps the pet a hatch made among the user's own pets under the title, the hatch's own when none is given
func (h *Hatchery) Keep(id, title string) (Hatch, store.Installed, error) {
	it, err := h.Get(id)
	if err != nil {
		return Hatch{}, store.Installed{}, err
	}
	if it.State != Ready {
		return Hatch{}, store.Installed{}, errors.New("The hatch has no pet ready to keep.")
	}
	sheet, err := h.Sheet(id)
	if err != nil {
		return Hatch{}, store.Installed{}, fmt.Errorf("The sheet of the hatch is gone: %v.", err)
	}
	title = cmp.Or(strings.TrimSpace(title), it.Title)
	manifest := pet.NewManifest("", title, it.Concept, "").Named("", "", "", pet.Generator)
	installed, err := h.pets.Keep(manifest, sheet, ".webp", title)
	if err != nil {
		return Hatch{}, store.Installed{}, err
	}
	it, err = h.change(id, func(it *Hatch) {
		it.State, it.Pet, it.Title, it.Step = Kept, installed.Name, title, ""
	})
	h.ended(it, "kept")
	return it, installed, err
}

// Lets go of the pet a hatch made, or of a hatch waiting for a pick, stopped or failed, its pictures removed
func (h *Hatchery) Discard(id string) (Hatch, error) {
	it, err := h.Get(id)
	if err != nil {
		return Hatch{}, err
	}
	if it.State == Drawing || it.State == Hatching {
		return h.Cancel(id)
	}
	if it.Ended() && it.State != Failed {
		return it, nil
	}
	failed := it.State == Failed
	if it, err = h.change(id, func(it *Hatch) { it.State, it.Step = Discarded, "" }); err != nil {
		return Hatch{}, err
	}
	// A hatch that failed told monitoring how it ended already
	if !failed {
		h.ended(it, "discarded")
	}
	h.prune(id)
	return it, nil
}

// Stops a hatch being drawn in this process or waiting, its pictures removed
func (h *Hatchery) Cancel(id string) (Hatch, error) {
	it, err := h.Get(id)
	if err != nil {
		return Hatch{}, err
	}
	if it.Ended() {
		return it, nil
	}
	h.mu.Lock()
	r, ours := h.runs[id]
	h.mu.Unlock()
	if !ours && (it.State == Drawing || it.State == Hatching) {
		return Hatch{}, errors.New("Another icebath draws this hatch, so it is stopped there.")
	}
	if ours {
		r.stop()
	}
	if it, err = h.change(id, func(it *Hatch) { it.State, it.Step = Cancelled, "" }); err != nil {
		return Hatch{}, err
	}
	h.ended(it, "cancelled")
	h.prune(id)
	return it, nil
}

// Removes the pictures of an ended hatch, its record kept a day for the windows that follow it
func (h *Hatchery) prune(id string) {
	entries, _ := os.ReadDir(h.folder(id))
	for _, entry := range entries {
		if name := entry.Name(); name != record && name != running {
			os.Remove(filepath.Join(h.folder(id), name))
		}
	}
}

// Goes on with a hatch the server stopped while it drew, from the looks and rows it saved, or draws again a hatch that failed
func (h *Hatchery) Resume(cfg *config.Config, id string) (Hatch, error) {
	it, err := h.Get(id)
	if err != nil {
		return Hatch{}, err
	}
	switch {
	case it.State == Stopped && it.Picked < 0, it.State == Failed && it.Picked < 0:
		return h.run(cfg, id, func() (Hatch, error) {
			return h.change(id, func(it *Hatch) { it.State, it.Error, it.Step = Drawing, "", "Drawing the first looks..." })
		}, h.looks)
	case it.State == Stopped, it.State == Failed:
		return h.run(cfg, id, func() (Hatch, error) {
			return h.change(id, func(it *Hatch) { it.State, it.Error, it.Step = Hatching, "", "Drawing the moves..." })
		}, h.rows)
	}
	return Hatch{}, errors.New("Only a hatch that stopped or failed can go on.")
}

// hatchLook is the watch's read interval for a hatch another process draws.
// The watch also uses it when the folder sends no change events.
const hatchLook = 5 * time.Second

// Watch sends the hatch now, then again on each change, until it ends or ctx ends.
// This process's saves wake it, and file events wake it for another process's writes.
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
		// Another process may stop drawing without a word, and a silent folder needs reading.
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
