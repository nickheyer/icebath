package sessions

import (
	"errors"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/sessions"
)

// TitleHolder matches exact titles rather than numbered continuations (unlike Titled), and SetTitle returns ErrNotFound for missing ids
// without creating sessions.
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
			t.Fatalf("%s SetTitle on missing id = %v, want ErrNotFound", source, err)
		}
	}
	if _, err := st.Get(ctx, "sessions-missing"); !errors.Is(err, sessions.ErrNotFound) {
		t.Fatalf("missing session Get after SetTitle = %v", err)
	}
}
