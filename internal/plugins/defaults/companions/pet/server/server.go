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
	// layouts has each sheet's rows and frames, by its file and revision, so a list reads a sheet once.
	mu      sync.Mutex
	layouts map[string]layout
}

// layout is a sheet's rows in their order, each row's frames, and whether the sheet has looking poses.
type layout struct {
	rows   []string
	frames map[string]int32
	looks  bool
}

func Register(registry *server.Registry, cfg *config.Config, pets *store.Store, hatches *hatchery.Hatchery, mo *monitoring.Monitoring) {
	registry.Register(&service{config: cfg, store: pets, hatches: hatches, monitor: mo, layouts: map[string]layout{}})
}

// installed tells monitoring that a pet was installed from the source.
func (s *service) installed(source string) {
	if s.monitor != nil {
		s.monitor.Tell(monitoring.Event{Name: petmonitoring.Installed, Labels: map[string]string{"source": source}})
	}
}

func (s *service) Mount(services *connect.Server) {
	petv1connect.RegisterPetServiceHandler(services, s)
}

// pet returns the pet in the service's message, its sheet's rows read once per revision.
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

// List returns the installed pets, the profile's chosen pet and whether the profile shows it.
func (s *service) List(ctx context.Context, request *petv1.ListRequest) (*petv1.ListResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	pets, broken, err := s.store.List()
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, fmt.Sprintf("The pets could not be read: %v.", err))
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

// Index returns the pets in the profile's index, each marked when it is installed.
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
	for _, e := range entries {
		_, err := s.store.Find(e.Name)
		response.Entries = append(response.Entries, &petv1.Entry{Name: e.Name, Title: e.Title, Kind: e.Kind, By: e.By, Curated: e.Curated(),
			Installed: err == nil})
	}
	return response, nil
}

// Install installs a pet from the index, an address or a file, and shows it when asked.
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
		return nil, connect.NewError(connect.CodeInvalidArgument, "Give a pet name from the index, an address or a file to install.")
	}
	if err != nil {
		return nil, connect.NewError(connect.CodeFailedPrecondition, said(err))
	}
	s.installed(source)
	if request.GetChoose() {
		if err := choose(cfg, installed.Name); err != nil {
			return nil, err
		}
	}
	return &petv1.PetResponse{Pet: s.pet(installed)}, nil
}

// Choose shows the pet in the profile, installing it from the index first when no pet with the name is installed.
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
	return &petv1.PetResponse{Pet: s.pet(installed)}, nil
}

// choose makes the profile show the pet with the name.
func choose(cfg *config.Config, name string) error {
	if err := cfg.Change(petconfig.Chosen, name); err != nil {
		return err
	}
	return cfg.Change(petconfig.Enabled, true)
}

// Show shows or hides the profile's chosen pet.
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
	if !request.GetShown() {
		return &petv1.ShowResponse{}, nil
	}
	return &petv1.ShowResponse{Name: chosen.Name}, nil
}

// Remove removes an installed pet, and hides the pet in every profile that showed it.
func (s *service) Remove(ctx context.Context, request *petv1.NameRequest) (*petv1.RemoveResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	removed, err := s.store.Remove(request.GetName())
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, fmt.Sprintf("The pet could not be removed: %v.", err))
	}
	err = s.everyProfile(cfg, request.GetName(), func(each *config.Config) error {
		if err := each.Change(petconfig.Chosen, ""); err != nil {
			return err
		}
		return each.Change(petconfig.Enabled, false)
	})
	return &petv1.RemoveResponse{Removed: removed}, err
}

// Rename gives an installed pet a new title, and the name made from that title when no other pet has that name. Profiles that showed it
// follow the new name.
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
	return &petv1.PetResponse{Pet: s.pet(installed)}, nil
}

// everyProfile runs the change on every profile's settings that chose the pet with the name.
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

// Export returns an installed pet's folder as a zip.
func (s *service) Export(ctx context.Context, request *petv1.NameRequest) (*petv1.ExportResponse, error) {
	data, err := s.store.Export(request.GetName())
	if err != nil {
		return nil, connect.NewError(connect.CodeFailedPrecondition, said(err))
	}
	return &petv1.ExportResponse{File: request.GetName() + ".zip", Data: data}, nil
}

// Sheet returns the named pet's sheet, or the profile's chosen pet's sheet when no name is given. Its bytes are left out when the
// window already has that revision.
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
			return nil, connect.NewError(connect.CodeInternal, fmt.Sprintf("%s's sheet could not be read: %v.", found.Title, err))
		}
		response.Data = data
	}
	return response, nil
}

// Drawn saves how a window draws the pet, for the doctor and the status report.
func (s *service) Drawn(ctx context.Context, request *petv1.DrawnRequest) (*petv1.DrawnResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	err = s.store.Drew(cfg.Profile(), store.Drawing{Name: request.GetName(), Asked: request.GetAsked(), Drawn: request.GetDrawn(),
		Draws: request.GetDraws(), Terminal: request.GetTerminal()})
	return &petv1.DrawnResponse{}, err
}

// Refetch downloads again the downloaded pets with missing files.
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
	return response, nil
}

// readSheet returns an installed pet's sheet.
func readSheet(p store.Installed) ([]byte, error) {
	return os.ReadFile(p.Sheet)
}

// said returns an error as a sentence for the user, ending with a period.
func said(err error) string {
	text := strings.TrimSpace(err.Error())
	if text != "" && !strings.ContainsAny(text[len(text)-1:], ".!?") {
		text += "."
	}
	return text
}
