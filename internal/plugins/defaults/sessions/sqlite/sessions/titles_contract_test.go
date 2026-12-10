package sessions

import (
	"errors"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/sessions"
)

// The exact lookup of a title names the session that holds exactly that title, never its numbered continuation, while Titled takes the
// newest numbered one; a title nobody holds names nothing; and an automatic title for an id the store does not have is not found (upstream
// test_title_lineage_lookups, get_by_title against resolve_by_title, and test_missing_id_write_surfaces_report_failure)
func TestSessionsContractTitleHolderIsExact(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st, _ := openTestStore(t, t.TempDir())
	first := sessionIn(t, st, "default", "proj", false)
	third := sessionIn(t, st, "default", "proj #3", false)
	for title, want := range map[string]string{"proj": first, "proj #3": third, "nope": ""} {
		if got, err := st.TitleHolder(ctx, "default", title, ""); err != nil || got != want {
			t.Fatalf("TitleHolder(%q) = %q, %v, want %q", title, got, err, want)
		}
	}
	titledIs(t, st, "default", "proj", third)
	for _, source := range []string{sessions.TitleDerived, sessions.TitleLLM} {
		if _, err := st.SetTitle(ctx, "sessions-missing", "t", source); !errors.Is(err, sessions.ErrNotFound) {
			t.Fatalf("a %s title for an id the store does not have gave %v, want not found", source, err)
		}
	}
	if _, err := st.Get(ctx, "sessions-missing"); !errors.Is(err, sessions.ErrNotFound) {
		t.Fatalf("a title made the missing session: %v", err)
	}
}
