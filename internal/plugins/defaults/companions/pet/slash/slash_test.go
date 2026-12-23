package slash

import (
	"bytes"
	"encoding/json"
	"image"
	"image/color"
	"image/png"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/generation"
	"github.com/lotekrelay/icebath/v2/internal/hooks"
	petconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/companions/pet/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/companions/pet/hatchery"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/companions/pet/store"
	"github.com/lotekrelay/icebath/v2/internal/slash"
	"github.com/lotekrelay/icebath/v2/pkg/pet"
)

// heard collects the change signals raised while a test runs.
type heard struct {
	mu      sync.Mutex
	changes []hooks.Change
}

// topics returns the topic and IDs of every change heard so far.
func (h *heard) topics() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	var out []string
	for _, change := range h.changes {
		out = append(out, change.Topic+":"+strings.Join(change.IDs, ","))
	}
	return out
}

// petCommands returns the commands over a settings folder of their own, the folder of the calling session, and the changes heard.
func petCommands(t *testing.T) (commands, *config.Config, string, *heard) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	services := generation.New(cfg)
	petconfig.Register(cfg, services)
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	changes := hooks.NewChanges()
	told := &heard{}
	stop := changes.Listen(func(change hooks.Change) {
		told.mu.Lock()
		told.changes = append(told.changes, change)
		told.mu.Unlock()
	})
	pets := store.New(cfg)
	hatches := hatchery.New(pets, services, nil, changes, nil)
	t.Cleanup(func() {
		hatches.Close()
		stop()
		cfg.Close()
	})
	cwd := filepath.Join(dir, "work")
	if err := os.MkdirAll(cwd, 0o700); err != nil {
		t.Fatal(err)
	}
	return commands{store: pets, hatches: hatches, changes: changes}, cfg, cwd, told
}

// sheetPNG returns a PNG sprite sheet of two cells with an opaque idle frame in the first.
func sheetPNG(t *testing.T) []byte {
	t.Helper()
	img := image.NewNRGBA(image.Rect(0, 0, 2*pet.FrameW, pet.FrameH))
	for y := 20; y < 180; y++ {
		for x := 30; x < 150; x++ {
			img.Set(x, y, color.NRGBA{R: 200, G: 120, A: 255})
		}
	}
	var encoded bytes.Buffer
	if err := png.Encode(&encoded, img); err != nil {
		t.Fatal(err)
	}
	return encoded.Bytes()
}

