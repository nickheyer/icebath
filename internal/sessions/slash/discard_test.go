package slash

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect/v2"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/sessions/authority"
	"github.com/lotekrelay/icebath/v2/internal/slash"
	"github.com/lotekrelay/icebath/v2/pkg/jsonx"
)

type discardStore struct {
	sessions.Store
	unknown  []authority.Admission
	resolved []string
}

func (d *discardStore) Stores() map[string]sessions.Store {
	return map[string]sessions.Store{"sqlite": d}
}
func (d *discardStore) Tip(_ context.Context, id string) (string, error) {
	return id, nil
}
func (d *discardStore) Lineage(_ context.Context, id string) ([]string, error) {
	return []string{id}, nil
}
func (d *discardStore) Bindings() authority.Bindings { return nil }
func (d *discardStore) Epochs() authority.Epochs     { return discardEpochs{} }
func (d *discardStore) Ledger() authority.Admissions { return discardLedger{d: d} }

type discardEpochs struct{}

func (discardEpochs) CurrentEpoch(context.Context) (authority.Epoch, bool, error) {
	return 1, true, nil
}
func (discardEpochs) BeginEpoch(context.Context, string) (authority.Epoch, error) { return 1, nil }

type discardLedger struct {
	authority.Admissions
	d *discardStore
}

func (l discardLedger) ListUnknown(context.Context) ([]authority.Admission, error) {
	return slices.Clone(l.d.unknown), nil
}

func (l discardLedger) ResolveUnknown(_ context.Context, _ authority.Epoch, admission string, generation authority.Generation, _ string,
	_ *authority.CapturedResult) (authority.Admission, error) {
	l.d.resolved = append(l.d.resolved, admission)
	l.d.unknown = slices.DeleteFunc(l.d.unknown, func(a authority.Admission) bool { return a.ID == admission })
	return authority.Admission{ID: admission, Status: authority.AdmissionTerminal, Outcome: authority.OutcomeInterrupted,
		Generation: generation}, nil
}

func discardFixture(t *testing.T) (*config.Config, *sessions.Sessions, *discardStore) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	t.Cleanup(func() { cfg.Close() })
	payloadVal, err := jsonx.DecodeLoose([]byte(`{"text":"retry me"}`))
	if err != nil {
		t.Fatal(err)
	}
	store := &discardStore{unknown: []authority.Admission{{
		Seq:        1,
		ID:         "adm-1",
		Request:    "req-1",
		Principal:  authority.PrincipalLocal.With("proc"),
		Session:    "s1",
		Payload:    payloadVal.(*jsonx.Object),
		Intent:     authority.IntentQueue,
		Status:     authority.AdmissionUnknown,
		OwnerEpoch: 1,
		Generation: 2,
		Created:    time.Unix(1_700_000_000, 0),
	}}}
	host := sessions.New(cfg, nil)
	host.Register(store)
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(cfg.ProfileDir("default"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	return cfg, host, store
}

func TestDiscardSlashCommandHonorsWriteGuard(t *testing.T) {
	ctx := t.Context()

	t.Run("refusing guard blocks discard", func(t *testing.T) {
		cfg, host, store := discardFixture(t)
		refused := connect.NewError(connect.CodeFailedPrecondition, "session held by another window")
		host.Guarding(func(_ context.Context, id string) error {
			if id == "s1" {
				return refused
			}
			return nil
		})
		cmd := commands{config: cfg, sessions: host}
		out, err := cmd.discard(ctx, &slash.Call{SessionID: "s1", Config: cfg})
		if !errors.Is(err, refused) || out != "" {
			t.Fatalf("/discard under refusing guard = (%q, %v), want (%q, %v)", out, err, "", refused)
		}
		if len(store.resolved) != 0 || len(store.unknown) != 1 {
			t.Fatalf("refused /discard mutated store: resolved=%v unknown=%d", store.resolved, len(store.unknown))
		}
	})

	t.Run("no guard discards lost turns", func(t *testing.T) {
		cfg, host, store := discardFixture(t)
		cmd := commands{config: cfg, sessions: host}
		out, err := cmd.discard(ctx, &slash.Call{SessionID: "s1", Config: cfg})
		if err != nil {
			t.Fatalf("/discard without guard failed: %v", err)
		}
		if !strings.Contains(out, "Discarded adm-1") || !slices.Equal(store.resolved, []string{"adm-1"}) || len(store.unknown) != 0 {
			t.Fatalf("/discard result = %q resolved=%v remaining=%d", out, store.resolved, len(store.unknown))
		}
	})
}
