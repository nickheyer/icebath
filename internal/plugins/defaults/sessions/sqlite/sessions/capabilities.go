package sessions

import "github.com/lotekrelay/icebath/v2/internal/sessions"

// Capabilities returns the declared capability flags for the SQLite store without touching disk or configuration,
// returning identical values before Open, while open, and after LetGo.
func (s *store) Capabilities() sessions.Capabilities {
	return declared(s)
}

// declared computes capabilities from static SQLite properties and facet marker interfaces implemented on s.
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

// Marker interfaces satisfied by individual facet files to declare runtime capabilities once implemented on *store.
type (
	// claiming marks stores implementing transactional locks and leases (leases.go).
	claiming interface{ earnsClaims() }
	// fencing marks stores implementing fenced runtime authority checks (authority.go).
	fencing interface{ earnsFences() }
	// admitting marks stores implementing the admission ledger (admissions.go).
	admitting interface{ earnsAdmissions() }
	// receipting marks stores committing composite changes with retry receipts (persist.go).
	receipting interface{ earnsReceipts() }
	// administering marks stores implementing database inspection and repair commands (doctor.go).
	administering interface{ earnsAdmin() }
)
