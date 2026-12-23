package server

import (
	"bytes"
	"encoding/json"
	"image"
	"image/color"
	"image/png"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect/v2"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/generation"
	"github.com/lotekrelay/icebath/v2/internal/hooks"
	"github.com/lotekrelay/icebath/v2/internal/images/imagestest"
	petconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/companions/pet/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/companions/pet/hatchery"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/companions/pet/store"
	petv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/pet/v1"
	"github.com/lotekrelay/icebath/v2/pkg/pet"
)

// served returns a pet service over a settings folder of its own and a channel that receives every change it raises.
func served(t *testing.T) (*service, <-chan hooks.Change) {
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
	heard := make(chan hooks.Change, 64)
	stop := changes.Listen(func(change hooks.Change) {
		select {
		case heard <- change:
		default:
		}
	})
	pets := store.New(cfg)
	s := &service{config: cfg, store: pets, hatches: hatchery.New(pets, services, nil, changes, nil), layouts: map[string]layout{},
		changes: changes, revs: map[string]string{}}
	t.Cleanup(func() {
		s.Close()
		stop()
		cfg.Close()
	})
	return s, heard
}

// encoded returns img as PNG bytes.
func encoded(t *testing.T, img image.Image) []byte {
	t.Helper()
	var out bytes.Buffer
	if err := png.Encode(&out, img); err != nil {
		t.Fatal(err)
	}
	return out.Bytes()
}

// sheetOfTwo returns a sprite sheet of two cells with an opaque idle frame in the first, painted red.
func sheetOfTwo(t *testing.T, red uint8) []byte {
	t.Helper()
	img := image.NewNRGBA(image.Rect(0, 0, 2*pet.FrameW, pet.FrameH))
	for y := 20; y < 180; y++ {
		for x := 30; x < 150; x++ {
			img.Set(x, y, color.NRGBA{R: red, A: 255})
		}
	}
	return encoded(t, img)
}

// changeNaming waits up to wait for a pet change naming name.
func changeNaming(heard <-chan hooks.Change, name string, wait time.Duration) bool {
	timeout := time.After(wait)
	for {
		select {
		case change := <-heard:
			if change.Topic == hooks.ChangedPet && len(change.IDs) == 1 && change.IDs[0] == name {
				return true
			}
		case <-timeout:
			return false
		}
	}
}

// TestInstalledPetsCarryTheirLayout installs a sheet from bytes and checks the layout facts the pet carries, the change told, the
// refusal of a file past the limit, and the sheet read by name with and without the revision the client has.
func TestInstalledPetsCarryTheirLayout(t *testing.T) {
	s, heard := served(t)
	ctx := t.Context()
	if _, err := s.Install(ctx, &petv1.InstallRequest{Data: make([]byte, store.SheetMost+1), File: "big.zip"}); connect.CodeOf(err) !=
		connect.CodeInvalidArgument {
		t.Fatalf("Install of a file past the limit = %v, want InvalidArgument", err)
	}
	installed, err := s.Install(ctx, &petv1.InstallRequest{Data: sheetOfTwo(t, 200), File: "fox.png"})
	if err != nil {
		t.Fatal(err)
	}
	got := installed.GetPet()
	if got.GetName() != "fox" || got.GetFrameWidth() != pet.FrameW || got.GetFrameHeight() != pet.FrameH || got.GetColumns() != 2 ||
		got.GetSheetRows() != 1 || got.GetFrameMs() != int32(pet.Frame.Milliseconds()) || got.GetLooks() || got.GetFront() {
		t.Errorf("Install = %v, want fox with its grid, cell size and frame time", got)
	}
	if b := got.GetBounds(); b.GetX() != 30 || b.GetY() != 20 || b.GetWidth() != 120 || b.GetHeight() != 160 {
		t.Errorf("bounds = %v, want 120x160 at 30, 20", b)
	}
	if states := got.GetStates(); len(states) != len(pet.States) || states["idle"] != 0 || states["wave"] != 0 {
		t.Errorf("states = %v, want every state on the idle row of a one-row sheet", states)
	}
	if !changeNaming(heard, "fox", time.Second) {
		t.Error("installing fox told no pet change naming it")
	}
	if _, err := s.Sheet(ctx, &petv1.SheetRequest{}); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Errorf("Sheet with no name = %v, want InvalidArgument", err)
	}
	sheet, err := s.Sheet(ctx, &petv1.SheetRequest{Name: "fox"})
	if err != nil || len(sheet.GetData()) == 0 {
		t.Fatalf("Sheet(fox) = %d bytes, %v", len(sheet.GetData()), err)
	}
	if again, err := s.Sheet(ctx, &petv1.SheetRequest{Name: "fox", Known: sheet.GetPet().GetRevision()}); err != nil || len(again.GetData()) != 0 {
		t.Errorf("Sheet(fox) at the known revision = %d bytes, %v, want none", len(again.GetData()), err)
	}
}

