package tools

import (
	"context"
	"reflect"
	"testing"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
)

// Registrant that runs MCP servers of its own: it hands over the servers it was given and keeps the folder and the settings it was asked
// with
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

// Registrant whose tools are its own, which runs no MCP server
type toolsAlone []Def

func (t toolsAlone) Tools() []Def { return t }

// The registry hands over the servers of every registrant that runs MCP servers, found by what each registrant can do and nested
// registries among them, each asked for the session's settings and folder: sorted by name, the servers of one name in the order their
// registrants were registered. A registrant that runs no server adds none, and a registry without one hands over nothing
func TestRegistryHandsEveryRegistrantsServers(t *testing.T) {
	var asked []string
	var first, second *config.Config
	cfg := new(config.Config)
	own := handingServers{servers: []Handed{{Name: "zeta", Enabled: true}, {Name: "alpha", Command: "/bin/first", Timeout: time.Minute}},
		asked: &asked, with: &first}
	nested := &Registry{}
	nested.Register(handingServers{servers: []Handed{{Name: "alpha", URL: "https://second.test/mcp"}, {Name: "mid", Kept: "Kept here."}},
		asked: &asked, with: &second})
	r := &Registry{}
	r.Register(toolsAlone{{Name: "read_file"}})
	r.Register(own)
	r.Register(nested)
	got := r.Hand(context.Background(), cfg, "/work")
	want := []Handed{{Name: "alpha", Command: "/bin/first", Timeout: time.Minute}, {Name: "alpha", URL: "https://second.test/mcp"},
		{Name: "mid", Kept: "Kept here."}, {Name: "zeta", Enabled: true}}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("the registry hands over %+v, want %+v", got, want)
	}
	if !reflect.DeepEqual(asked, []string{"/work", "/work"}) || first != cfg || second != cfg {
		t.Errorf("the registrants were asked for the folders %q, with the session's settings %t and %t", asked, first == cfg, second == cfg)
	}
	alone := &Registry{}
	alone.Register(toolsAlone{{Name: "read_file"}})
	if got := alone.Hand(context.Background(), cfg, "/work"); got != nil {
		t.Errorf("a registry whose registrants run no MCP server hands over %+v", got)
	}
}
