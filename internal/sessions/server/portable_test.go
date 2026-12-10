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

	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/internal/sessions/export"
	"github.com/nickheyer/icebath/v2/internal/transport"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1/sessionsv1connect"
)

// importShedWire is a transport registrant whose replies keep checkpoints of the provider's own compaction under the carrier key wire, in
// a carrier that lists the types of its items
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

// importShedTypes returns the types of the items of a carrier as importShedWire keeps it, in order, and nil for no carrier and for one it
// can't read
func importShedTypes(carrier []byte) []string {
	var types []string
	if json.Unmarshal(carrier, &types) != nil {
		return nil
	}
	return types
}

// importShedTranscript returns a conversation under the id with three live replies and then a fourth one kept out of the model context,
// each keeping a checkpoint and a reasoning item under wire and a checkpoint under another key that no transport sheds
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

// importShedKept returns, for each reply of the stored session in order, the item types it keeps under wire and under the other key
func importShedKept(t *testing.T, store sessions.Store, id string) (wire, other [][]string) {
	t.Helper()
	stored, err := store.Messages(t.Context(), id, sessions.All)
	if err != nil || len(stored) != 5 {
		t.Fatalf("the session %s reads %v: %v", id, stored, err)
	}
	for _, m := range stored {
		if m.GetRole() == sessionsv1.Role_ROLE_ASSISTANT {
			wire, other = append(wire, importShedTypes(m.GetCarriers()["wire"])), append(other, importShedTypes(m.GetCarriers()["other"]))
		}
	}
	return wire, other
}

// An import and a restore of a backup each store a conversation whose replies keep checkpoints of the provider's own compaction under a
// carrier key a transport sheds. Once every row is in, the two older live replies keep no checkpoint and every other item, while the newest
// live reply and the reply kept out of the model context keep theirs, and every reply keeps whole the carrier under the key no transport
// sheds. The service handed no transports leaves every checkpoint of an import as it came (upstream _portability.py _import_session_row
// and _prune_shadowed_checkpoints)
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
			t.Errorf("after %s the replies of %s keep %v under wire, want %v", what, id, wire, want)
		}
		for i, types := range other {
			if !slices.Equal(types, []string{"checkpoint"}) {
				t.Errorf("after %s reply %d of %s keeps %v under the key no transport sheds, want it whole", what, i, id, types)
			}
		}
	}

	imported, err := srv.Import(ctx, &sessionsv1.ImportRequest{Transcripts: []*sessionsv1.Transcript{importShedTranscript(t, "shed-import")}})
	if err != nil || !slices.Equal(imported.GetIds(), []string{"shed-import"}) {
		t.Fatalf("the import stored %v: %v", imported.GetIds(), err)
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
		t.Fatalf("the restore ended with %v", last)
	}
	kept("the restore", "shed-restore", shed)

	srv.transports = nil
	bare, err := srv.Import(ctx, &sessionsv1.ImportRequest{Transcripts: []*sessionsv1.Transcript{importShedTranscript(t, "shed-bare")}})
	if err != nil || !slices.Equal(bare.GetIds(), []string{"shed-bare"}) {
		t.Fatalf("the import with no transports stored %v: %v", bare.GetIds(), err)
	}
	kept("an import with no transports", "shed-bare", [][]string{both, both, both, both})
}
