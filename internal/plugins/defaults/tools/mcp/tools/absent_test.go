package tools

import (
	"slices"
	"strings"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/mcp"
	"github.com/lotekrelay/icebath/v2/internal/tools"
)

// sleeping stands for the extensions of a profile: one turned off brings a server called dormant, and an active one brings a server called
// twin whose name another extension already holds, so it is listed with a problem and never set up.
type sleeping struct{}

func (sleeping) Catalog(*config.Config) []mcp.Entry {
	return []mcp.Entry{{Name: "twin", Extension: "kit-b", Problem: "Extension kit-a already brings an MCP server named twin."}}
}

func (sleeping) Dormant(*config.Config) []string { return []string{"dormant", "live"} }

// TestAbsentNamesOnlyTheToolsOfAServerThatIsAway verifies that Absent says a name may belong to a server that is away exactly when it is a
// tool, by ToolName's naming and in any letter case, or with sets the toolset, of a server the profile has that does not list its tools
// now: one configured and not yet started, connecting, failed or turned off; one an active extension brings that is not set up; one an
// extension that is turned off brings; and one lent to a session of the profile that is not connected. A server that lists its tools
// (recycled or lazy, as connected) makes a name of it that it does not list no name of a server that is away, but a tool its filter
// leaves out stays one that may come back. A name no server could have is a mistake.
func TestAbsentNamesOnlyTheToolsOfAServerThatIsAway(t *testing.T) {
	m, cfg, _ := managed(t, "tools:\n  mcp:\n    servers:\n      notes:\n        command: run-notes\n      live:\n        command: run-live\n"+
		"        tools:\n          exclude: [secret_*]\n      lazy:\n        command: run-lazy\n      off:\n        command: run-off\n        enabled: false\n"+
		"      broken:\n        command: run-broken\n      dialing:\n        command: run-dialing\n      starting:\n        command: run-starting\n")
	m.catalog.Register(sleeping{})
	if _, ok := any(m).(tools.Absentee); !ok {
		t.Fatal("Servers is no tools.Absentee, so the tools host never asks it which names are absent")
	}
	p := m.pool(cfg)
	specs := p.specs()
	live := &server{name: "live", spec: specs["live"], state: stateRecycled, tools: []*mcp.Tool{{Name: "read"}, {Name: "secret_dump"}}}
	lazy := &server{name: "lazy", spec: specs["lazy"], state: stateLazy, cached: []*mcp.Tool{{Name: "fetch"}}}
	starting := &server{name: "starting", spec: specs["starting"]}
	p.mu.Lock()
	p.servers["live"], p.servers["lazy"], p.servers["starting"] = live, lazy, starting
	p.failures["broken"] = "The server refused the connection."
	p.connecting["dialing"] = true
	p.mu.Unlock()
	lent := &pool{m: m, profile: cfg.Profile(), cfg: cfg, servers: map[string]*server{}, connecting: map[string]bool{}, failures: map[string]string{},
		loan: &loan{servers: map[string]any{"editor": map[string]any{"command": "run-editor"}}, key: cfg.Profile() + "\x00lent"}}
	elsewhere := &pool{m: m, profile: "other", cfg: cfg, servers: map[string]*server{}, connecting: map[string]bool{}, failures: map[string]string{},
		loan: &loan{servers: map[string]any{"foreign": map[string]any{"command": "run-foreign"}}, key: "other\x00lent"}}
	m.mu.Lock()
	m.lent[lent.loan.key], m.lent[elsewhere.loan.key] = lent, elsewhere
	m.mu.Unlock()
	t.Cleanup(func() {
		m.mu.Lock()
		delete(m.lent, lent.loan.key)
		delete(m.lent, elsewhere.loan.key)
		m.mu.Unlock()
		p.mu.Lock()
		delete(p.servers, "live")
		delete(p.servers, "lazy")
		delete(p.servers, "starting")
		p.mu.Unlock()
	})
	for _, c := range []struct {
		name       string
		sets, want bool
	}{
		{"mcp-notes", true, true},
		{"mcp-notes", false, false},
		{"MCP-Notes", true, true},
		{"mcp__notes__read", false, true},
		{"MCP__Notes__Read", false, true},
		{ToolName("notes", "x"), false, true},
		{"mcp__off__write", false, true},
		{"mcp__broken__write", false, true},
		{"mcp__dialing__write", false, true},
		{"mcp__starting__write", false, true},
		{"mcp__shipped__write", false, true},
		{"mcp-shipped", true, true},
		{"mcp__twin__write", false, true},
		{"mcp__dormant__write", false, true},
		{"mcp-dormant", true, true},
		{"mcp__editor__write", false, true},
		{"mcp__foreign__write", false, false},
		{"mcp__live__gone", false, false},
		{" mcp__notes__read ", false, true},
		{" mcp-notes ", true, true},
		{"mcp-live", true, false},
		{"mcp__live__secret_dump", false, true},
		{"MCP__LIVE__SECRET_DUMP", false, true},
		{"mcp__lazy__gone", false, false},
		{"mcp-lazy", true, false},
		{"mcp-other", true, false},
		{"mcp__other__read", false, false},
		{"mcp__notes__", false, false},
		{"notes", true, false},
		{"read_file", true, false},
		{"mcp__notesbook__write", false, false},
		{"", true, false},
	} {
		if got := m.Absent(cfg, c.name, c.sets); got != c.want {
			t.Errorf("Absent(%q, sets %t) = %t, want %t", c.name, c.sets, got, c.want)
		}
	}
	asleep, unnamed := m.Asleep(cfg)
	for _, want := range []string{"mcp-notes", "mcp-off", "mcp-broken", "mcp-dialing", "mcp-starting", "mcp-shipped", "mcp-twin", "mcp-dormant", "mcp-editor"} {
		if !slices.Contains(asleep, want) {
			t.Errorf("Asleep() = %v, want it to hold %s", asleep, want)
		}
	}
	if len(slices.Compact(slices.Sorted(slices.Values(asleep)))) != len(asleep) {
		t.Errorf("Asleep() = %v, want each toolset once", asleep)
	}
	if unnamed || slices.Contains(asleep, "mcp-live") || slices.Contains(asleep, "mcp-lazy") || slices.Contains(asleep, "mcp-foreign") {
		t.Errorf("Asleep() = %v, %t, want no server that lists its tools, none of another profile, and every one named", asleep,
			unnamed)
	}
	long := strings.Repeat("s", 70)
	if clamped := ToolName(long, "tool"); !Names(long, clamped, false) || Names("other", clamped, false) {
		t.Errorf("Names does not tell the clamped tool name %q of server %s apart", clamped, long)
	}
}
