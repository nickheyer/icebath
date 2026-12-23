package tools

import (
	"context"
	"reflect"
	"testing"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
)

// handingServers records cwd and cfg passed to Hand and returns configured server entries.
type handingServers struct {
	servers []Handed
	asked   *[]string
	with    **config.Config
}

func (h handingServers) Tools() []Def { return nil }

func (h handingServers) Hand(_ context.Context, cfg *config.Config, cwd string) []Handed {
	*h.asked = append(*h.asked, cwd)
	*h.with = cfg
	return h.servers
}

// toolsAlone is a registrant that exposes tools without implementing Hander.
type toolsAlone []Def

func (t toolsAlone) Tools() []Def { return t }

// TestRegistryHandsEveryRegistrantsServers verifies that Hand collects servers across nested registries,
// passes cfg and cwd, sorts stably by name, and returns nil when no Hander is registered.
func TestRegistryHandsEveryRegistrantsServers(t *testing.T) {
	var asked []string
	var first, second *config.Config
	cfg := new(config.Config)
	own := handingServers{servers: []Handed{{Name: "zeta", Enabled: true}, {Name: "alpha", Command: "/bin/first", Timeout: time.Minute}},
		asked: &asked, with: &first}
	nested := &Registry{}
	nested.Register(handingServers{servers: []Handed{{Name: "alpha", URL: "https://second.test/mcp"}, {Name: "mid", Kept: "Managed locally."}},
		asked: &asked, with: &second})
	r := &Registry{}
	r.Register(toolsAlone{{Name: "read_file"}})
	r.Register(own)
	r.Register(nested)
	got := r.Hand(context.Background(), cfg, "/work")
	want := []Handed{{Name: "alpha", Command: "/bin/first", Timeout: time.Minute}, {Name: "alpha", URL: "https://second.test/mcp"},
		{Name: "mid", Kept: "Managed locally."}, {Name: "zeta", Enabled: true}}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("Hand() = %+v, want %+v", got, want)
	}
	if !reflect.DeepEqual(asked, []string{"/work", "/work"}) || first != cfg || second != cfg {
		t.Errorf("Hand() passed dirs %q with cfg match (%t, %t)", asked, first == cfg, second == cfg)
	}
	alone := &Registry{}
	alone.Register(toolsAlone{{Name: "read_file"}})
	if got := alone.Hand(context.Background(), cfg, "/work"); got != nil {
		t.Errorf("Hand() without Handers = %+v, want nil", got)
	}
}
