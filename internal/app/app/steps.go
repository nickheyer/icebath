package app

import (
	"github.com/nickheyer/icebath/v2/pkg/firstrun"
	"github.com/nickheyer/icebath/v2/pkg/tui"
)

// External host terminal configurations are never probed or suggested automatically; /terminal-setup remains explicit opt-in only.
func (screens) Steps(*tui.Kit) []firstrun.Step { return nil }
