package speak

import "github.com/lotekrelay/icebath/v2/internal/languages/testdata/guard/missing"

func unknown(purpose string) error {
	missing.Speaker().T("Unknown.") // want untyped
	thing := missing.Thing()
	thing.As(purpose) // want untyped
	return missing.Errorf("Not a message.")
}
