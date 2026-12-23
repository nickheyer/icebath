//go:build unix

package sessions

import (
	"io"
	"os"
	"testing"

	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/lotekrelay/icebath/v2/pkg/sqlitex"
)

func TestLetGoReopensAfterSafeOpenReadOfWAL(t *testing.T) {
	dir := t.TempDir()
	t.Cleanup(func() { sqlitex.ReleaseRegular(dir) })

	st, _ := openTestStore(t, dir)
	ctx := t.Context()
	created, err := st.Create(ctx,
		&sessionsv1.Session{Profile: "default", Source: "cli", Title: "WAL test"},
		&sessionsv1.Message{Role: sessionsv1.Role_ROLE_USER, Text: "write WAL"},
	)
	if err != nil {
		t.Fatal(err)
	}

	walPath := st.currentPath() + "-wal"
	if _, err := os.Stat(walPath); err != nil {
		t.Fatalf("expected WAL file at %s after write: %v", walPath, err)
	}
	r, _, err := sqlitex.OpenRegular(walPath)
	if err != nil {
		t.Fatalf("OpenRegular(%s): %v", walPath, err)
	}
	if _, err := io.ReadAll(r); err != nil {
		r.Close()
		t.Fatal(err)
	}
	if err := r.Close(); err != nil {
		t.Fatal(err)
	}

	if err := st.LetGo(); err != nil {
		t.Fatalf("LetGo after reading WAL: %v", err)
	}
	got, err := st.Get(ctx, created.GetId())
	if err != nil {
		t.Fatalf("Get after LetGo failed: %v", err)
	}
	if got.GetId() != created.GetId() || got.GetTitle() != "WAL test" {
		t.Fatalf("Get after LetGo = %v, want %s titled WAL test", got, created.GetId())
	}
}
