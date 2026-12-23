package server

import (
	"github.com/lotekrelay/icebath/v2/internal/hooks"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/companions/pet/store"
)

// changed raises a pet change naming the pets that moved, for every profile since installed pets are shared, and records their sheets
// as told so the sheet watcher does not raise the same change again.
func (s *service) changed(names ...string) {
	if s.changes == nil {
		return
	}
	s.told(names...)
	s.changes.Raise(hooks.Change{Topic: hooks.ChangedPet, IDs: names})
}

// told records the sheet each named pet has now as the one its clients know.
func (s *service) told(names ...string) {
	s.revsMu.Lock()
	defer s.revsMu.Unlock()
	for _, name := range names {
		if found, err := s.store.Find(name); err == nil {
			s.revs[name] = sheetOf(found)
		} else {
			delete(s.revs, name)
		}
	}
}

// sheetOf names the sheet an installed pet has: its file and revision.
func sheetOf(p store.Installed) string {
	return p.Sheet + "\x00" + store.Revision(p.Pet)
}
