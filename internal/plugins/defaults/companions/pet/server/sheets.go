package server

import (
	"maps"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/hooks"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/companions/pet/store"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
)

// sheetPoll is how often the sheets are read again while file notifications cannot be trusted or a sheet is still being written.
const sheetPoll = 2 * time.Second

// revisions returns the sheet of every installed pet by name.
func (s *service) revisions() map[string]string {
	pets, _, err := s.store.List()
	if err != nil {
		return map[string]string{}
	}
	out := make(map[string]string, len(pets))
	for _, p := range pets {
		out[p.Name] = sheetOf(p)
	}
	return out
}

// watchSheets raises a pet change naming every installed pet whose sprite sheet moved on disk, appeared or went, such as a sheet
// replaced by hand or downloaded again by a repair, until stop closes, and closes done once it stopped. It watches both pet folders and
// every sheet, and reads them again every sheetPoll while the watch cannot be trusted or a sheet is still settling.
func (s *service) watchSheets(stop <-chan struct{}, done chan<- struct{}) {
	defer close(done)
	var files *fsx.Watch
	var watched []string
	defer func() {
		if files != nil {
			files.Close()
		}
	}()
	for {
		s.revsMu.Lock()
		known := maps.Clone(s.revs)
		s.revsMu.Unlock()
		paths := []string{filepath.Join(s.store.Dir(), store.Mine), filepath.Join(s.store.Dir(), store.Downloaded)}
		settling := false
		for _, sheet := range known {
			path, revision, _ := strings.Cut(sheet, "\x00")
			paths = append(paths, path)
			settling = settling || strings.HasSuffix(revision, ":changing")
		}
		slices.Sort(paths)
		if !slices.Equal(paths, watched) {
			if files != nil {
				files.Close()
			}
			files, watched = fsx.NewWatch(paths...), paths
		}
		var timer *time.Timer
		var poll <-chan time.Time
		if settling || !files.Trusted() {
			timer = time.NewTimer(sheetPoll)
			poll = timer.C
		}
		select {
		case <-stop:
		case <-files.Changed():
		case <-poll:
		}
		if timer != nil {
			timer.Stop()
		}
		select {
		case <-stop:
			return
		default:
		}
		now := s.revisions()
		s.revsMu.Lock()
		var moved []string
		for name, sheet := range now {
			if s.revs[name] != sheet {
				moved = append(moved, name)
			}
		}
		for name := range s.revs {
			if _, ok := now[name]; !ok {
				moved = append(moved, name)
			}
		}
		s.revs = now
		s.revsMu.Unlock()
		if len(moved) > 0 {
			slices.Sort(moved)
			s.changes.Raise(hooks.Change{Topic: hooks.ChangedPet, IDs: moved})
		}
	}
}
