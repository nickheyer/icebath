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

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/migrate"
	migrateconfig "github.com/nickheyer/icebath/v2/internal/migrate/config"
	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/internal/transport"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// importing is a store that holds no session and keeps the transcripts each import hands it, and the registrant of the importer
// agent-a, which reads a file as the conversation the test gave its name
type importing struct {
	sessions.Store
	read     map[string]*sessions.Imported
	imported []*sessionsv1.Transcript
	// shed lists each shed of carriers asked for, as the session, the row below which it sheds and the carrier key
	shed []string
}

// Messages returns the messages of the transcript the import stored under the id, numbered from 1 in their order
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

// ShedCarriers keeps the shed asked for, and rewrites nothing
func (s *importing) ShedCarriers(_ context.Context, id string, before int64, key string, _ func([]byte) ([]byte, bool)) (int, error) {
	s.shed = append(s.shed, id+" "+strconv.FormatInt(before, 10)+" "+key)
	return 0, nil
}

// landShedWire is a transport registrant whose replies keep a checkpoint of the provider's own compaction under the carrier key wire, as a
// carrier that reads checkpoint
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

// landing returns the lander over a store that holds no session, the store, the settings of the profile default, and the paths of
// the session files of agent-a, one for each conversation the test gives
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

// A conversation the import checks refuse is left out and counted, and the rest of the import still comes: a time outside the trust
// window and more messages than one session may hold each leave their conversation out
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
		{"none refused", map[string]*sessions.Imported{"kept.jsonl": kept}, "Brought in 1 session of Agent A."},
		{"one refused", map[string]*sessions.Imported{"kept.jsonl": kept, "future.jsonl": future},
			"Brought in 1 session of Agent A. 1 session was left out, because it breaks a limit or rule of an import."},
		{"two refused", map[string]*sessions.Imported{"kept.jsonl": kept, "future.jsonl": future, "long.jsonl": long},
			"Brought in 1 session of Agent A. 2 sessions were left out, because they break a limit or rule of an import."},
	} {
		t.Run(tc.name, func(t *testing.T) {
			l, store, cfg, paths := landing(t, tc.read)
			landed, err := l.land(t.Context(), cfg, migrate.Thing{Value: migrate.Sessions{Importer: "agent-a", Paths: paths}}, migrate.Keep)
			if err != nil {
				t.Fatal(err)
			}
			if len(store.imported) != 1 || len(store.imported[0].GetMessages()) != 2 ||
				store.imported[0].GetMessages()[0].GetText() != "Plan the trip" {
				t.Fatalf("the import stored %v, want the kept conversation alone", store.imported)
			}
			if !slices.Equal(landed.Parts, []string{"s1 2"}) || landed.Said != tc.said {
				t.Fatalf("the import landed %v and said %q, want [s1 2] and %q", landed.Parts, landed.Said, tc.said)
			}
		})
	}
}

// Once a landing stored a conversation, it sheds there, through the transports it was handed, the checkpoints of a provider's own
// compaction that the live replies keep below the newest live reply that keeps one, and a reply kept out of the model context never
// counts as the newest. A lander handed no transports sheds nothing (upstream _portability.py _prune_shadowed_checkpoints)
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
				t.Fatalf("the import landed %v, want [s1 4]", landed.Parts)
			}
			if !slices.Equal(store.shed, tc.shed) {
				t.Fatalf("the landing shed %v, want %v", store.shed, tc.shed)
			}
		})
	}
}
