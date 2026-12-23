package server

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"connectrpc.com/connect/v2"
	"google.golang.org/protobuf/proto"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/generation"
	"github.com/lotekrelay/icebath/v2/internal/hooks"
	petconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/companions/pet/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/companions/pet/hatchery"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/companions/pet/store"
	petv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/pet/v1"
)

// painter is an image service that takes a reference image and draws nothing, so a hatch starts and then fails without a network.
type painter struct{}

func (painter) Services(*config.Config) []generation.Service {
	return []generation.Service{{Name: "painter", Title: "Painter", Ready: func(*config.Config) bool { return true },
		Images: &generation.Images{Section: "painter", Model: "painter.model",
			Takes: func(*config.Config) generation.ImageTakes { return generation.ImageTakes{References: 1} },
			Generate: func(context.Context, *generation.Job, generation.ImageRequest) generation.Result {
				return generation.Result{Error: "Painter draws nothing in a test.", Type: "provider_error"}
			},
		}}}
}

// Sections declares the setting painter keeps its model in, which every image service has.
func (painter) Sections(*config.Config) []config.Section {
	return []config.Section{{Key: "painter", Title: "Painter", About: "Settings of the service the tests hatch with",
		Settings: []config.Setting{{Key: "painter.model", Title: "Model", About: "Model painter draws with.", Default: ""}}}}
}

// painted returns a pet service over a settings folder of its own whose hatches draw with painter.
func painted(t *testing.T) *service {
	t.Helper()
	dir := t.TempDir()
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	services := generation.New(cfg)
	services.Register(painter{})
	cfg.Register(painter{})
	petconfig.Register(cfg, services)
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	changes := hooks.NewChanges()
	pets := store.New(cfg)
	s := &service{config: cfg, store: pets, hatches: hatchery.New(pets, services, nil, changes, nil), layouts: map[string]layout{},
		changes: changes, revs: map[string]string{}}
	t.Cleanup(func() {
		s.Close()
		cfg.Close()
	})
	return s
}

// installedPets returns how many pets s has installed, failing the test when they cannot be listed.
func installedPets(t *testing.T, s *service) int {
	t.Helper()
	listed, _, err := s.store.List()
	if err != nil {
		t.Fatal(err)
	}
	return len(listed)
}

// TestInstallWithARequestIDInstallsOnce verifies that Install sent again with the same request ID answers the pet the first one installed
// without installing another copy, and that another request ID or none installs again.
func TestInstallWithARequestIDInstallsOnce(t *testing.T) {
	s, _ := served(t)
	install := func(id string) *petv1.PetResponse {
		t.Helper()
		installed, err := s.Install(t.Context(), &petv1.InstallRequest{Data: sheetOfTwo(t, 200), File: "fox.png", RequestId: id})
		if err != nil {
			t.Fatal(err)
		}
		return installed
	}
	first := install("install-a")
	if again := install("install-a"); !proto.Equal(again, first) || installedPets(t, s) != 1 {
		t.Fatalf("Install sent again with its request ID = %v with %d pets, want the first answer %v with one", again, installedPets(t, s),
			first)
	}
	for want, id := range []string{"install-b", ""} {
		if other := install(id); other.GetPet().GetName() == first.GetPet().GetName() || installedPets(t, s) != want+2 {
			t.Errorf("Install with request ID %q = pet %s with %d pets, want another copy", id, other.GetPet().GetName(), installedPets(t, s))
		}
	}
}

// TestRenameWithARequestIDRenamesOnce verifies that Rename sent again with the same request ID answers the pet the first one renamed,
// where renaming again would be refused because the old name is gone, and that another request ID or none renames again and is refused.
func TestRenameWithARequestIDRenamesOnce(t *testing.T) {
	s, _ := served(t)
	installed, err := s.Install(t.Context(), &petv1.InstallRequest{Data: sheetOfTwo(t, 200), File: "fox.png"})
	if err != nil {
		t.Fatal(err)
	}
	name := installed.GetPet().GetName()
	rename := func(id string) (*petv1.PetResponse, error) {
		return s.Rename(t.Context(), &petv1.RenameRequest{Name: name, Title: "Swift Fox", RequestId: id})
	}
	first, err := rename("rename-a")
	if err != nil || first.GetPet().GetName() == name {
		t.Fatalf("renaming %s = %v, %v, want it under a new name", name, first, err)
	}
	if again, err := rename("rename-a"); err != nil || !proto.Equal(again, first) {
		t.Errorf("Rename sent again with its request ID = %v, %v, want the first answer %v", again, err, first)
	}
	for _, id := range []string{"rename-b", ""} {
		if _, err := rename(id); connect.CodeOf(err) != connect.CodeFailedPrecondition {
			t.Errorf("Rename with request ID %q = %v, want it done again and refused with FailedPrecondition", id, err)
		}
	}
}

