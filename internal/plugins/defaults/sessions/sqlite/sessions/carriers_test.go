package sessions

import (
	"encoding/json"
	"errors"
	"slices"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/sessions"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// shedCarrier models a wire carrier item list containing checkpoint entries superseded by newer replies.
type shedCarrier struct {
	Items []map[string]string `json:"items"`
}

// carrierOf marshals a shedCarrier containing the specified item types.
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

// carrierTypes extracts ordered item type names from a marshaled shedCarrier, returning nil for nil input.
func carrierTypes(t *testing.T, carrier []byte) []string {
	t.Helper()
	if carrier == nil {
		return nil
	}
	var kept shedCarrier
	if err := json.Unmarshal(carrier, &kept); err != nil {
		t.Fatalf("invalid carrier JSON %s: %v", carrier, err)
	}
	out := []string{}
	for _, item := range kept.Items {
		out = append(out, item["type"])
	}
	return out
}

// shedCheckpoints strips checkpoint items from a carrier, returning nil when no items remain.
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

// ShedCarriers updates only matching keys on active assistant rows strictly before before, nullifying empty payloads
// and leaving user rows, compacted rows, other keys, and versions of untouched rows unchanged
// (upstream _drop_shadowed_checkpoint_rows and _prune_shadowed_checkpoints).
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
		t.Fatalf("ShedCarriers rewrote %d rows (%v), want 3", n, err)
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
		t.Fatalf("row count = %d, want %d", len(after), len(want))
	}
	for i, m := range after {
		wire, other := carrierTypes(t, m.GetCarriers()["wire"]), carrierTypes(t, m.GetCarriers()["other"])
		if !slices.Equal(wire, want[i].wire) || !slices.Equal(other, want[i].other) || len(m.GetCarriers()) != want[i].carriers {
			t.Errorf("row %q carriers wire=%q other=%q count=%d, want %q %q %d", m.GetText(), wire, other,
				len(m.GetCarriers()), want[i].wire, want[i].other, want[i].carriers)
		}
		if moved := m.GetVersion() != before[i].GetVersion(); moved != slices.Contains([]int{1, 2, 5}, i) {
			t.Errorf("row %q version changed = %v", m.GetText(), moved)
		}
	}
	if stored := readCount(t, st, `SELECT COUNT(*) FROM messages WHERE id = ? AND payload IS NULL`, before[5].GetId()); stored != 1 {
		t.Errorf("empty carrier row did not clear payload to NULL")
	}
	if n, err := st.ShedCarriers(ctx, id, newest, "wire", shedCheckpoints); err != nil || n != 0 {
		t.Errorf("second ShedCarriers rewrote %d rows (%v)", n, err)
	}
	for label, shed := range map[string]func() (int, error){
		"before=0":      func() (int, error) { return st.ShedCarriers(ctx, id, 0, "wire", shedCheckpoints) },
		"empty key":     func() (int, error) { return st.ShedCarriers(ctx, id, newest+1, "", shedCheckpoints) },
		"nil callback":  func() (int, error) { return st.ShedCarriers(ctx, id, newest+1, "wire", nil) },
		"empty session": func() (int, error) { return st.ShedCarriers(ctx, "", newest+1, "wire", shedCheckpoints) },
	} {
		if n, err := shed(); err != nil || n != 0 {
			t.Errorf("ShedCarriers (%s) rewrote %d rows (%v)", label, n, err)
		}
	}
	final := pruneRows(t, st, id, sessions.All)
	if !slices.EqualFunc(final, after, func(a, b *sessionsv1.Message) bool { return a.GetVersion() == b.GetVersion() }) {
		t.Errorf("no-op ShedCarriers altered message versions")
	}
	if _, err := st.ShedCarriers(ctx, "missing", newest, "wire", shedCheckpoints); !errors.Is(err, sessions.ErrNotFound) {
		t.Errorf("ShedCarriers on missing session returned %v", err)
	}
}
