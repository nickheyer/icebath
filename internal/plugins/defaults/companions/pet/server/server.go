package server

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"

	"connectrpc.com/connect/v2"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/hooks"
	"github.com/nickheyer/icebath/v2/internal/monitoring"
	petconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/companions/pet/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/companions/pet/hatchery"
	petmonitoring "github.com/nickheyer/icebath/v2/internal/plugins/defaults/companions/pet/monitoring"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/companions/pet/store"
	"github.com/nickheyer/icebath/v2/internal/profile"
	"github.com/nickheyer/icebath/v2/internal/server"
	petv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/pet/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/pet/v1/petv1connect"
	"github.com/nickheyer/icebath/v2/pkg/pet"
)

type service struct {
	config  *config.Config
	store   *store.Store
	hatches *hatchery.Hatchery
	monitor *monitoring.Monitoring
	// layouts caches decoded sheet row layouts and frame counts keyed by sheet path and revision.
	mu      sync.Mutex
	layouts map[string]layout
	// changes carries the pet change signal to clients, and seen holds the pet each profile's clients were last told about.
	changes *hooks.Changes
	seenMu  sync.Mutex
	seen    map[string]string
	// followMu guards unfollow and closed.
	followMu sync.Mutex
	// unfollow stops the settings watcher that notices pet changes made outside the pet service, nil until the service is mounted.
	unfollow func()
	// closed is set by Close, so a mount that comes after it starts no watcher.
	closed bool
}

// layout stores a sheet's ordered rows, per-row frame counts, and whether it includes looking poses.
type layout struct {
	rows   []string
	frames map[string]int32
	looks  bool
}

func Register(registry *server.Registry, cfg *config.Config, pets *store.Store, hatches *hatchery.Hatchery, mo *monitoring.Monitoring,
	changes *hooks.Changes) {
	s := &service{config: cfg, store: pets, hatches: hatches, monitor: mo, layouts: map[string]layout{}, changes: changes,
		seen: map[string]string{}}
	registry.Register(s)
}

// Close stops the settings watcher when the server shuts down.
func (s *service) Close() error {
	s.followMu.Lock()
	defer s.followMu.Unlock()
	s.closed = true
	if s.unfollow != nil {
		s.unfollow()
	}
	return nil
}

// installed records a pet installation metric with the given source label.
func (s *service) installed(source string) {
	if s.monitor != nil {
		s.monitor.Tell(monitoring.Event{Name: petmonitoring.Installed, Labels: map[string]string{"source": source}})
	}
}

// Mount serves the pet service to clients and starts noticing pet settings edited anywhere else, which reach clients as a pet change too.
func (s *service) Mount(services *connect.Server) {
	petv1connect.RegisterPetServiceHandler(services, s)
	s.follow()
}

// follow starts the settings watcher once, when clients can first hear pet changes, unless the server already closed or no change carrier
// exists. Every profile's pet is recorded right after the watcher starts, so the first edit made after that is told as a change.
func (s *service) follow() {
	if s.changes == nil {
		return
	}
	s.followMu.Lock()
	defer s.followMu.Unlock()
	if s.unfollow != nil || s.closed {
		return
	}
	s.unfollow = s.config.Follow(s.noticed)
	s.noticed()
}

// pet converts an installed pet into its protobuf representation, caching decoded sheet metadata per revision.
func (s *service) pet(p store.Installed) *petv1.Pet {
	revision := store.Revision(p.Pet)
	key := p.Sheet + "\x00" + revision
	s.mu.Lock()
	known, ok := s.layouts[key]
	s.mu.Unlock()
	if !ok {
		known = layout{frames: map[string]int32{}}
		if data, err := readSheet(p); err == nil {
			if sheet, err := pet.Decode(data); err == nil {
				known.rows, known.looks = sheet.Layout(), sheet.CanLook()
				for row, count := range sheet.Counts() {
					known.frames[row] = int32(count)
				}
			}
		}
		s.mu.Lock()
		s.layouts[key] = known
		s.mu.Unlock()
	}
	return &petv1.Pet{Name: p.Name, Title: p.Title, Description: p.About, Hatched: p.Hatched(), Downloaded: p.Downloaded, From: p.From,
		Entry: p.Entry, Revision: revision, Frames: known.frames, Rows: known.rows, Looks: known.looks}
}

