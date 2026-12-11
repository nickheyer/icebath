package term

// Window size bounds: a size outside them is a broken size probe (WSL2 reports 131072 columns), not a real window.
const (
	mostCols = 2000
	mostRows = 1000
)

// clampSize bounds cols and rows to [1, mostCols] and [1, mostRows].
func clampSize(cols, rows int) (int, int) {
	return min(max(cols, 1), mostCols), min(max(rows, 1), mostRows)
}
