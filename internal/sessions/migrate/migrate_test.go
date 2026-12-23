package migrate

import (
	"context"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/migrate"
	migrateconfig "github.com/lotekrelay/icebath/v2/internal/migrate/config"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/transport"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// importing is an in-memory test store that records imported transcripts and carrier shed requests.
type importing struct {
	sessions.Store
	read     map[string]*sessions.Imported
	imported []*sessionsv1.Transcript
	// shed records carrier shed requests as "<session> <before> <key>".
	shed []string
}

// Messages returns stored messages for id, numbered sequentially from 1.
func (s *importing) Messages(_ context.Context, id string, _ sessions.View) ([]*sessionsv1.Message, error) {
	n, err := strconv.Atoi(strings.TrimPrefix(id, "s"))
	if err != nil || n < 1 || n > len(s.imported) {
		return nil, sessions.ErrNotFound
	}
	var out []*sessionsv1.Message
	for i, m := range s.imported[n-1].GetMessages() {
		numbered := proto.Clone(m).(*sessionsv1.Message)
		numbered.Id = int64(i + 1)
		out = append(out, numbered)
	}
	return out, nil
}

// ShedCarriers records the shed request without modifying stored messages.
func (s *importing) ShedCarriers(_ context.Context, id string, before int64, key string, _ func([]byte) ([]byte, bool)) (int, error) {
	s.shed = append(s.shed, id+" "+strconv.FormatInt(before, 10)+" "+key)
	return 0, nil
}

// landShedWire is a test transport that treats "checkpoint" values under key "wire" as prunable checkpoints.
type landShedWire struct{}

func (landShedWire) Factories() map[provider.APIMode]provider.Factory { return nil }

func (landShedWire) Checkpointed(key string, carrier []byte) bool {
	return key == "wire" && string(carrier) == "checkpoint"
}

func (landShedWire) Shed(key string, _, carrier []byte) ([]byte, bool) {
	if key != "wire" || string(carrier) != "checkpoint" {
		return carrier, false
	}
	return nil, true
}

func (s *importing) Stores() map[string]sessions.Store { return map[string]sessions.Store{"sqlite": s} }

func (s *importing) Importers() []sessions.Importer {
	return []sessions.Importer{{Name: "agent-a", Title: "Agent A", Parse: func(path string) (*sessions.Imported, error) {
		given, ok := s.read[filepath.Base(path)]
		if !ok {
			return nil, os.ErrNotExist
		}
		read := *given
		read.Path = path
		return &read, nil
	}}}
}

func (s *importing) Bare(context.Context, *sessionsv1.Filter) ([]*sessionsv1.Session, bool, error) {
	return nil, false, nil
}

func (s *importing) Import(_ context.Context, _ string, transcripts []*sessionsv1.Transcript) (*sessionsv1.ImportResponse, error) {
	response := &sessionsv1.ImportResponse{}
	for _, transcript := range transcripts {
		s.imported = append(s.imported, transcript)
		response.Ids = append(response.Ids, "s"+strconv.Itoa(len(s.imported)))
	}
	return response, nil
}

// landing creates a lander backed by an empty store, default profile config, and agent-a test files.
func landing(t *testing.T, read map[string]*sessions.Imported) (landers, *importing, *config.Config, []string) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	t.Cleanup(func() { cfg.Close() })
	host := sessions.New(cfg, nil)
	migrateconfig.Register(cfg)
	store := &importing{read: read}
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
	files := filepath.Join(dir, "agent-a")
	if err := os.MkdirAll(files, 0o755); err != nil {
		t.Fatal(err)
	}
	var paths []string
	for _, name := range slices.Sorted(maps.Keys(read)) {
		path := filepath.Join(files, name)
		if err := os.WriteFile(path, []byte("{}\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		paths = append(paths, path)
	}
	return landers{sessions: host}, store, cfg, paths
}

// Verify that conversations failing import validation (e.g., out-of-range timestamps or oversized transcripts)
// are skipped and counted while valid ones are imported.
func TestLandLeavesOutWhatTheImportChecksRefuse(t *testing.T) {
	modified := time.Unix(1_700_000_000, 0)
	kept := &sessions.Imported{Importer: "agent-a", Modified: modified, Messages: []*sessionsv1.Message{
		{Role: sessionsv1.Role_ROLE_USER, Text: "Plan the trip"}, {Role: sessionsv1.Role_ROLE_ASSISTANT, Text: "Here is a plan"}}}
	future := &sessions.Imported{Importer: "agent-a", Modified: modified, Messages: []*sessionsv1.Message{
		{Role: sessionsv1.Role_ROLE_USER, Text: "From far ahead", Time: timestamppb.New(time.Unix(7_000_000_000, 0))}}}
	long := &sessions.Imported{Importer: "agent-a", Modified: modified}
	for range sessions.ImportMaxMessages + 1 {
		long.Messages = append(long.Messages, &sessionsv1.Message{Role: sessionsv1.Role_ROLE_USER, Text: "again"})
	}
	for _, tc := range []struct {
		name string
		read map[string]*sessions.Imported
		said string
	}{
		{"none refused", map[string]*sessions.Imported{"kept.jsonl": kept}, "Imported 1 session from Agent A."},
		{"one refused", map[string]*sessions.Imported{"kept.jsonl": kept, "future.jsonl": future},
			"Imported 1 session from Agent A. 1 session was skipped because it exceeds import limits or rules."},
		{"two refused", map[string]*sessions.Imported{"kept.jsonl": kept, "future.jsonl": future, "long.jsonl": long},
			"Imported 1 session from Agent A. 2 sessions were skipped because they exceed import limits or rules."},
	} {
		t.Run(tc.name, func(t *testing.T) {
			l, store, cfg, paths := landing(t, tc.read)
			landed, err := l.land(t.Context(), cfg, migrate.Thing{Value: migrate.Sessions{Importer: "agent-a", Paths: paths}}, migrate.Keep)
			if err != nil {
				t.Fatal(err)
			}
			if len(store.imported) != 1 || len(store.imported[0].GetMessages()) != 2 ||
				store.imported[0].GetMessages()[0].GetText() != "Plan the trip" {
				t.Fatalf("stored = %v, want only kept conversation", store.imported)
			}
			if !slices.Equal(landed.Parts, []string{"s1 2"}) || landed.Said != tc.said {
				t.Fatalf("landed = (%v, %q), want ([s1 2], %q)", landed.Parts, landed.Said, tc.said)
			}
		})
	}
}

// Verify that after storing a conversation, landing prunes shadowed provider compaction checkpoints
// below the newest live reply via transports, ignoring compacted replies and skipping when transports is nil.
func TestLandShedsTheCheckpointsANewerReplyShadows(t *testing.T) {
	reply := func(compacted bool) *sessionsv1.Message {
		return &sessionsv1.Message{Role: sessionsv1.Role_ROLE_ASSISTANT, Text: "Here is a plan", Compacted: compacted,
			Carriers: map[string][]byte{"wire": []byte("checkpoint")}}
	}
	read := map[string]*sessions.Imported{"kept.jsonl": {Importer: "agent-a", Modified: time.Unix(1_700_000_000, 0),
		Messages: []*sessionsv1.Message{{Role: sessionsv1.Role_ROLE_USER, Text: "Plan the trip"}, reply(false), reply(false), reply(true)}}}
	for _, tc := range []struct {
		name  string
		wires bool
		shed  []string
	}{
		{"with transports", true, []string{"s1 3 wire"}},
		{"without transports", false, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			l, store, cfg, paths := landing(t, read)
			if tc.wires {
				l.transports = &transport.Registry{}
				l.transports.Register(landShedWire{})
			}
			landed, err := l.land(t.Context(), cfg, migrate.Thing{Value: migrate.Sessions{Importer: "agent-a", Paths: paths}}, migrate.Keep)
			if err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(landed.Parts, []string{"s1 4"}) {
				t.Fatalf("landed.Parts = %v, want [s1 4]", landed.Parts)
			}
			if !slices.Equal(store.shed, tc.shed) {
				t.Fatalf("store.shed = %v, want %v", store.shed, tc.shed)
			}
		})
	}
}
