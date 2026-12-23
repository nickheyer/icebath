package sessions

import (
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/sessions"
)

// Test helpers implementing individual capability marker interfaces.
type (
	claimsOnly     struct{}
	fencesOnly     struct{}
	admissionsOnly struct{}
	receiptsOnly   struct{}
	adminOnly      struct{}
)

func (claimsOnly) earnsClaims()         {}
func (fencesOnly) earnsFences()         {}
func (admissionsOnly) earnsAdmissions() {}
func (receiptsOnly) earnsReceipts()     {}
func (adminOnly) earnsAdmin()           {}

// everyEarner combines all five facet capability interfaces.
type everyEarner struct {
	claimsOnly
	fencesOnly
	admissionsOnly
	receiptsOnly
	adminOnly
}

// Capabilities reports SQLite store defaults consistently without reading config or opening a database file.
func TestCapabilitiesTouchNoFile(t *testing.T) {
	t.Parallel()
	s := &store{}
	first := s.Capabilities()
	if !first.FullText || !first.Substring || !first.CrossProcess || !first.Reopen || first.Remote {
		t.Fatalf("Capabilities = %+v, want FullText, Substring, CrossProcess, Reopen, and !Remote", first)
	}
	if again := s.Capabilities(); again != first {
		t.Fatalf("Capabilities changed between calls: %+v vs %+v", first, again)
	}
}

// declared returns the base SQLite flags by default, enables each facet flag only when its marker method is implemented,
// and enables all non-Remote flags when every marker method is present.
func TestEachFactIsEarnedByItsOwnMethod(t *testing.T) {
	t.Parallel()
	base := sessions.Capabilities{FullText: true, Substring: true, CrossProcess: true, Reopen: true}
	if got := declared(struct{}{}); got != base {
		t.Fatalf("declared(empty) = %+v, want %+v", got, base)
	}
	cases := []struct {
		method string
		store  any
		want   sessions.Capabilities
	}{
		{"earnsClaims", claimsOnly{},
			sessions.Capabilities{FullText: true, Substring: true, Claims: true, CrossProcess: true, Reopen: true}},
		{"earnsFences", fencesOnly{},
			sessions.Capabilities{FullText: true, Substring: true, CrossProcess: true, Reopen: true, Fences: true}},
		{"earnsAdmissions", admissionsOnly{},
			sessions.Capabilities{FullText: true, Substring: true, CrossProcess: true, Reopen: true, Admissions: true}},
		{"earnsReceipts", receiptsOnly{},
			sessions.Capabilities{FullText: true, Substring: true, CrossProcess: true, Reopen: true, Receipts: true}},
		{"earnsAdmin", adminOnly{},
			sessions.Capabilities{FullText: true, Substring: true, CrossProcess: true, Reopen: true, Admin: true}},
	}
	for _, c := range cases {
		if got := declared(c.store); got != c.want {
			t.Errorf("declared(%s) = %+v, want %+v", c.method, got, c.want)
		}
	}
	every := sessions.Capabilities{FullText: true, Substring: true, Claims: true, CrossProcess: true, Reopen: true, Fences: true,
		Admissions: true, Receipts: true, Admin: true}
	if got := declared(everyEarner{}); got != every {
		t.Fatalf("declared(everyEarner) = %+v, want %+v", got, every)
	}
}
