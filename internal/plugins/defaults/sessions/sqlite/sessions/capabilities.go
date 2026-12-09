package sessions

import "github.com/nickheyer/icebath/v2/internal/sessions"

// Capabilities returns the facts the SQLite store declares about itself. It does not read a file, a setting or an open database, so
// it answers the same before the store opens a file, while a file is open and after LetGo.
func (s *store) Capabilities() sessions.Capabilities {
	return declared(s)
}

// declared returns the facts for a SQLite store with the earning methods that s has. Every process on the computer shares the
// database file, Search finds messages by whole words and by any part of a word, and committed writes survive LetGo, so those four
// facts hold from the start. The store is never remote. Each other fact turns true once the facet that keeps its promise declares the
// fact's earning method on *store in the facet's main file, and never before
func declared(s any) sessions.Capabilities {
	_, claims := s.(claiming)
	_, fences := s.(fencing)
	_, admissions := s.(admitting)
	_, receipts := s.(receipting)
	_, admin := s.(administering)
	return sessions.Capabilities{
		FullText:     true,
		Substring:    true,
		Claims:       claims,
		CrossProcess: true,
		Remote:       false,
		Reopen:       true,
		Fences:       fences,
		Admissions:   admissions,
		Receipts:     receipts,
		Admin:        admin,
	}
}

// Each interface below has one earning method, which one facet declares on *store with an empty body. Declaring the same method twice
// does not compile, so each fact has exactly one facet behind it
type (
	// claiming is a store that takes compression locks, turn leases and delegation claims inside one transaction (leases.go)
	claiming interface{ earnsClaims() }
	// fencing is a store with authority verbs that check the epoch, revision and generation inside their write transaction
	// (authority.go)
	fencing interface{ earnsFences() }
	// admitting is a store that keeps the admission ledger (admissions.go)
	admitting interface{ earnsAdmissions() }
	// receipting is a store that commits each composite change together with its retry receipt (persist.go)
	receipting interface{ earnsReceipts() }
	// administering is a store that answers the physical admin verbs on its file (doctor.go)
	administering interface{ earnsAdmin() }
)
