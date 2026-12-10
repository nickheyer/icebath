package sessions

import (
	"testing"

	"github.com/nickheyer/icebath/v2/internal/sessions"
)

// Each type below has exactly one earning method, declared the way a facet declares it on *store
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

// everyEarner has all five earning methods, like the store once every facet landed
type everyEarner struct {
	claimsOnly
	fencesOnly
	admissionsOnly
	receiptsOnly
	adminOnly
}

// A store with no settings, no path and no open database answers its facts without touching a file, because a store that tried to
// read its settings or open its database here would fail on the missing settings. It answers the same facts on every call: full-text
// and substring search, cross-process sharing and reopen durability, and never a remote store
func TestCapabilitiesTouchNoFile(t *testing.T) {
	t.Parallel()
	s := &store{}
	first := s.Capabilities()
	if !first.FullText || !first.Substring || !first.CrossProcess || !first.Reopen || first.Remote {
		t.Fatalf("the store declares %+v, and full text, substring, cross-process and reopen hold while remote does not", first)
	}
	if again := s.Capabilities(); again != first {
		t.Fatalf("the store declared %+v and then %+v", first, again)
	}
}

// A store with no earning method declares only the four facts every SQLite store has, each earning method turns exactly its own fact
// true, and a store with every earning method declares every fact except Remote
func TestEachFactIsEarnedByItsOwnMethod(t *testing.T) {
	t.Parallel()
	base := sessions.Capabilities{FullText: true, Substring: true, CrossProcess: true, Reopen: true}
	if got := declared(struct{}{}); got != base {
		t.Fatalf("a store with no earning method declares %+v, and the expected facts are %+v", got, base)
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
			t.Errorf("a store with only %s declares %+v, and the expected facts are %+v", c.method, got, c.want)
		}
	}
	every := sessions.Capabilities{FullText: true, Substring: true, Claims: true, CrossProcess: true, Reopen: true, Fences: true,
		Admissions: true, Receipts: true, Admin: true}
	if got := declared(everyEarner{}); got != every {
		t.Fatalf("a store with every earning method declares %+v, and the expected facts are %+v", got, every)
	}
}
