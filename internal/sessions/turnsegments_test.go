package sessions

import (
	"context"
	"slices"
	"testing"
)

type turnLineage struct{ Compression }

func (turnLineage) Lineage(context.Context, string) ([]string, error) {
	return []string{"past", "first", "middle", "last", "later"}, nil
}

func TestTurnSegmentsStopsAtTheReturnedSession(t *testing.T) {
	for _, c := range []struct {
		first, last string
		want        []string
	}{
		{"first", "last", []string{"first", "middle", "last"}},
		{"first", "first", []string{"first"}},
		{"", "first", []string{"past", "first"}},
		{"unknown", "last", []string{"last"}},
		{"first", "", nil},
	} {
		if got := TurnSegments(t.Context(), turnLineage{}, c.first, c.last); !slices.Equal(got, c.want) {
			t.Errorf("TurnSegments(%q, %q) = %v, want %v", c.first, c.last, got, c.want)
		}
	}
}
