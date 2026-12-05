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

// Hatch states. Drawing draws the first looks, Picking waits for the user to pick a look, Hatching draws the picked look's moves, and Ready
// has the pet made and waits for the user to keep or discard it. Stopped is a hatch that stopped drawing because its server ended, and it
// continues from its saved pictures when the user asks. The rest have ended: the hatch failed, the user cancelled it, or its pet was kept or discarded.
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

// record, running and sheetFile are a hatch folder's record, its drawing process's lock and the made sheet. drawnFile ends the file name
// of a first look in its original drawing, background included.
const (
	record    = "hatch.json"
	running   = "running.lock"
	sheetFile = "sheet.webp"
	drawnFile = "-drawn.png"
)

// endedKept is how long an ended hatch keeps its folder, idleKept how long an untouched hatch keeps it, and lostKept how long a folder
// without a readable record is left alone before it is removed.
const (
	endedKept = 24 * time.Hour
	idleKept  = 7 * 24 * time.Hour
	lostKept  = time.Hour
)

// pictureTime is the time limit for one picture from the image service, and stopTime how long a cancel waits for the hatch's work to stop
// before it removes the pictures.
const (
	pictureTime = 5 * time.Minute
	stopTime    = 30 * time.Second
)

// Hatch is one hatch in its hatch.json record. Profile is its starting profile, and that profile's image service draws it. Concept,
// Style, Looks, Title and Looking are the requested description, style, first looks, pet title and looking poses. Service and Model are
// the image service's title and its model, and Price is the service's price for one picture, empty when the service does not list a
// price. Drawn has the drawn first looks by number, and Picked is the picked look, -1 before a pick. Rows has the drawn move rows by
// state, and Done and Total count the move rows. Step describes the current work, Error is the failure reason, and Warnings has the sheet
// check's notes. Images counts the pictures drawn so far, which the service charges, and Pet is the kept pet's name.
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

// Ended reports whether the hatch ended for good.
func (h Hatch) Ended() bool {
	return h.State == Failed || h.State == Cancelled || h.State == Kept || h.State == Discarded
}

// Quote is a hatch's cost before it starts: the service's name and title, its model, and its price for one picture, empty when the
// service does not list a price. Least and Most are the picture counts with every row drawn at the first try and at the third. Problem
// says why the profile can't hatch, and is empty when it can.
type Quote struct {
	Service, Title, Model, Price string
	Least, Most                  int
	Problem                      string
}

// Hatchery has the hatches in the settings folder and this process's running hatches in runs. The watchers wait on changed, which is
// closed and made again each time a hatch changed. turn makes every hatch state change wait for the previous change, so two terminals
// acting on one hatch, or starting two hatches, at the same time get one clear outcome each. lost has the failure reason for each hatch
// with an unsaved final record, such as on a full disk, so the hatch still ends with its reason.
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

// run is a hatch this process runs: what stops its work, and a channel closed once the work returned.
type run struct {
	stop context.CancelFunc
	done chan struct{}
}

func New(pets *store.Store, services *generation.Generation, mo *monitoring.Monitoring) *Hatchery {
	return &Hatchery{dir: pets.Hatching(), pets: pets, services: services, monitor: mo, runs: map[string]*run{}, changed: make(chan struct{}),
		lost: map[string]string{}}
}

// folder returns a hatch's folder.
func (h *Hatchery) folder(id string) string { return filepath.Join(h.dir, id) }

// valid reports whether the text can be a hatch id, so an id never reaches outside the hatches' folder.
func valid(id string) bool {
	if len(id) != 16 {
		return false
	}
	_, err := hex.DecodeString(id)
	return err == nil
}

// errNoHatch is the refusal for a hatch id that has no hatch.
var errNoHatch = errors.New("There is no hatch with that id. It may have ended over a day ago.")

// Get returns the hatch with the id. A hatch that no process draws any more, such as after its server ended, reads as stopped, and a hatch
// with an unsaved final record reads as failed with its reason.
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
		return Hatch{}, fmt.Errorf("The hatch record is invalid: %v.", err)
	}
	if !it.Ended() && !h.held(id) {
		h.mu.Lock()
		reason, lost := h.lost[id]
		h.mu.Unlock()
		switch {
		case lost:
			it.State, it.Error, it.Step = Failed, reason, ""
		case it.State == Drawing || it.State == Hatching:
			it.State, it.Step = Stopped, "The hatch stopped because icebath closed."
		}
	}
	return it, nil
}

// held reports whether a process draws the hatch now. That process has the lock on the hatch's folder for as long as it draws.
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

// List returns the profile's hatches, newest first, after sweeping away the folders that sweep removes.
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

// sweep removes the folders of hatches that ended over a day ago, of hatches untouched for a week, and of hatches without a readable
// record for an hour, such as a hatch that failed to start on a full disk. A hatch being drawn stays.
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

