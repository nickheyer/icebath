package gateway

import (
	"path/filepath"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/hooks"
	"github.com/lotekrelay/icebath/v2/internal/terminal"
	terminalconfig "github.com/lotekrelay/icebath/v2/internal/terminal/config"
)

// homeBoxes is a remote test backend whose profile folder is declared under the sandbox user's home.
type homeBoxes struct{}

func (homeBoxes) Backends() []terminal.Backend {
	return []terminal.Backend{{Name: "homebox", Title: "Home box", Remote: true, Home: "~/.icebath"}}
}

// Verify a reply that names a cached file by its ~ path in the sandbox counts as sending this computer's file, so the file a tool made is
// not sent a second time, and that on this computer a reply naming the file directly counts the same.
func TestARepliedSandboxPathOfACachedFileCountsAsItsFile(t *testing.T) {
	g, _, _, _, base := routed(t)
	g.terminal = terminal.New(base, hooks.New(base))
	g.terminal.Register(homeBoxes{})
	t.Cleanup(func() { g.terminal.Close() })
	cfg := base.With(&config.Layer{Values: map[string]any{terminalconfig.Backend: "homebox"}})
	cached := filepath.Join(base.ProfileDir("default"), "cache", "images", "img_1.png")
	if sent := g.mediaHosts(cfg, "Here: MEDIA:~/.icebath/cache/images/img_1.png"); !sent[cached] {
		t.Errorf("the sandbox path of the cached file was taken as %v, want it to include %s", sent, cached)
	}
	if sent := g.mediaHosts(base, "Here: MEDIA:"+cached); !sent[cached] {
		t.Errorf("the path of the cached file on this computer was taken as %v, want it to include %s", sent, cached)
	}
}