// hatched writes the record of a hatch of the default profile in state, with files named in extra holding the given bytes.
func hatched(t *testing.T, pets *store.Store, it hatchery.Hatch, extra map[string][]byte) {
	t.Helper()
	it.Profile, it.Created, it.Updated = "default", time.Now(), time.Now()
	folder := filepath.Join(pets.Hatching(), it.ID)
	if err := os.MkdirAll(folder, 0o700); err != nil {
		t.Fatal(err)
	}
	data, err := json.Marshal(it)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(folder, "hatch.json"), data, 0o600); err != nil {
		t.Fatal(err)
	}
	for name, content := range extra {
		if err := os.WriteFile(filepath.Join(folder, name), content, 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

// run sends /<command> <argument> from a session working in cwd.
func run(t *testing.T, c commands, cfg *config.Config, cwd, command, argument string) (string, error) {
	t.Helper()
	call := &slash.Call{Argument: argument, Config: cfg, Cwd: cwd}
	if command == "hatch" {
		return c.hatch(t.Context(), call)
	}
	return c.pet(t.Context(), call)
}

// TestHatchVerbsActOnTheNewestHatch drives /hatch status, pick, keep and stop on a hatch waiting for a pick, and checks what each
// says, what it refuses, and that a hatch moving to another state is told to clients.
func TestHatchVerbsActOnTheNewestHatch(t *testing.T) {
	c, cfg, cwd, told := petCommands(t)
	if said, err := run(t, c, cfg, cwd, "hatch", "status"); err != nil || !strings.HasPrefix(said, "No pet is being hatched.") {
		t.Fatalf("/hatch status with no hatch = %q, %v", said, err)
	}
	picking := hatchery.Hatch{ID: "0123456789abcdef", Title: "Fox", Concept: "a fox", Style: "auto", Looks: 2, State: hatchery.Picking,
		Drawn: []int{0, 1}, Picked: -1, Images: 2}
	hatched(t, c.store, picking, nil)
	if said, err := run(t, c, cfg, cwd, "hatch", "status"); err != nil ||
		said != "Looks for Fox are ready. Pick one with /hatch pick <number>, or draw another with /hatch another. 2 pictures drawn." {
		t.Errorf("/hatch status while picking = %q, %v", said, err)
	}
	if _, err := run(t, c, cfg, cwd, "hatch", "pick 5"); err == nil || !strings.Contains(err.Error(), "1 or 2") {
		t.Errorf("/hatch pick 5 = %v, want the looks drawn named", err)
	}
	if _, err := run(t, c, cfg, cwd, "hatch", "keep"); err == nil {
		t.Error("/hatch keep while picking was not refused")
	}
	if said, err := run(t, c, cfg, cwd, "hatch", "pick"); err != nil || !strings.Contains(said, "/hatch usage:") {
		t.Errorf("/hatch pick with no number = %q, %v, want the usage", said, err)
	}
	if said, err := run(t, c, cfg, cwd, "hatch", "stop"); err != nil || said != "Discarded Fox and deleted its pictures." {
		t.Errorf("/hatch stop = %q, %v", said, err)
	}
	if got := told.topics(); len(got) != 1 || got[0] != hooks.ChangedHatches+":"+picking.ID {
		t.Errorf("changes told = %v, want the hatch's move alone", got)
	}
	if said, err := run(t, c, cfg, cwd, "hatch", "status"); err != nil || !strings.HasPrefix(said, "No pet is being hatched.") {
		t.Errorf("/hatch status after the stop = %q, %v", said, err)
	}
	if _, err := run(t, c, cfg, cwd, "hatch", "a sleepy fox in a scarf"); err == nil ||
		!strings.Contains(err.Error(), "takes a reference image") {
		t.Errorf("/hatch <description> with no image service = %v, want it refused for the missing service", err)
	}
	if _, err := run(t, c, cfg, cwd, "hatch", "resume"); err == nil {
		t.Error("/hatch resume with no stopped or failed hatch was not refused")
	}
}

// TestKeptPetsCanBeInspectedExportedAndRemoved keeps a hatched pet with /hatch keep and drives /pet info, export, rename, install
// and remove over it.
func TestKeptPetsCanBeInspectedExportedAndRemoved(t *testing.T) {
	c, cfg, cwd, told := petCommands(t)
	sheet := sheetPNG(t)
	hatched(t, c.store, hatchery.Hatch{ID: "fedcba9876543210", Title: "Fox", Concept: "a fox", Style: "auto", Looks: 1,
		State: hatchery.Ready, Drawn: []int{0}, Picked: 0, Images: 7}, map[string][]byte{"sheet.webp": sheet})
	if said, err := run(t, c, cfg, cwd, "hatch", "keep Foxy"); err != nil || said != "Kept Foxy as the pet foxy. /pet export foxy saves it as a zip." {
		t.Fatalf("/hatch keep Foxy = %q, %v", said, err)
	}
	if got := strings.Join(told.topics(), " "); !strings.Contains(got, hooks.ChangedHatches+":fedcba9876543210") ||
		!strings.Contains(got, hooks.ChangedPet+":foxy") {
		t.Errorf("changes told = %s, want the hatch's move and the new pet", got)
	}
	info, err := run(t, c, cfg, cwd, "pet", "info")
	if err != nil || !strings.Contains(info, "Sheet: 2 by 1 cells of 192x208 pixels, a frame every 160 ms.") ||
		!strings.Contains(info, "Opaque box: 120x160 pixels at 30, 20 of each cell.") || !strings.Contains(info, "Origin: hatched") {
		t.Errorf("/pet info = %q, %v", info, err)
	}
	if said, err := run(t, c, cfg, cwd, "pet", "export foxy saved/"); err != nil || !fileExists(filepath.Join(cwd, "saved", "foxy.zip")) {
		t.Errorf("/pet export foxy saved/ = %q, %v, want saved/foxy.zip in the session's folder", said, err)
	}
	if said, err := run(t, c, cfg, cwd, "pet", "export"); err != nil || !fileExists(filepath.Join(cwd, "foxy.zip")) {
		t.Errorf("/pet export = %q, %v, want foxy.zip in the session's folder", said, err)
	}
	if err := os.WriteFile(filepath.Join(cwd, "blue-fox.png"), sheet, 0o600); err != nil {
		t.Fatal(err)
	}
	if said, err := run(t, c, cfg, cwd, "pet", "install blue-fox.png"); err != nil || said != "Installed pet Blue Fox as blue-fox." {
		t.Errorf("/pet install blue-fox.png = %q, %v", said, err)
	}
	if _, err := run(t, c, cfg, cwd, "pet", "info"); err == nil {
		t.Error("/pet info with two pets and no name was not refused")
	}
	if said, err := run(t, c, cfg, cwd, "pet", "rename foxy Red Fox"); err != nil || said != "Renamed pet foxy to Red Fox, now named red-fox." {
		t.Errorf("/pet rename foxy Red Fox = %q, %v", said, err)
	}
	if said, err := run(t, c, cfg, cwd, "pet", "remove red-fox"); err != nil || said != "Removed pet red-fox." {
		t.Errorf("/pet remove red-fox = %q, %v", said, err)
	}
	if _, err := c.store.Find("red-fox"); err == nil {
		t.Error("red-fox is still installed after /pet remove")
	}
	for _, argument := range []string{"remove", "rename foxy", "frobnicate"} {
		if said, err := run(t, c, cfg, cwd, "pet", argument); err != nil || !strings.Contains(said, "/pet usage:") {
			t.Errorf("/pet %s = %q, %v, want the usage", argument, said, err)
		}
	}
}

// fileExists reports whether path names a regular file.
func fileExists(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.Mode().IsRegular()
}