// tell wakes every watcher, because a hatch changed.
func (h *Hatchery) tell() {
	h.mu.Lock()
	close(h.changed)
	h.changed = make(chan struct{})
	h.mu.Unlock()
}

// save writes the hatch's record and tells the watchers it changed.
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

// service returns the image service for hatching: the service in the Image service setting, otherwise the profile's image service. It
// returns the reason in words when that service is not set up or does not accept a reference picture, which a pet's moves need.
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
		return generation.Service{}, errors.New("Hatching needs an image service. Set one up in /images, such as OpenAI or OpenRouter.")
	}
	return service, draws(cfg, service)
}

// draws returns why the service can't draw a pet's moves: it does not accept a reference picture.
func draws(cfg *config.Config, service generation.Service) error {
	if service.Images.Takes == nil || service.Images.Takes(cfg).References < 1 {
		return fmt.Errorf("Hatching needs an image service that accepts a reference picture, and %s does not. Pick one such as OpenAI, "+
			"OpenRouter, FAL or Krea in /images.", service.Title)
	}
	return nil
}

// model returns the model that the service draws with for the settings, and the service's price for it.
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

// Quote returns what a hatch with the first looks costs with the settings: the service and model, the price of a picture and how many it
// draws, or why the profile can't hatch.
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

// looksOf returns the first looks a hatch draws: the requested count, otherwise the setting's count, from one to petconfig.MostLooks.
func looksOf(cfg *config.Config, looks int) int {
	if looks <= 0 {
		looks = cfg.GetInt(petconfig.HatchLooks)
	}
	return max(1, min(petconfig.MostLooks, looks))
}

// Start starts hatching the described pet in the profile. Its first looks are drawn in the background, and each look is saved when it
// arrives. A profile hatches one pet at a time, so a hatch that runs or waits for the user makes Start refuse. A failed start removes its
// folder.
func (h *Hatchery) Start(ctx context.Context, cfg *config.Config, concept, style string, looks int, title string, looking bool) (Hatch,
	error) {
	concept = strings.TrimSpace(concept)
	if concept == "" {
		return Hatch{}, errors.New("Give the pet's description to hatch it, such as /hatch a sleepy fox in a scarf.")
	}
	service, err := h.service(cfg)
	if err != nil {
		return Hatch{}, err
	}
	style = strings.ToLower(cmp.Or(strings.TrimSpace(style), cfg.GetString(petconfig.HatchStyle), "auto"))
	if !slices.Contains(hatch.Styles, style) {
		return Hatch{}, fmt.Errorf("%s is not a valid style. The styles are %s.", style, strings.Join(hatch.Styles, ", "))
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
		Looking: looking, Total: hatch.Steps(looking), Step: "Drawing the first looks.", Created: time.Now()}
	it.Model, it.Price = model(ctx, cfg, service)
	if err := os.MkdirAll(h.folder(it.ID), 0o700); err != nil {
		return Hatch{}, fmt.Errorf("The hatch folder could not be made: %v.", err)
	}
	started, err := h.run(cfg, it.ID, func() (Hatch, error) { return it, h.save(&it) }, h.looks)
	if err != nil {
		os.RemoveAll(h.folder(it.ID))
		return Hatch{}, err
	}
	return started, nil
}

// run takes the hatch's lock for this process, saves the change that starts the work, and runs the work in the background until it
// returns or is cancelled. The lock is taken before the hatch reads as drawn, so no other process draws it too and no reading takes it for
// stopped.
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
		return Hatch{}, fmt.Errorf("The hatch could not be locked: %v.", err)
	}
	if !free {
		return Hatch{}, errors.New("Another icebath is drawing this hatch.")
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
		return Hatch{}, fmt.Errorf("The hatch record could not be saved: %v.", err)
	}
	go func() {
		defer done()
		work(ctx, cfg, id)
	}()
	return it, nil
}

// looks draws the first looks that the hatch lacks and saves each look when it arrives, then waits for the user to pick a look. When no
// look could be saved, such as on a full disk, the hatch fails with the reason.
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
			it.Step = fmt.Sprintf("Drew %d of %d looks.", len(it.Drawn), it.Looks)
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
		h.fail(id, fmt.Errorf("The looks could not be saved: %v", cmp.Or(unsaved, error(errNoLook))))
		return
	}
	h.finish(id, func(it *Hatch) {
		it.State, it.Step = Picking, "Pick the look to hatch."
		if len(it.Drawn) == 1 {
			it.Step = "Hatch this look, or draw another."
		}
	})
}

// errNoLook is the failure reason for a hatch when its image service did not return a look.
var errNoLook = errors.New("the image service did not return a look")

// keepLook saves a first look keyed and in its original drawing. The original keeps its flat background, and the moves are drawn from it.
// A look that can't be saved whole has both files removed.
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

