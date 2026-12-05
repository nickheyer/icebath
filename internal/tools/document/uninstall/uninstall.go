package uninstall

import (
	"context"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/tools/document"
	"github.com/nickheyer/icebath/v2/internal/uninstall"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
)

type left struct{}

func Register(host *uninstall.Uninstall) {
	host.Register(left{})
}

// Leftovers returns the document converter's compiled code cache in this user's cache folder. It is removed with the program, and once
// more after icebath closes, because an open window can convert a document and fill it again until then.
func (left) Leftovers(context.Context, *config.Config) []uninstall.Leftover {
	dir := document.Cache()
	if dir == "" || !fsx.Lexists(dir) {
		return nil
	}
	return []uninstall.Leftover{{Title: "Document converter cache folder", Where: dir, Part: uninstall.Program, Paths: []string{dir},
		Again: true}}
}
