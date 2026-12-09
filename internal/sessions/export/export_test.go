package export

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"

	"google.golang.org/protobuf/proto"

	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/jsonx"
)

// backupOf returns the JSONL backup of the transcripts
func backupOf(t *testing.T, given ...*sessionsv1.Transcript) []byte {
	t.Helper()
	data, err := JSONL(given)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

// exportedLine returns the JSONL backup line of the transcript as a restore decodes it
func exportedLine(t *testing.T, given *sessionsv1.Transcript) *jsonx.Object {
	t.Helper()
	decoded, err := jsonx.DecodeLoose(bytes.TrimSpace(backupOf(t, given)))
	if err != nil {
		t.Fatal(err)
	}
	line, ok := decoded.(*jsonx.Object)
	if !ok {
		t.Fatalf("the backup line is a %T", decoded)
	}
	return line
}

// A backup line keeps a billed cost no call carried as null and an explicit detach as empty text, and a restore reads both back: the cost
// stays missing, a billed 0 stays billed, a cost that is not 0 counts as billed, and a session filed by its folder reads as no detach. The
// payload an import checks holds the costs as the line does (upstream _import_float_or_finite "missing stays missing" and
// _import_project_id)
func TestBackupKeepsAMissingCostAndADetach(t *testing.T) {
	detached := &sessionsv1.Transcript{Session: &sessionsv1.Session{Id: "detached", Source: "cli", Created: checkedAt, ProjectDetached: true,
		Usage: &sessionsv1.Usage{EstimatedCost: 2.5}}, Messages: []*sessionsv1.Message{{Role: sessionsv1.Role_ROLE_ASSISTANT, Text: "hi",
		Time: checkedAt, Spent: &sessionsv1.Usage{ActualCost: 0.4}}}}
	charged := &sessionsv1.Transcript{Session: &sessionsv1.Session{Id: "billed", Source: "cli", Created: checkedAt, ProjectId: "p",
		Usage: &sessionsv1.Usage{EstimatedCost: 2.5, Billed: true}}}
	folder := &sessionsv1.Transcript{Session: &sessionsv1.Session{Id: "folder", Source: "cli", Created: checkedAt,
		Usage: &sessionsv1.Usage{EstimatedCost: 2.5}}}
	for _, c := range []struct {
		given         *sessionsv1.Transcript
		cost, project any
	}{{detached, nil, ""}, {charged, int64(0), "p"}, {folder, nil, nil}} {
		line := exportedLine(t, c.given)
		cost, hasCost := line.Get("actual_cost_usd")
		project, hasProject := line.Get("project_id")
		if !hasCost || !hasProject || cost != c.cost || project != c.project {
			t.Errorf("%s writes the billed cost %#v and the project %#v, want %#v and %#v", c.given.GetSession().GetId(), cost, project, c.cost,
				c.project)
		}
		line.Delete("timings")
		if entry := payload(c.given); !jsonx.Equal(entry, line) {
			t.Errorf("the payload entry of %s differs from its backup line:\n%s\n%s", c.given.GetSession().GetId(), jsonText(entry), jsonText(line))
		}
	}
	restored := restoredFrom(t, backupOf(t, detached, charged, folder))
	if len(restored) != 3 {
		t.Fatalf("the backup reads back as %v", restored)
	}
	for _, r := range restored {
		s, usage := r.GetSession(), r.GetSession().GetUsage()
		switch s.GetId() {
		case "detached":
			if usage.GetBilled() || usage.GetActualCost() != 0 || !s.GetProjectDetached() || s.GetProjectId() != "" {
				t.Errorf("detached reads billed %v at %v, detached %v from %q", usage.GetBilled(), usage.GetActualCost(), s.GetProjectDetached(),
					s.GetProjectId())
			}
			if spent := r.GetMessages()[0].GetSpent(); !spent.GetBilled() || spent.GetActualCost() != 0.4 {
				t.Errorf("the spending reads billed %v at %v, want the billed 0.4", spent.GetBilled(), spent.GetActualCost())
			}
		case "billed":
			if !usage.GetBilled() || usage.GetActualCost() != 0 || s.GetProjectDetached() || s.GetProjectId() != "p" {
				t.Errorf("billed reads billed %v at %v, detached %v from %q", usage.GetBilled(), usage.GetActualCost(), s.GetProjectDetached(),
					s.GetProjectId())
			}
		case "folder":
			if usage.GetBilled() || s.GetProjectDetached() || usage.GetEstimatedCost() != 2.5 {
				t.Errorf("folder reads billed %v, detached %v and the estimate %v", usage.GetBilled(), s.GetProjectDetached(), usage.GetEstimatedCost())
			}
		}
	}
}

// A backup line holds every column of the stored row under its own name, beside the fields the transcript gives: a key the transcript
// already writes keeps the transcript's value, the tool names stay the offered tools, and the line still restores as the session it
// names, with the payload an import checks equal to the line. A row that holds no JSON object adds nothing (upstream _export_row,
// test_maintenance_contract.py test_export_row_is_the_stored_row)
func TestRecordCarriesTheStoredRow(t *testing.T) {
	given := &sessionsv1.Transcript{Session: &sessionsv1.Session{Id: "s", Source: "cli", Created: checkedAt, Title: "kept"},
		Row: `{"id": "s", "title": "stored", "owner": "p1", "owner_since": null, "runtime_revision": 3, "compression_failure_error": "boom", ` +
			`"compression_failure_cooldown_until": 1700000000.5, "tool_names": "[\"stray\"]"}`}
	line := exportedLine(t, given)
	for key, want := range map[string]any{"id": "s", "title": "kept", "owner": "p1", "owner_since": nil, "runtime_revision": int64(3),
		"compression_failure_error": "boom", "compression_failure_cooldown_until": 1700000000.5} {
		if got, ok := line.Get(key); !ok || got != want {
			t.Errorf("the line holds %s as %#v (%v), want %#v", key, got, ok, want)
		}
	}
	if _, ok := line.Get("tool_names"); ok {
		t.Error("the stored tool names stand in for the offered tools, which the transcript has none of")
	}
	restored := restoredFrom(t, backupOf(t, given))
	if len(restored) != 1 || restored[0].GetSession().GetId() != "s" || restored[0].GetSession().GetTitle() != "kept" ||
		restored[0].GetTools() != nil || restored[0].GetRow() != "" {
		t.Errorf("the line restores as %v", restored)
	}
	line.Delete("timings")
	if entry := payload(given); !jsonx.Equal(entry, line) {
		t.Errorf("the payload entry differs from the backup line:\n%s\n%s", jsonText(entry), jsonText(line))
	}
	bare := exportedLine(t, &sessionsv1.Transcript{Session: given.GetSession()}).Len()
	given.Row = "not json"
	if got := exportedLine(t, given).Len(); got != bare {
		t.Errorf("a row that is no JSON object gives the line %d keys, want the %d of no row", got, bare)
	}
}

// Redact masks every text of a transcript, as upstream's redact_session_data runs every string of an export through the forced
// redaction: fields of the session, its peer, its usage and its stored row, which keeps its other values, the first message of a branch,
// the system prompt and tools, every text of a message with its notice, injections, reactions and tool calls, and the text inside the JSON
// a carrier holds. Ids stay, bytes that hold no JSON stay, a row that holds no JSON object is left out, and the transcript given is left
// as it was
func TestRedactMasksEveryText(t *testing.T) {
	const token = "ghp_S1abcdefghijklmnopqrstuvwxyz0Pn2T"
	secret := "note " + token
	carrier, err := json.Marshal(map[string]any{"reasoning": []any{map[string]any{"type": "summary", "text": secret}}, "phase": "final"})
	if err != nil {
		t.Fatal(err)
	}
	given := &sessionsv1.Transcript{
		Session: &sessionsv1.Session{Id: "s", Source: "cli", Title: secret, FirstBranchMessage: secret, GitBranch: secret,
			Peer: &sessionsv1.Peer{DisplayName: secret, Origin: secret}, Usage: &sessionsv1.Usage{PricingVersion: secret}},
		SystemPrompt: secret, Tools: []string{secret},
		Row: `{"id": "s", "handoff_error": "` + secret + `", "runtime_revision": 3}`,
		Messages: []*sessionsv1.Message{{Role: sessionsv1.Role_ROLE_ASSISTANT, Text: secret, Refused: secret, ToolName: "read",
			ToolCalls:  []*sessionsv1.ToolCall{{Id: "c", Name: "read", Arguments: secret}},
			Injections: []*sessionsv1.Injection{{From: secret, Threats: []string{secret}}},
			Reactions:  []*sessionsv1.Reaction{{Emoji: "+1", Author: secret}},
			Carriers:   map[string][]byte{"wire": carrier, "raw": []byte(secret)},
			Media:      []*sessionsv1.Media{{MimeType: "image/png", Data: []byte(secret)}}}},
	}
	original := proto.Clone(given)
	redacted := Redact([]*sessionsv1.Transcript{given})[0]
	if !proto.Equal(given, original) {
		t.Error("Redact changed the transcript it was given")
	}
	s, m := redacted.GetSession(), redacted.GetMessages()[0]
	for name, text := range map[string]string{"title": s.GetTitle(), "first branch message": s.GetFirstBranchMessage(),
		"git branch": s.GetGitBranch(), "display name": s.GetPeer().GetDisplayName(), "origin": s.GetPeer().GetOrigin(),
		"pricing version": s.GetUsage().GetPricingVersion(), "system prompt": redacted.GetSystemPrompt(), "tool": redacted.GetTools()[0],
		"row": redacted.GetRow(), "text": m.GetText(), "notice": m.GetRefused(), "arguments": m.GetToolCalls()[0].GetArguments(),
		"injection": m.GetInjections()[0].GetFrom(), "threat": m.GetInjections()[0].GetThreats()[0], "author": m.GetReactions()[0].GetAuthor(),
		"carrier": string(m.GetCarriers()["wire"])} {
		if strings.Contains(text, "S1abcdefghij") || !strings.Contains(text, "note") {
			t.Errorf("the %s reads %q after the redaction", name, text)
		}
	}
	if s.GetId() != "s" || m.GetToolName() != "read" || m.GetToolCalls()[0].GetId() != "c" || m.GetReactions()[0].GetEmoji() != "+1" {
		t.Errorf("the ids and names read %q, %q, %q and %q", s.GetId(), m.GetToolName(), m.GetToolCalls()[0].GetId(), m.GetReactions()[0].GetEmoji())
	}
	if !bytes.Equal(m.GetCarriers()["raw"], []byte(secret)) || !bytes.Equal(m.GetMedia()[0].GetData(), []byte(secret)) {
		t.Error("bytes that hold no JSON were changed")
	}
	row, err := jsonx.Decode([]byte(redacted.GetRow()))
	if held, ok := row.(*jsonx.Object); err != nil || !ok || held.Value("runtime_revision") != json.Number("3") || held.Value("id") != "s" {
		t.Errorf("the masked row reads %v (%v)", row, err)
	}
	var kept map[string]any
	if err := json.Unmarshal(m.GetCarriers()["wire"], &kept); err != nil || kept["phase"] != "final" {
		t.Errorf("the masked carrier reads %v (%v)", kept, err)
	}
	given.Row = "handoff_error=" + secret
	if row := Redact([]*sessionsv1.Transcript{given})[0].GetRow(); row != "" {
		t.Errorf("a row that is no JSON object reads %q after the redaction", row)
	}
}
