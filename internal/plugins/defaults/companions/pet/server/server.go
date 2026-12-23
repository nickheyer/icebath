package server

import (
	"context"
	"fmt"
	"image"
	"maps"
	"os"
	"strings"
	"sync"

	"connectrpc.com/connect/v2"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/hooks"
	"github.com/lotekrelay/icebath/v2/internal/monitoring"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/companions/pet/hatchery"
	petmonitoring "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/companions/pet/monitoring"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/companions/pet/store"
	"github.com/lotekrelay/icebath/v2/internal/server"
	petv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/pet/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/pet/v1/petv1connect"
	"github.com/lotekrelay/icebath/v2/pkg/pet"
)

type service struct {
	config  *config.Config
	store   *store.Store
	hatches *hatchery.Hatchery
	monitor *monitoring.Monitoring
	// mu guards layouts, the facts of each sheet keyed by sheet path and revision.
	mu      sync.Mutex
	layouts map[string]layout
	// changes carries the pet change signal to clients.
	changes *hooks.Changes
	// revsMu guards revs, the sheet each installed pet had when clients were last told about it.
	revsMu sync.Mutex
	revs   map[string]string
	// watchMu guards unwatch, watched and closed.
	watchMu sync.Mutex
	// unwatch stops the sheet watcher and watched is closed once it stopped, both nil until the service is mounted.
	unwatch, watched chan struct{}
	// closed is set by Close, so a mount that comes after it starts no watcher.
	closed bool
	// The answers of the requests that carried a request ID, one set per RPC, so a request sent again gets the first answer
	added     server.Receipts[*petv1.PetResponse]
	renamed   server.Receipts[*petv1.PetResponse]
	refetched server.Receipts[*petv1.RefetchResponse]
	hatched   server.Receipts[*petv1.HatchResponse]
	picked    server.Receipts[*petv1.HatchResponse]
	drawn     server.Receipts[*petv1.HatchResponse]
	kept      server.Receipts[*petv1.KeepResponse]
	resumed   server.Receipts[*petv1.HatchResponse]
}

// layout stores what a client learns of a sheet without its bytes: the rows, the frames of each, the grid, the row each state plays,
// the opaque box, and whether the looking poses and the neutral pose are there. read is false for a sheet that could not be decoded.
type layout struct {
	rows        []string
	frames      map[string]int32
	looks       bool
	cols, count int
	states      map[string]int32
	bounds      image.Rectangle
	front       bool
	read        bool
}

func Register(registry *server.Registry, cfg *config.Config, pets *store.Store, hatches *hatchery.Hatchery, mo *monitoring.Monitoring,
	changes *hooks.Changes) {
	s := &service{config: cfg, store: pets, hatches: hatches, monitor: mo, layouts: map[string]layout{}, changes: changes,
		revs: map[string]string{}}
	registry.Register(s)
}

// Close stops the sheet watcher and the hatches this process runs when the server shuts down.
func (s *service) Close() error {
	s.watchMu.Lock()
	s.closed = true
	unwatch, watched := s.unwatch, s.watched
	s.watchMu.Unlock()
	if unwatch != nil {
		close(unwatch)
		<-watched
	}
	return s.hatches.Close()
}

// installed records a pet installation metric with the given source label.
func (s *service) installed(source string) {
	if s.monitor != nil {
		s.monitor.Tell(monitoring.Event{Name: petmonitoring.Installed, Labels: map[string]string{"source": source}})
	}
}

// Mount serves the pet service to clients and starts noticing sprite sheets changed on disk, which reach clients as a pet change.
func (s *service) Mount(services *connect.Server) {
	petv1connect.RegisterPetServiceHandler(services, s)
	s.watch()
}

