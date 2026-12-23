package speak

import "github.com/lotekrelay/icebath/v2/internal/languages/testdata/guard/helper"

func helped() string {
	return helper.Language().T("Helped.") // want message "Helped."
}

func kept(h *helper.Holder) string {
	return h.Speaking.N(2, "a helper", "%d helpers", 2) // want plural "a helper" "%d helpers"
}