// lookFile returns a first look's keyed file, and drawnLook its original file.
func lookFile(i int) string  { return "look-" + strconv.Itoa(i) + ".png" }
func drawnLook(i int) string { return "look-" + strconv.Itoa(i) + drawnFile }

// rowFile returns one move row frame's file.
func rowFile(state string, i int) string { return "row-" + state + "-" + strconv.Itoa(i) + ".png" }

// finish saves the change that ends one step in a hatch's work, such as reaching Picking or Ready. When the record can't be saved, the
// hatch fails with the reason instead of reading as stopped, and finish reports false.
func (h *Hatchery) finish(id string, edit func(it *Hatch)) bool {
	if _, err := h.change(id, edit); err != nil {
		h.fail(id, fmt.Errorf("The hatch record could not be saved: %v", err))
		return false
	}
	return true
}

// change changes the hatch's record and saves it.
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

// fail marks the hatch failed with the reason in words a user can act on, and tells monitoring. When the record can't be saved, the
// reason is kept in memory, so the hatch still reads as failed with it once its work returns.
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

// ended tells monitoring how a hatch ended, with the pictures it drew.
func (h *Hatchery) ended(it Hatch, outcome string) {
	if h.monitor != nil {
		h.monitor.Tell(monitoring.Event{Name: petmonitoring.Hatched, Labels: map[string]string{"outcome": outcome},
			Values: map[string]float64{"images": float64(it.Images)}})
	}
}

// drawer returns what draws one picture through the settings' image service, within pictureTime. Each picture the service returns counts
// on the hatch, and a refusal or a timeout returns the reason in words.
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
				return nil, fmt.Errorf("%s did not return a picture within %d minutes.", service.Title, int(pictureTime.Minutes()))
			}
			return nil, errors.New(cmp.Or(strings.TrimSpace(result.Error), service.Title+" did not return a picture."))
		}
		h.change(id, func(it *Hatch) { it.Images++ })
		data, _, err := job.Read(ctx, result.Media)
		if err != nil {
			return nil, fmt.Errorf("The picture from %s could not be read: %v", service.Title, err)
		}
		return data, nil
	}, nil
}

// Look returns one of the hatch's first looks as PNG with its background keyed out.
func (h *Hatchery) Look(id string, i int) ([]byte, error) {
	if !valid(id) {
		return nil, errNoHatch
	}
	return os.ReadFile(filepath.Join(h.folder(id), lookFile(i)))
}

// Sheet returns the hatched pet's sheet as WebP.
func (h *Hatchery) Sheet(id string) ([]byte, error) {
	if !valid(id) {
		return nil, errNoHatch
	}
	return os.ReadFile(filepath.Join(h.folder(id), sheetFile))
}

// Pick draws the picked look's moves in the background and saves each row when it arrives, then makes and checks the sheet, which waits
// to be kept.
func (h *Hatchery) Pick(cfg *config.Config, id string, look int) (Hatch, error) {
	h.turn.Lock()
	defer h.turn.Unlock()
	it, err := h.Get(id)
	if err != nil {
		return Hatch{}, err
	}
	switch {
	case it.State != Picking:
		return Hatch{}, errors.New("The hatch is not waiting for a look to be picked.")
	case !slices.Contains(it.Drawn, look):
		return Hatch{}, fmt.Errorf("There is no look %d. The Hatch page shows the looks drawn.", look+1)
	}
	return h.run(cfg, id, func() (Hatch, error) {
		return h.change(id, func(it *Hatch) { it.State, it.Picked, it.Done, it.Step = Hatching, look, 0, "Drawing the moves." })
	}, h.rows)
}

// Another draws one more first look for a hatch waiting for a pick, up to one look for each way that the prompts tell looks apart.
func (h *Hatchery) Another(cfg *config.Config, id string) (Hatch, error) {
	h.turn.Lock()
	defer h.turn.Unlock()
	it, err := h.Get(id)
	if err != nil {
		return Hatch{}, err
	}
	if it.State != Picking {
		return Hatch{}, errors.New("The hatch is not waiting for a look to be picked.")
	}
	if it.Looks >= len(hatch.BaseVariations) {
		return Hatch{}, fmt.Errorf("The hatch reached the %d look limit. Pick a look, or hatch again with another description.",
			len(hatch.BaseVariations))
	}
	return h.run(cfg, id, func() (Hatch, error) {
		return h.change(id, func(it *Hatch) {
			it.Looks++
			it.State, it.Step = Drawing, "Drawing another look."
		})
	}, h.looks)
}

