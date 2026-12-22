package icebath

import (
	"context"
	"image"
	"image/color"
	"image/png"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect/v2"

	petv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/pet/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/pet/v1/petv1connect"
	"github.com/nickheyer/icebath/v2/pkg/pet"
)

// hatchScript answers PetService.Follow with its turns in order, the last one for every later opening.
type hatchScript struct {
	petv1connect.UnimplementedPetServiceHandler
	mu     sync.Mutex
	turns  []func(stream petv1connect.PetServiceFollowServerStream) error
	opened int
}

func (s *hatchScript) Follow(_ context.Context, _ *petv1.HatchIdRequest, stream petv1connect.PetServiceFollowServerStream) error {
	s.mu.Lock()
	turn := s.turns[min(s.opened, len(s.turns)-1)]
	s.opened++
	s.mu.Unlock()
	return turn(stream)
}

// count returns how many streams were opened so far.
func (s *hatchScript) count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.opened
}

// hatchSends returns a turn that sends the hatches in order and then ends the stream with err.
func hatchSends(err error, hatches ...*petv1.Hatching) func(stream petv1connect.PetServiceFollowServerStream) error {
	return func(stream petv1connect.PetServiceFollowServerStream) error {
		for _, it := range hatches {
			if err := stream.Send(&petv1.HatchResponse{Hatch: it}); err != nil {
				return err
			}
		}
		return err
	}
}

// hatchClient returns a client served by script.
func hatchClient(t *testing.T, script *hatchScript) *Client {
	return scriptedClient(t, func(services *connect.Server) { petv1connect.RegisterPetServiceHandler(services, script) })
}

// TestFollowHatchOutlivesABrokenStream breaks the first stream after one update, sends that update again with later ones on the second,
// and expects every distinct update once, the second stream opened after the two seconds the pet protocol gives, and an end with no
// error once the hatch ended. A hatch the server does not know ends the follow at once, with no error, as gone.
func TestFollowHatchOutlivesABrokenStream(t *testing.T) {
	drawing := &petv1.Hatching{Id: "0123456789abcdef", State: "drawing"}
	picking := &petv1.Hatching{Id: "0123456789abcdef", State: "picking"}
	ended := &petv1.Hatching{Id: "0123456789abcdef", State: "kept", Ended: true}
	script := &hatchScript{turns: []func(petv1connect.PetServiceFollowServerStream) error{
		hatchSends(connect.NewError(connect.CodeUnavailable, "The server restarted."), drawing),
		hatchSends(nil, drawing, picking, ended),
	}}
	var seen []string
	var waits []time.Duration
	opts := promptly(newFollowed())
	opts.Wait = func(_ context.Context, pause time.Duration) bool {
		waits = append(waits, pause)
		return false
	}
	f := hatchClient(t, script).FollowHatch(t.Context(), &petv1.HatchIdRequest{Profile: "default", Id: drawing.GetId()},
		func(it *petv1.Hatching) { seen = append(seen, it.GetState()) }, opts)
	err := f.Wait()
	if err != nil || strings.Join(seen, " ") != "drawing picking kept" || script.count() != 2 {
		t.Errorf("FollowHatch = %v after %d streams, saw %v, want nil after 2 with drawing picking kept", err, script.count(), seen)
	}
	if !slices.Equal(waits, []time.Duration{HatchPause}) || f.Hatch().GetState() != "kept" || f.Gone() {
		t.Errorf("FollowHatch waited %v and holds %v (gone %t), want one wait of %s and the kept hatch", waits, f.Hatch(), f.Gone(),
			HatchPause)
	}
	gone := &hatchScript{turns: []func(petv1connect.PetServiceFollowServerStream) error{
		hatchSends(connect.NewError(connect.CodeNotFound, "No hatch found with that ID in this profile.")),
	}}
	g := hatchClient(t, gone).FollowHatch(t.Context(), &petv1.HatchIdRequest{Profile: "default", Id: drawing.GetId()},
		func(*petv1.Hatching) {}, promptly(newFollowed()))
	if err := g.Wait(); err != nil || gone.count() != 1 || !g.Gone() {
		t.Errorf("FollowHatch of an unknown hatch = %v after %d streams (gone %t), want nil after 1, gone", err, gone.count(), g.Gone())
	}
}

// petsInstalledAndHatchesFollowed installs a pet from a sprite sheet on this computer through a real embedded server, refuses what names
// no pet file before anything is sent, and follows a hatch the server does not know, which ends the follow at once.
func petsInstalledAndHatchesFollowed(t *testing.T, j *journey) {
	ctx := timed(t)
	c := clientOf(t, j.srv)

	told := newFollowed()
	f := c.FollowHatch(ctx, &petv1.HatchIdRequest{Id: "0123456789abcdef"}, func(it *petv1.Hatching) {
		t.Errorf("the follower of a hatch the server does not know handed %v", it)
	}, promptly(told))
	if err := f.Wait(); err != nil || !f.Gone() || f.Hatch() != nil {
		t.Errorf("the follow of a hatch the server does not know ended with %v (gone %t, hatch %v), want no error, gone", err, f.Gone(),
			f.Hatch())
	}
	if kinds := told.kinds(); !slices.Equal(kinds, []FollowKind{FollowEnded}) {
		t.Errorf("the follower of a hatch the server does not know told %v, want its end after one open", kinds)
	}

	folder := t.TempDir()
	sheet := image.NewNRGBA(image.Rect(0, 0, 2*pet.FrameW, pet.FrameH))
	for y := 20; y < 180; y++ {
		for x := 30; x < 150; x++ {
			sheet.Set(x, y, color.NRGBA{R: 200, G: 120, A: 255})
		}
	}
	file, err := os.Create(filepath.Join(folder, "sleepy-fox.png"))
	if err != nil {
		t.Fatal(err)
	}
	if err := png.Encode(file, sheet); err != nil {
		file.Close()
		t.Fatal(err)
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
	for _, text := range []string{"", folder, filepath.Join("missing", "fox.png")} {
		if answer, err := c.InstallPet(ctx, "", text, folder); err == nil || !strings.HasSuffix(err.Error(), ".") {
			t.Errorf("InstallPet(%q) = %v, %v, want a refusal in a sentence", text, answer, err)
		}
	}
	installed, err := c.InstallPet(ctx, "", "sleepy-fox.png", folder)
	if err != nil || installed.GetPet().GetName() == "" {
		t.Fatalf("InstallPet(sleepy-fox.png) = %v, %v, want the installed pet", installed, err)
	}
	listed, err := petv1connect.NewPetServiceClient(c.Conn()).List(ctx, &petv1.ListRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(listed.GetPets(), func(it *petv1.Pet) bool { return it.GetName() == installed.GetPet().GetName() }) {
		t.Errorf("PetService.List lists %v, want the pet InstallPet installed, %s", listed.GetPets(), installed.GetPet().GetName())
	}
}