// List returns all installed pets, the active pet for the profile, and whether display is enabled.
func (s *service) List(ctx context.Context, request *petv1.ListRequest) (*petv1.ListResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	pets, broken, err := s.store.List()
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, fmt.Sprintf("Failed to list pets: %v.", err))
	}
	response := &petv1.ListResponse{Shown: cfg.GetBool(petconfig.Enabled), Folder: s.store.Dir()}
	if chosen, ok := s.store.Chosen(cfg); ok {
		response.Chosen = chosen.Name
	}
	for _, p := range pets {
		response.Pets = append(response.Pets, s.pet(p))
	}
	for _, b := range broken {
		response.Broken = append(response.Broken, &petv1.Broken{Name: b.Name, Why: b.Why})
	}
	return response, nil
}

// Index returns pets from the configured index with their installation status.
func (s *service) Index(ctx context.Context, request *petv1.IndexRequest) (*petv1.IndexResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	entries, err := s.store.Index(ctx, cfg, request.GetFresh())
	if err != nil {
		return nil, connect.NewError(connect.CodeUnavailable, err.Error())
	}
	response := &petv1.IndexResponse{Index: store.IndexOf(cfg)}
	query := strings.ToLower(strings.TrimSpace(request.GetQuery()))
	for _, e := range entries {
		if query != "" && !strings.Contains(strings.ToLower(e.Name), query) && !strings.Contains(strings.ToLower(e.Title), query) {
			continue
		}
		_, err := s.store.Find(e.Name)
		response.Entries = append(response.Entries, &petv1.Entry{Name: e.Name, Title: e.Title, Kind: e.Kind, By: e.By, Curated: e.Curated(),
			Installed: err == nil})
	}
	return response, nil
}

// Install installs a pet from the index, a URL, or uploaded bytes, and selects it if requested.
func (s *service) Install(ctx context.Context, request *petv1.InstallRequest) (*petv1.PetResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	var installed store.Installed
	source := "index"
	switch {
	case request.GetEntry() != "":
		installed, err = s.store.Install(ctx, cfg, request.GetEntry(), request.GetForce())
	case request.GetAddress() != "":
		source = "address"
		installed, err = s.store.Fetch(ctx, cfg, request.GetAddress())
	case len(request.GetData()) > 0:
		source = "file"
		installed, err = s.store.Take(request.GetData(), request.GetFile())
	default:
		return nil, connect.NewError(connect.CodeInvalidArgument, "Specify an index entry name, URL, or file to install.")
	}
	if err != nil {
		return nil, connect.NewError(connect.CodeFailedPrecondition, said(err))
	}
	s.installed(source)
	// A profile without a shown pet adopts the one it just installed.
	if request.GetChoose() || !cfg.GetBool(petconfig.Enabled) || strings.TrimSpace(cfg.GetString(petconfig.Chosen)) == "" {
		if err := choose(cfg, installed.Name); err != nil {
			return nil, err
		}
	}
	s.changed(cfg, installed.Name)
	return &petv1.PetResponse{Pet: s.pet(installed)}, nil
}

// Choose selects a pet for the profile, installing it from the index first if not already installed.
func (s *service) Choose(ctx context.Context, request *petv1.NameRequest) (*petv1.PetResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	name := strings.TrimSpace(request.GetName())
	installed, err := s.store.Find(name)
	if errors.Is(err, store.ErrNoPet) {
		if installed, err = s.store.Install(ctx, cfg, name, false); err == nil {
			s.installed("index")
		}
	}
	if err != nil {
		return nil, connect.NewError(connect.CodeFailedPrecondition, said(err))
	}
	if err := choose(cfg, installed.Name); err != nil {
		return nil, err
	}
	s.changed(cfg, installed.Name)
	return &petv1.PetResponse{Pet: s.pet(installed)}, nil
}

// choose sets the active pet and enables pet display for the profile.
func choose(cfg *config.Config, name string) error {
	if err := cfg.Change(petconfig.Chosen, name); err != nil {
		return err
	}
	return cfg.Change(petconfig.Enabled, true)
}

// Show enables or disables displaying the profile's selected pet.
func (s *service) Show(ctx context.Context, request *petv1.ShowRequest) (*petv1.ShowResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	chosen, ok := s.store.Chosen(cfg)
	if request.GetShown() && !ok {
		return nil, connect.NewError(connect.CodeFailedPrecondition, "No pet is installed yet. Pick a pet in /pets, or hatch your own with /hatch.")
	}
	if err := cfg.Change(petconfig.Enabled, request.GetShown()); err != nil {
		return nil, err
	}
	s.changed(cfg)
	if !request.GetShown() {
		return &petv1.ShowResponse{}, nil
	}
	return &petv1.ShowResponse{Name: chosen.Name}, nil
}

