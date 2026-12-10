package sessions

import (
	"encoding/json"
	"errors"
	"slices"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/sessions"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// shedCarrier is a carrier the way a wire keeps it in these tests: a list of typed items, of which the items of type checkpoint are what a
// newer reply makes dead weight
type shedCarrier struct {
	Items []map[string]string `json:"items"`
}

// carrierOf returns the carrier text of items of the types
func carrierOf(t *testing.T, types ...string) []byte {
	t.Helper()
	var kept shedCarrier
	for _, kind := range types {
		kept.Items = append(kept.Items, map[string]string{"type": kind})
	}
	data, err := json.Marshal(kept)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

// carrierTypes returns the types of the items of a carrier in order, and nil for no carrier
func carrierTypes(t *testing.T, carrier []byte) []string {
	t.Helper()
	if carrier == nil {
		return nil
	}
	var kept shedCarrier
	if err := json.Unmarshal(carrier, &kept); err != nil {
		t.Fatalf("the carrier %s: %v", carrier, err)
	}
	out := []string{}
	for _, item := range kept.Items {
		out = append(out, item["type"])
	}
	return out
}

// shedCheckpoints drops the checkpoint items of a carrier and keeps every other item, and reports whether it dropped any. A carrier left
// with no item is returned as nothing
func shedCheckpoints(carrier []byte) ([]byte, bool) {
	var kept shedCarrier
	if json.Unmarshal(carrier, &kept) != nil {
		return carrier, false
	}
	items := slices.DeleteFunc(slices.Clone(kept.Items), func(item map[string]string) bool { return item["type"] == "checkpoint" })
	if len(items) == len(kept.Items) {
		return carrier, false
	}
	if len(items) == 0 {
		return nil, true
	}
	data, err := json.Marshal(shedCarrier{Items: items})
	if err != nil {
		return carrier, false
	}
	return data, true
}

// A shed rewrites the carrier under the key on the active replies below the given row: what shed drops leaves, every other item stays, a
// carrier left with nothing leaves its row and a payload left with nothing is stored as none. A user row, a folded reply, a reply shed
// leaves alone, another key and the replies from the given row on are not written, a second shed rewrites nothing, and the version of a
// rewritten row follows its payload (upstream _drop_shadowed_checkpoint_rows and _prune_shadowed_checkpoints)
func TestShedCarriersDropsWhatANewerReplyShadows(t *testing.T) {
	t.Parallel()
	carried := func(role sessionsv1.Role, text string, carriers map[string][]byte) *sessionsv1.Message {
		return &sessionsv1.Message{Role: role, Text: text, Carriers: carriers}
	}
	assistant := sessionsv1.Role_ROLE_ASSISTANT
	folded := carried(assistant, "folded", map[string][]byte{"wire": carrierOf(t, "checkpoint", "reasoning")})
	folded.Compacted = true
	st, id := pruneOwned(t,
		carried(sessionsv1.Role_ROLE_USER, "ask", map[string][]byte{"wire": carrierOf(t, "checkpoint")}),
		carried(assistant, "a1", map[string][]byte{"wire": carrierOf(t, "checkpoint", "reasoning")}),
		carried(assistant, "a2", map[string][]byte{"wire": carrierOf(t, "checkpoint"), "other": carrierOf(t, "checkpoint")}),
		folded,
		carried(assistant, "a4", map[string][]byte{"wire": carrierOf(t, "reasoning")}),
		carried(assistant, "a5", map[string][]byte{"wire": carrierOf(t, "checkpoint")}),
		carried(assistant, "a6", map[string][]byte{"wire": carrierOf(t, "checkpoint", "reasoning")}),
	)
	ctx := t.Context()
	before := pruneRows(t, st, id, sessions.All)
	newest := before[6].GetId()
	n, err := st.ShedCarriers(ctx, id, newest, "wire", shedCheckpoints)
	if err != nil || n != 3 {
		t.Fatalf("the shed rewrote %d rows (%v), want 3", n, err)
	}
	after := pruneRows(t, st, id, sessions.All)
	want := []struct {
		wire, other []string
		carriers    int
	}{
		{[]string{"checkpoint"}, nil, 1},
		{[]string{"reasoning"}, nil, 1},
		{nil, []string{"checkpoint"}, 1},
		{[]string{"checkpoint", "reasoning"}, nil, 1},
		{[]string{"reasoning"}, nil, 1},
		{nil, nil, 0},
		{[]string{"checkpoint", "reasoning"}, nil, 1},
	}
	if len(after) != len(want) {
		t.Fatalf("the session holds %d rows, want %d", len(after), len(want))
	}
	for i, m := range after {
		wire, other := carrierTypes(t, m.GetCarriers()["wire"]), carrierTypes(t, m.GetCarriers()["other"])
		if !slices.Equal(wire, want[i].wire) || !slices.Equal(other, want[i].other) || len(m.GetCarriers()) != want[i].carriers {
			t.Errorf("the row %q keeps %q under the key and %q under another key in %d carriers, want %q, %q and %d", m.GetText(), wire, other,
				len(m.GetCarriers()), want[i].wire, want[i].other, want[i].carriers)
		}
		if moved := m.GetVersion() != before[i].GetVersion(); moved != slices.Contains([]int{1, 2, 5}, i) {
			t.Errorf("the row %q moved its version %v", m.GetText(), moved)
		}
	}
	if stored := readCount(t, st, `SELECT COUNT(*) FROM messages WHERE id = ? AND payload IS NULL`, before[5].GetId()); stored != 1 {
		t.Errorf("the reply left with no carrier keeps a payload")
	}
	if n, err := st.ShedCarriers(ctx, id, newest, "wire", shedCheckpoints); err != nil || n != 0 {
		t.Errorf("a second shed rewrote %d rows (%v)", n, err)
	}
	for label, shed := range map[string]func() (int, error){
		"no row below":  func() (int, error) { return st.ShedCarriers(ctx, id, 0, "wire", shedCheckpoints) },
		"no key":        func() (int, error) { return st.ShedCarriers(ctx, id, newest+1, "", shedCheckpoints) },
		"no shed":       func() (int, error) { return st.ShedCarriers(ctx, id, newest+1, "wire", nil) },
		"no session id": func() (int, error) { return st.ShedCarriers(ctx, "", newest+1, "wire", shedCheckpoints) },
	} {
		if n, err := shed(); err != nil || n != 0 {
			t.Errorf("a shed with %s rewrote %d rows (%v)", label, n, err)
		}
	}
	final := pruneRows(t, st, id, sessions.All)
	if !slices.EqualFunc(final, after, func(a, b *sessionsv1.Message) bool { return a.GetVersion() == b.GetVersion() }) {
		t.Errorf("a shed that rewrote nothing moved a version")
	}
	if _, err := st.ShedCarriers(ctx, "missing", newest, "wire", shedCheckpoints); !errors.Is(err, sessions.ErrNotFound) {
		t.Errorf("a shed of a session the store does not have answered %v", err)
	}
}