// TestRefetchWithARequestIDAnswersOnce verifies that Refetch sent again with the same request ID answers what the first one tried, after
// the pet it tried is no longer missing, and that another request ID or none tries again and finds nothing missing.
func TestRefetchWithARequestIDAnswersOnce(t *testing.T) {
	s, _ := served(t)
	if err := os.MkdirAll(s.store.Dir(), 0o700); err != nil {
		t.Fatal(err)
	}
	// A pet downloaded from a loopback address, which no download may reach, is missing from disk.
	record := filepath.Join(s.store.Dir(), store.Record)
	missing := `{"pets":{"gone-fox":{"from":"http://127.0.0.1/fox.png","at":"2026-01-01T00:00:00Z"}}}`
	if err := os.WriteFile(record, []byte(missing), 0o600); err != nil {
		t.Fatal(err)
	}
	refetch := func(id string) *petv1.RefetchResponse {
		t.Helper()
		refetched, err := s.Refetch(t.Context(), &petv1.RefetchRequest{RequestId: id})
		if err != nil {
			t.Fatal(err)
		}
		return refetched
	}
	first := refetch("refetch-a")
	if len(first.GetFailed()) != 1 || first.GetFailed()[0].GetName() != "gone-fox" {
		t.Fatalf("Refetch = %v, want gone-fox tried and failed", first)
	}
	if err := os.Remove(record); err != nil {
		t.Fatal(err)
	}
	if again := refetch("refetch-a"); !proto.Equal(again, first) {
		t.Errorf("Refetch sent again with its request ID = %v, want the first answer %v", again, first)
	}
	for _, id := range []string{"refetch-b", ""} {
		if other := refetch(id); len(other.GetFailed()) != 0 || len(other.GetFetched()) != 0 {
			t.Errorf("Refetch with request ID %q = %v, want it done again with nothing missing", id, other)
		}
	}
}

// TestHatchWithARequestIDStartsOne verifies that Hatch sent again with the same request ID answers the hatch the first one started
// without starting another, and that another request ID or none starts again, a new hatch or a refusal while the first still draws.
func TestHatchWithARequestIDStartsOne(t *testing.T) {
	s := painted(t)
	hatch := func(id string) (*petv1.HatchResponse, error) {
		return s.Hatch(t.Context(), &petv1.HatchRequest{Concept: "a sleepy fox in a scarf", RequestId: id})
	}
	first, err := hatch("hatch-a")
	if err != nil {
		t.Fatal(err)
	}
	if again, err := hatch("hatch-a"); err != nil || !proto.Equal(again, first) || len(s.hatches.List("default")) != 1 {
		t.Errorf("Hatch sent again with its request ID = %v, %v with %d hatches, want the first answer %v with one", again, err,
			len(s.hatches.List("default")), first)
	}
	for _, id := range []string{"hatch-b", ""} {
		if other, err := hatch(id); err == nil && other.GetHatch().GetId() == first.GetHatch().GetId() {
			t.Errorf("Hatch with request ID %q answered the first hatch %s, want it started again", id, first.GetHatch().GetId())
		}
	}
}

// TestHatchStepsWithARequestIDActOnce verifies that Pick, Another, Resume and Keep sent again with the same request ID answer as the first
// one did without acting again, and that another request ID or none acts again, refused because the hatch moved on or answered anew.
func TestHatchStepsWithARequestIDActOnce(t *testing.T) {
	for _, c := range []struct {
		what, state string
		act         func(s *service, id, request string) (*petv1.HatchResponse, error)
	}{
		{"pick", hatchery.Picking, func(s *service, id, request string) (*petv1.HatchResponse, error) {
			return s.Pick(t.Context(), &petv1.PickRequest{Id: id, Look: 0, RequestId: request})
		}},
		{"another", hatchery.Picking, func(s *service, id, request string) (*petv1.HatchResponse, error) {
			return s.Another(t.Context(), &petv1.HatchRunRequest{Id: id, RequestId: request})
		}},
		{"resume", hatchery.Stopped, func(s *service, id, request string) (*petv1.HatchResponse, error) {
			return s.Resume(t.Context(), &petv1.HatchRunRequest{Id: id, RequestId: request})
		}},
		{"keep", hatchery.Ready, func(s *service, id, request string) (*petv1.HatchResponse, error) {
			kept, err := s.Keep(t.Context(), &petv1.KeepRequest{Id: id, RequestId: request})
			return &petv1.HatchResponse{Hatch: kept.GetHatch()}, err
		}},
	} {
		s := painted(t)
		const id = "0123456789abcdef"
		look(t, s, id, c.state)
		if err := os.WriteFile(filepath.Join(s.store.Hatching(), id, "sheet.webp"), sheetOfTwo(t, 200), 0o600); err != nil {
			t.Fatal(err)
		}
		first, err := c.act(s, id, c.what+"-a")
		if err != nil {
			t.Fatalf("the %s of a hatch %s = %v", c.what, c.state, err)
		}
		if again, err := c.act(s, id, c.what+"-a"); err != nil || !proto.Equal(again, first) {
			t.Errorf("the %s sent again with its request ID = %v, %v, want the first answer %v", c.what, again, err, first)
		}
		for _, request := range []string{c.what + "-b", ""} {
			if other, err := c.act(s, id, request); err == nil && proto.Equal(other, first) {
				t.Errorf("the %s with request ID %q answered the first answer %v, want it done again", c.what, request, first)
			}
		}
	}
}
