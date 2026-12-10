// Package space defines the spacing constants shared by frames, panes, and cards.
package space

const (
	// InsetX is the horizontal padding in columns inside vertical borders and dividers.
	InsetX = 2
	// InsetY is the vertical padding in rows inside horizontal borders and dividers.
	InsetY = 1
	// CompactInsetX replaces InsetX on narrow terminals.
	CompactInsetX = 1
	// CompactCols is the maximum terminal width in columns considered narrow for CompactInsetX.
	CompactCols = 80
	// Mark is the column count reserved at a pane's left edge for the selection indicator.
	Mark = 1
	// Lead is the text start column inside a pane (Mark plus one space).
	Lead = 2
	// Gap is the number of blank rows separating blocks inside a pane.
	Gap = 1
	// Rail is the column count reserved at a pane's right edge for the scrollbar (one space plus the bar).
	Rail = 2
)

// InsetXAt returns CompactInsetX when cols <= CompactCols, or InsetX otherwise.
func InsetXAt(cols int) int {
	if cols <= CompactCols {
		return CompactInsetX
	}
	return InsetX
}
