package render

import "testing"

func TestSpreadKeepsFlexColumnWhenNarrowable(t *testing.T) {
	cols := []Column{{}, {Rank: Stays}, {Flex: 1}}
	natural := []int{1, 20, 120}
	lay := Spread(cols, natural, 72)
	if lay.Left[2] {
		t.Fatalf("expected Flex column 2 to remain visible (narrowed to fit), got Left=%v", lay.Left)
	}
	if lay.Widths[1] != 20 {
		t.Errorf("Stays column 1 width = %d, want 20", lay.Widths[1])
	}
	if got := lay.Widths[0] + ColumnGap + lay.Widths[1] + ColumnGap + lay.Widths[2]; got != 72 {
		t.Errorf("total spanned width = %d, want 72 (widths=%v)", got, lay.Widths)
	}
}

func TestSpreadDropsNonStaysColumnWhenTooNarrow(t *testing.T) {
	cols := []Column{{}, {Rank: Stays}, {Flex: 1}}
	natural := []int{1, 20, 120}
	lay := Spread(cols, natural, 26)
	if !lay.Left[2] || lay.Widths[2] != 0 {
		t.Fatalf("expected Flex column 2 to drop at narrow width 26, got Left=%v Widths=%v", lay.Left, lay.Widths)
	}
}