// watch starts the sheet watcher once, when clients can first hear pet changes, unless the server already closed or no change carrier
// exists. Every pet's sheet is recorded before the watcher starts, so the first change made after that is told.
func (s *service) watch() {
	if s.changes == nil {
		return
	}
	s.watchMu.Lock()
	defer s.watchMu.Unlock()
	if s.unwatch != nil || s.closed {
		return
	}
	s.revsMu.Lock()
	s.revs = s.revisions()
	s.revsMu.Unlock()
	s.unwatch, s.watched = make(chan struct{}), make(chan struct{})
	go s.watchSheets(s.unwatch, s.watched)
}

// pet converts an installed pet into its protobuf representation, caching the sheet's layout facts per revision.
func (s *service) pet(p store.Installed) *petv1.Pet {
	revision := store.Revision(p.Pet)
	key := p.Sheet + "\x00" + revision
	s.mu.Lock()
	known, ok := s.layouts[key]
	s.mu.Unlock()
	if !ok {
		known = layoutOf(p)
		s.mu.Lock()
		for other := range s.layouts {
			if strings.HasPrefix(other, p.Sheet+"\x00") {
				delete(s.layouts, other)
			}
		}
		s.layouts[key] = known
		s.mu.Unlock()
	}
	out := &petv1.Pet{Name: p.Name, Title: p.Title, Description: p.About, Hatched: p.Hatched(), Downloaded: p.Downloaded, From: p.From,
		Entry: p.Entry, Revision: revision, Frames: maps.Clone(known.frames), Rows: known.rows, Looks: known.looks}
	if known.read {
		out.FrameWidth, out.FrameHeight, out.FrameMs = pet.FrameW, pet.FrameH, int32(pet.Frame.Milliseconds())
		out.Columns, out.SheetRows = int32(known.cols), int32(known.count)
		out.States, out.Bounds, out.Front = maps.Clone(known.states), rect(known.bounds), known.front
	}
	return out
}

// layoutOf decodes an installed pet's sheet and reads its layout facts, or returns facts with read unset when it cannot be decoded.
func layoutOf(p store.Installed) layout {
	known := layout{frames: map[string]int32{}, states: map[string]int32{}}
	data, err := readSheet(p)
	if err != nil {
		return known
	}
	sheet, err := pet.Decode(data)
	if err != nil {
		return known
	}
	known.rows, known.looks, known.bounds, known.read = sheet.Layout(), sheet.CanLook(), sheet.Bounds(), true
	known.cols, known.count = sheet.Size()
	known.front = len(sheet.Looks()) > pet.Directions
	for row, count := range sheet.Counts() {
		known.frames[row] = int32(count)
	}
	for _, state := range pet.States {
		row := pet.Row(state, known.count)
		if len(sheet.Frames(state)) == 0 {
			row = 0
		}
		known.states[string(state)] = int32(row)
	}
	return known
}

// rect converts an image rectangle into its protobuf representation.
func rect(r image.Rectangle) *petv1.Rect {
	return &petv1.Rect{X: int32(r.Min.X), Y: int32(r.Min.Y), Width: int32(r.Dx()), Height: int32(r.Dy())}
}

// List returns all installed pets and the pet folders that could not be loaded.
func (s *service) List(ctx context.Context, request *petv1.ListRequest) (*petv1.ListResponse, error) {
	if _, err := server.Profile(ctx, s.config, request.GetProfile()); err != nil {
		return nil, err
	}
	pets, broken, err := s.store.List()
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, fmt.Sprintf("Failed to list pets: %v.", err))
	}
	response := &petv1.ListResponse{Folder: s.store.Dir()}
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

