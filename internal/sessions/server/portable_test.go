package server

import (
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connectinprocess"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/lotekrelay/icebath/v2/internal/provider"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/sessions/export"
	"github.com/lotekrelay/icebath/v2/internal/transport"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1/sessionsv1connect"
)

// importShedWire is a test transport that treats "checkpoint" entries under carrier key "wire" as prunable checkpoints.
type importShedWire struct{}

func (importShedWire) Factories() map[provider.APIMode]provider.Factory { return nil }

func (importShedWire) Checkpointed(key string, carrier []byte) bool {
	return key == "wire" && slices.Contains(importShedTypes(carrier), "checkpoint")
}

func (importShedWire) Shed(key string, _, carrier []byte) ([]byte, bool) {
	types := importShedTypes(carrier)
	kept := slices.DeleteFunc(slices.Clone(types), func(kind string) bool { return kind == "checkpoint" })
	if key != "wire" || len(kept) == len(types) {
		return carrier, false
	}
	if len(kept) == 0 {
		return nil, true
	}
	data, err := json.Marshal(kept)
	if err != nil {
		return carrier, false
	}
	return data, true
}

// importShedTypes decodes a JSON string slice from carrier, returning nil if invalid.
func importShedTypes(carrier []byte) []string {
	var types []string
	if json.Unmarshal(carrier, &types) != nil {
		return nil
	}
	return types
}

// importShedTranscript builds a session with three active assistant replies and one compacted reply,
// each containing both a prunable "wire" carrier and an unrelated "other" carrier.
func importShedTranscript(t *testing.T, id string) *sessionsv1.Transcript {
	t.Helper()
	carrier := func(types ...string) []byte {
		data, err := json.Marshal(types)
		if err != nil {
			t.Fatal(err)
		}
		return data
	}
	reply := func(compacted bool) *sessionsv1.Message {
		return &sessionsv1.Message{Role: sessionsv1.Role_ROLE_ASSISTANT, Text: "reply", Compacted: compacted,
			Carriers: map[string][]byte{"wire": carrier("checkpoint", "reasoning"), "other": carrier("checkpoint")}}
	}
	return &sessionsv1.Transcript{Session: &sessionsv1.Session{Id: id, Source: "cli", Created: timestamppb.New(time.Unix(1_700_000_000, 0))},
		Messages: []*sessionsv1.Message{reply(false), {Role: sessionsv1.Role_ROLE_USER, Text: "more"}, reply(false), reply(false), reply(true)}}
}

// importShedKept returns the decoded wire and other carrier item slices for each assistant reply in id.
func importShedKept(t *testing.T, store sessions.Store, id string) (wire, other [][]string) {
	t.Helper()
	stored, err := store.Messages(t.Context(), id, sessions.All)
	if err != nil || len(stored) != 5 {
		t.Fatalf("Messages(%s) = %v, %v", id, stored, err)
	}
	for _, m := range stored {
		if m.GetRole() == sessionsv1.Role_ROLE_ASSISTANT {
			wire, other = append(wire, importShedTypes(m.GetCarriers()["wire"])), append(other, importShedTypes(m.GetCarriers()["other"]))
		}
	}
	return wire, other
}

// Verify that Import and Restore prune shadowed compaction checkpoints from older live replies
// while preserving them on the newest live reply, on compacted replies, on unrelated keys, and when transports is nil.
func TestImportAndRestoreShedTheCheckpointsANewerReplyShadows(t *testing.T) {
	srv, _, store := sqliteService(t)
	wires := &transport.Registry{}
	wires.Register(importShedWire{})
	srv.transports = wires
	ctx := t.Context()
	both := []string{"checkpoint", "reasoning"}
	shed := [][]string{{"reasoning"}, {"reasoning"}, both, both}
	kept := func(what, id string, want [][]string) {
		t.Helper()
		wire, other := importShedKept(t, store, id)
		if !slices.EqualFunc(wire, want, slices.Equal) {
			t.Errorf("%s %s wire = %v, want %v", what, id, wire, want)
		}
		for i, types := range other {
			if !slices.Equal(types, []string{"checkpoint"}) {
				t.Errorf("%s %s reply[%d] other = %v, want [checkpoint]", what, id, i, types)
			}
		}
	}

	imported, err := srv.Import(ctx, &sessionsv1.ImportRequest{Transcripts: []*sessionsv1.Transcript{importShedTranscript(t, "shed-import")}})
	if err != nil || !slices.Equal(imported.GetIds(), []string{"shed-import"}) {
		t.Fatalf("Import = %v, %v", imported.GetIds(), err)
	}
	kept("the import", "shed-import", shed)

	data, err := export.JSONL([]*sessionsv1.Transcript{importShedTranscript(t, "shed-restore")})
	if err != nil {
		t.Fatal(err)
	}
	backup := filepath.Join(t.TempDir(), "backup.jsonl")
	if err := os.WriteFile(backup, data, 0o600); err != nil {
		t.Fatal(err)
	}
	services := connect.NewServer()
	srv.Mount(services)
	client := sessionsv1connect.NewSessionServiceClient(connect.NewClient(connectinprocess.New(services)))
	stream, err := client.Restore(ctx, &sessionsv1.RestoreRequest{Path: backup})
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Close()
	var last *sessionsv1.RestoreResponse
	for {
		said, err := stream.Receive()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		last = said
	}
	if !last.GetDone() || last.GetFailed() {
		t.Fatalf("Restore ended with %v", last)
	}
	kept("the restore", "shed-restore", shed)

	srv.transports = nil
	bare, err := srv.Import(ctx, &sessionsv1.ImportRequest{Transcripts: []*sessionsv1.Transcript{importShedTranscript(t, "shed-bare")}})
	if err != nil || !slices.Equal(bare.GetIds(), []string{"shed-bare"}) {
		t.Fatalf("Import without transports = %v, %v", bare.GetIds(), err)
	}
	kept("import without transports", "shed-bare", [][]string{both, both, both, both})
}