// rows draws the move rows that the hatch has not drawn yet from the picked look's original drawing, and saves each row when it arrives.
// It then makes and saves the sheet, and the hatch waits to be kept.
func (h *Hatchery) rows(ctx context.Context, cfg *config.Config, id string) {
	it, err := h.Get(id)
	if err != nil {
		return
	}
	base, err := os.ReadFile(filepath.Join(h.folder(id), drawnLook(it.Picked)))
	if err != nil {
		h.fail(id, fmt.Errorf("The picked look is missing: %v", err))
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
				it.Step = "Drew the " + hatch.Words(step.State) + " moves."
				if step.Failed != nil {
					it.Step = "The " + hatch.Words(step.State) + " moves could not be drawn."
				}
			case hatch.StepCompose:
				it.Step = "Putting the sheet together."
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
		h.fail(id, fmt.Errorf("The sheet could not be encoded: %v", err))
		return
	}
	if err := fsx.Write(filepath.Join(h.folder(id), sheetFile), buf.Bytes(), 0o600); err != nil {
		h.fail(id, fmt.Errorf("The sheet could not be saved: %v", err))
		return
	}
	h.finish(id, func(it *Hatch) {
		it.State, it.Done, it.Warnings, it.Step = Ready, it.Total, validation.Warnings, "Hatched. Keep the pet or discard it."
	})
}

// frames returns a previously drawn row's frames in their order. It returns nil unless all of the row's frames are saved and readable, so
// a half saved row is drawn again.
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
		img, err := png.Decode(bytes.NewReader(data))
		if err != nil {
			return nil
		}
		frames = append(frames, pet.NRGBA(img))
	}
	return frames
}

// Keep keeps the hatched pet among the user's own pets under the title, the hatch's own when none is given, and removes the hatch's
// pictures, which the kept pet no longer needs.
func (h *Hatchery) Keep(id, title string) (Hatch, store.Installed, error) {
	h.turn.Lock()
	defer h.turn.Unlock()
	it, err := h.Get(id)
	if err != nil {
		return Hatch{}, store.Installed{}, err
	}
	if it.State != Ready {
		return Hatch{}, store.Installed{}, errors.New("The hatch has no pet ready to keep.")
	}
	sheet, err := h.Sheet(id)
	if err != nil {
		return Hatch{}, store.Installed{}, fmt.Errorf("The hatch sheet is missing: %v.", err)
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
		// The pet is kept in the store, so the hatch reads as kept even though its record was not saved
		it.State, it.Pet, it.Title, it.Step = Kept, installed.Name, title, ""
		kept = it
	}
	h.ended(kept, "kept")
	h.prune(id)
	return kept, installed, nil
}

// Discard discards the hatched pet, or a hatch waiting for a pick, stopped or failed, and removes its pictures. A hatch being drawn is
// cancelled.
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
		return Hatch{}, fmt.Errorf("The hatch record could not be saved: %v.", err)
	}
	// A hatch that failed told monitoring how it ended already
	if !failed {
		h.ended(it, "discarded")
	}
	h.prune(id)
	return it, nil
}

// Cancel stops a hatch being drawn in this process, or waiting, and removes its pictures.
func (h *Hatchery) Cancel(id string) (Hatch, error) {
	h.turn.Lock()
	defer h.turn.Unlock()
	it, err := h.Get(id)
	if err != nil {
		return Hatch{}, err
	}
	return h.cancel(it)
}

// cancel stops the hatch and waits up to stopTime for its work to return before it removes the pictures, so no picture the work was
// writing is left behind.
func (h *Hatchery) cancel(it Hatch) (Hatch, error) {
	if it.Ended() {
		return it, nil
	}
	id := it.ID
	h.mu.Lock()
	r, ours := h.runs[id]
	h.mu.Unlock()
	if !ours && (it.State == Drawing || it.State == Hatching) {
		return Hatch{}, errors.New("Another icebath is drawing this hatch. Stop it there.")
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
		return Hatch{}, fmt.Errorf("The hatch record could not be saved: %v.", err)
	}
	h.ended(it, "cancelled")
	h.prune(id)
	return it, nil
}

// prune removes an ended hatch's pictures. Its record stays for a day, for the windows that follow it.
func (h *Hatchery) prune(id string) {
	entries, _ := os.ReadDir(h.folder(id))
	for _, entry := range entries {
		if name := entry.Name(); name != record && name != running {
			os.Remove(filepath.Join(h.folder(id), name))
		}
	}
}

// Resume continues a hatch that stopped when its server ended, from the looks and rows it saved, or tries a failed hatch again.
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
			return h.change(id, func(it *Hatch) { it.State, it.Error, it.Step = Drawing, "", "Drawing the first looks." })
		}, h.looks)
	case it.State == Stopped, it.State == Failed:
		return h.run(cfg, id, func() (Hatch, error) {
			return h.change(id, func(it *Hatch) { it.State, it.Error, it.Step = Hatching, "", "Drawing the moves." })
		}, h.rows)
	}
	return Hatch{}, errors.New("Only a stopped or failed hatch can continue.")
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