// TestASheetChangedOnDiskIsTold starts the sheet watcher, replaces an installed pet's sheet by hand, and expects a pet change naming it.
func TestASheetChangedOnDiskIsTold(t *testing.T) {
	s, heard := served(t)
	installed, err := s.Install(t.Context(), &petv1.InstallRequest{Data: sheetOfTwo(t, 200), File: "fox.png"})
	if err != nil {
		t.Fatal(err)
	}
	changeNaming(heard, "fox", time.Second)
	found, err := s.store.Find(installed.GetPet().GetName())
	if err != nil {
		t.Fatal(err)
	}
	// A sheet written moments ago reads as changing until it settles, and the watcher starts from the settled revision.
	for settle := time.Now().Add(10 * time.Second); strings.HasSuffix(store.Revision(found.Pet), ":changing") && time.Now().Before(settle); {
		time.Sleep(100 * time.Millisecond)
	}
	s.watch()
	if err := os.WriteFile(found.Sheet, sheetOfTwo(t, 90), 0o644); err != nil {
		t.Fatal(err)
	}
	if !changeNaming(heard, "fox", 10*time.Second) {
		t.Error("a sheet replaced on disk told no pet change naming its pet")
	}
}

// look writes the record of a hatch waiting for a pick, with a valid first look and a second one whose header declares more pixels
// than pet.MaxPixels.
func look(t *testing.T, s *service, id, state string) {
	t.Helper()
	folder := filepath.Join(s.store.Hatching(), id)
	if err := os.MkdirAll(folder, 0o700); err != nil {
		t.Fatal(err)
	}
	data, err := json.Marshal(hatchery.Hatch{ID: id, Profile: "default", Title: "Fox", State: state, Drawn: []int{0, 1}, Picked: -1,
		Looks: 2, Created: time.Now(), Updated: time.Now()})
	if err != nil {
		t.Fatal(err)
	}
	drawn := image.NewNRGBA(image.Rect(0, 0, 10, 8))
	for y := 2; y < 5; y++ {
		for x := 3; x < 7; x++ {
			drawn.Set(x, y, color.NRGBA{G: 0xff, A: 0xff})
		}
	}
	for name, content := range map[string][]byte{"hatch.json": data, "look-0.png": encoded(t, drawn),
		"look-1.png": imagestest.PNGBomb(12000, 12000)} {
		if err := os.WriteFile(filepath.Join(folder, name), content, 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

// TestLooksComeWithTheirOpaquePart checks a candidate look whole with its opaque part, cropped to it, a look too large to read, a
// sheet not drawn yet, and the hatches listed with and without the ended ones.
func TestLooksComeWithTheirOpaquePart(t *testing.T) {
	s, _ := served(t)
	ctx := t.Context()
	const id, ended = "0123456789abcdef", "fedcba9876543210"
	look(t, s, id, hatchery.Picking)
	look(t, s, ended, hatchery.Kept)
	whole, err := s.Look(ctx, &petv1.LookRequest{Id: id, Look: 0})
	if err != nil {
		t.Fatal(err)
	}
	if o := whole.GetOpaque(); o.GetX() != 3 || o.GetY() != 2 || o.GetWidth() != 4 || o.GetHeight() != 3 || whole.GetWidth() != 10 ||
		whole.GetHeight() != 8 {
		t.Errorf("Look = %dx%d with opaque part %v, want 10x8 with 4x3 at 3, 2", whole.GetWidth(), whole.GetHeight(), o)
	}
	cropped, err := s.Look(ctx, &petv1.LookRequest{Id: id, Look: 0, Crop: true})
	if err != nil {
		t.Fatal(err)
	}
	size, err := png.DecodeConfig(bytes.NewReader(cropped.GetData()))
	if err != nil || size.Width != 4 || size.Height != 3 || cropped.GetWidth() != 4 || cropped.GetOpaque().GetWidth() != 4 {
		t.Errorf("Look cropped = %+v, %v, want a 4x3 PNG", size, err)
	}
	if _, err := s.Look(ctx, &petv1.LookRequest{Id: id, Look: 1}); connect.CodeOf(err) != connect.CodeDataLoss {
		t.Errorf("Look of a picture past the pixel bound = %v, want DataLoss", err)
	}
	if _, err := s.Look(ctx, &petv1.LookRequest{Id: id, Sheet: true}); connect.CodeOf(err) != connect.CodeNotFound {
		t.Errorf("Look of a sheet not drawn yet = %v, want NotFound", err)
	}
	all, err := s.Hatches(ctx, &petv1.HatchesRequest{})
	if err != nil || len(all.GetHatches()) != 2 {
		t.Fatalf("Hatches = %v, %v, want both", all, err)
	}
	active, err := s.Hatches(ctx, &petv1.HatchesRequest{Active: true})
	if err != nil || len(active.GetHatches()) != 1 || active.GetHatches()[0].GetId() != id || active.GetHatches()[0].GetEnded() {
		t.Errorf("Hatches active = %v, %v, want the one waiting for a pick", active, err)
	}
	if it := active.GetHatches()[0]; it.GetPhaseDone() != 2 || it.GetPhaseTotal() != 2 || it.GetSummary() == "" {
		t.Errorf("the hatch waiting for a pick = %v, want its phase at 2 of 2 and a summary", it)
	}
}