// Install installs a pet from the index, a URL, or uploaded bytes of at most store.SheetMost.
func (s *service) Install(ctx context.Context, request *petv1.InstallRequest) (*petv1.PetResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	return s.added.Once(ctx, cfg.Profile(), request.GetRequestId(), func() (*petv1.PetResponse, error) {
		// The install goes on when its caller goes away, so the same request sent again reads the pet it installed.
		ctx := context.WithoutCancel(ctx)
		var installed store.Installed
		var err error
		source := "index"
		switch {
		case request.GetEntry() != "":
			installed, err = s.store.Install(ctx, cfg, request.GetEntry(), request.GetForce())
		case request.GetAddress() != "":
			source = "address"
			installed, err = s.store.Fetch(ctx, cfg, request.GetAddress())
		case len(request.GetData()) > store.SheetMost:
			return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Sprintf("The pet file is larger than the %d MB limit.",
				store.SheetMost>>20))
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
		s.changed(installed.Name)
		return &petv1.PetResponse{Pet: s.pet(installed)}, nil
	})
}

// Remove deletes an installed pet.
func (s *service) Remove(ctx context.Context, request *petv1.NameRequest) (*petv1.RemoveResponse, error) {
	if _, err := server.Profile(ctx, s.config, request.GetProfile()); err != nil {
		return nil, err
	}
	removed, err := s.store.Remove(request.GetName())
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, fmt.Sprintf("Failed to remove pet: %v.", err))
	}
	if removed {
		s.changed(request.GetName())
	}
	return &petv1.RemoveResponse{Removed: removed}, nil
}

// Rename updates an installed pet's title and its folder name when the title's slug is free.
func (s *service) Rename(ctx context.Context, request *petv1.RenameRequest) (*petv1.PetResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	return s.renamed.Once(ctx, cfg.Profile()+"\x00"+request.GetName(), request.GetRequestId(), func() (*petv1.PetResponse, error) {
		name, err := s.store.Rename(request.GetName(), request.GetTitle())
		if err != nil {
			return nil, connect.NewError(connect.CodeFailedPrecondition, said(err))
		}
		installed, err := s.store.Find(name)
		if err != nil {
			return nil, connect.NewError(connect.CodeInternal, said(err))
		}
		s.changed(request.GetName(), name)
		return &petv1.PetResponse{Pet: s.pet(installed)}, nil
	})
}

// Export packages an installed pet folder as a zip archive.
func (s *service) Export(ctx context.Context, request *petv1.NameRequest) (*petv1.ExportResponse, error) {
	if _, err := server.Profile(ctx, s.config, request.GetProfile()); err != nil {
		return nil, err
	}
	data, err := s.store.Export(request.GetName())
	if err != nil {
		return nil, connect.NewError(connect.CodeFailedPrecondition, said(err))
	}
	return &petv1.ExportResponse{File: request.GetName() + ".zip", Data: data}, nil
}

// Sheet returns the spritesheet of the named pet, omitting image bytes if the client already has the current revision.
func (s *service) Sheet(ctx context.Context, request *petv1.SheetRequest) (*petv1.SheetResponse, error) {
	if _, err := server.Profile(ctx, s.config, request.GetProfile()); err != nil {
		return nil, err
	}
	name := strings.TrimSpace(request.GetName())
	if name == "" {
		return nil, connect.NewError(connect.CodeInvalidArgument, "Name the installed pet whose sprite sheet to read.")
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

// Refetch re-downloads any previously downloaded pets missing from disk.
func (s *service) Refetch(ctx context.Context, request *petv1.RefetchRequest) (*petv1.RefetchResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	return s.refetched.Once(ctx, cfg.Profile(), request.GetRequestId(), func() (*petv1.RefetchResponse, error) {
		// The downloads go on when their caller goes away, so the same request sent again reads what they fetched.
		ctx := context.WithoutCancel(ctx)
		response := &petv1.RefetchResponse{}
		for name := range s.store.Missing() {
			if _, err := s.store.Refetch(ctx, cfg, name); err != nil {
				response.Failed = append(response.Failed, &petv1.Broken{Name: name, Why: said(err)})
				continue
			}
			response.Fetched = append(response.Fetched, name)
		}
		if len(response.Fetched) > 0 {
			s.changed(response.Fetched...)
		}
		return response, nil
	})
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