// Remove deletes an installed pet and clears it from any profile where it was selected.
func (s *service) Remove(ctx context.Context, request *petv1.NameRequest) (*petv1.RemoveResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	removed, err := s.store.Remove(request.GetName())
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, fmt.Sprintf("Failed to remove pet: %v.", err))
	}
	err = s.everyProfile(cfg, request.GetName(), func(each *config.Config) error {
		if err := each.Change(petconfig.Chosen, ""); err != nil {
			return err
		}
		return each.Change(petconfig.Enabled, false)
	})
	// The pet left every profile's list, so every profile's clients refetch.
	s.changed(nil, request.GetName())
	return &petv1.RemoveResponse{Removed: removed}, err
}

// Rename updates an installed pet's title and slug if available, updating profiles that select it.
func (s *service) Rename(ctx context.Context, request *petv1.RenameRequest) (*petv1.PetResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	name, err := s.store.Rename(request.GetName(), request.GetTitle())
	if err != nil {
		return nil, connect.NewError(connect.CodeFailedPrecondition, said(err))
	}
	if name != request.GetName() {
		if err := s.everyProfile(cfg, request.GetName(), func(each *config.Config) error { return each.Change(petconfig.Chosen, name) }); err != nil {
			return nil, err
		}
	}
	installed, err := s.store.Find(name)
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, said(err))
	}
	s.changed(nil, request.GetName(), name)
	return &petv1.PetResponse{Pet: s.pet(installed)}, nil
}

// everyProfile applies change to each profile configured with the given pet name.
func (s *service) everyProfile(cfg *config.Config, name string, change func(each *config.Config) error) error {
	names, err := profile.Names(cfg)
	if err != nil {
		return err
	}
	var errs []error
	for _, each := range names {
		settings := cfg.In(each)
		if strings.TrimSpace(settings.GetString(petconfig.Chosen)) == name {
			errs = append(errs, change(settings))
		}
	}
	return errors.Join(errs...)
}

// Export packages an installed pet directory as a zip archive.
func (s *service) Export(ctx context.Context, request *petv1.NameRequest) (*petv1.ExportResponse, error) {
	data, err := s.store.Export(request.GetName())
	if err != nil {
		return nil, connect.NewError(connect.CodeFailedPrecondition, said(err))
	}
	return &petv1.ExportResponse{File: request.GetName() + ".zip", Data: data}, nil
}

// Sheet returns the spritesheet for the named or active pet, omitting image bytes if the client already has the current revision.
func (s *service) Sheet(ctx context.Context, request *petv1.SheetRequest) (*petv1.SheetResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	name := request.GetName()
	if name == "" {
		chosen, ok := s.store.Chosen(cfg)
		if !ok {
			return nil, connect.NewError(connect.CodeNotFound, "No pet is installed.")
		}
		name = chosen.Name
	}
	found, err := s.store.Find(name)
	if err != nil {
		return nil, connect.NewError(connect.CodeNotFound, said(err))
	}
	response := &petv1.SheetResponse{Pet: s.pet(found)}
	if response.GetPet().GetRevision() != request.GetKnown() {
		data, err := readSheet(found)
		if err != nil {
			return nil, connect.NewError(connect.CodeInternal, fmt.Sprintf("Failed to read spritesheet for %s: %v.", found.Title, err))
		}
		response.Data = data
	}
	return response, nil
}

// Drawn records how the client rendered the pet for diagnostics and status reporting.
func (s *service) Drawn(ctx context.Context, request *petv1.DrawnRequest) (*petv1.DrawnResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	err = s.store.Drew(cfg.Profile(), store.Drawing{Name: request.GetName(), Asked: request.GetAsked(), Drawn: request.GetDrawn(),
		Draws: request.GetDraws(), Terminal: request.GetTerminal()})
	return &petv1.DrawnResponse{}, err
}

// Refetch re-downloads any previously downloaded pets missing from disk.
func (s *service) Refetch(ctx context.Context, request *petv1.RefetchRequest) (*petv1.RefetchResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	response := &petv1.RefetchResponse{}
	for name := range s.store.Missing() {
		if _, err := s.store.Refetch(ctx, cfg, name); err != nil {
			response.Failed = append(response.Failed, &petv1.Broken{Name: name, Why: said(err)})
			continue
		}
		response.Fetched = append(response.Fetched, name)
	}
	if len(response.Fetched) > 0 {
		s.changed(nil, response.Fetched...)
	}
	return response, nil
}

// readSheet reads an installed pet's spritesheet file.
func readSheet(p store.Installed) ([]byte, error) {
	return os.ReadFile(p.Sheet)
}

// said formats an error message as a sentence ending with punctuation.
func said(err error) string {
	text := strings.TrimSpace(err.Error())
	if text != "" && !strings.ContainsAny(text[len(text)-1:], ".!?") {
		text += "."
	}
	return text
}
