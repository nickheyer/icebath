package tools

import (
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	mcpconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/mcp/config"
)

// Settings of two servers with tools.mcp.auto_reload off. Each names a value that is not set, so trying it fails before anything starts,
// and the server an extension ships is turned off, so it never starts either
const reloadSettings = "tools:\n  mcp:\n    auto_reload: false\n    servers:\n" +
	"      one:\n        command: run\n        args: --token ${MCP_RELOAD_UNSET}\n" +
	"      three:\n        command: run\n        args: --token ${MCP_RELOAD_UNSET}\n" +
	"      shipped:\n        enabled: false\n"

// What a manager told the user, in order
type toldLines struct {
	mu    sync.Mutex
	lines []string
}

func (l *toldLines) say(_ *config.Config, text string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.lines = append(l.lines, text)
}

func (l *toldLines) all() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return slices.Clone(l.lines)
}

// Manager built as managed builds one, with what it tells the user kept, and the pool of its profile. The following of the settings never
// starts, so followed runs only when the test calls it
func reloading(t *testing.T, text string) (*Manager, *config.Config, *pool, *toldLines) {
	t.Helper()
	t.Setenv("MCP_RELOAD_UNSET", "")
	m, cfg, _ := managed(t, text)
	heard := &toldLines{}
	m.say = heard.say
	m.followOnce.Do(func() {})
	return m, cfg, m.pool(cfg), heard
}

// What the pool applied and what it told the user waits, each copied under its lock
func bookOf(p *pool) (applied, looked entries) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return maps.Clone(p.applied), maps.Clone(p.looked)
}

// Names of the servers, sorted
func namesOf[T any](servers map[string]T) []string {
	return slices.Sorted(maps.Keys(servers))
}

// Writes the value under the key as a user does, failing the test when the write is refused
func writeSetting(t *testing.T, cfg *config.Config, key string, value any) {
	t.Helper()
	if err := cfg.Change(key, value); err != nil {
		t.Fatal(err)
	}
}

// Saves a server named two that names the unset value too, failing the test when it is refused
func addTwo(t *testing.T, m *Manager, cfg *config.Config) {
	t.Helper()
	if issues, err := m.Save(cfg, "two", map[string]any{"command": "run", "args": "--token ${MCP_RELOAD_UNSET}"}); err != nil || len(issues) > 0 {
		t.Fatalf("saving two: %v %v", issues, err)
	}
}

// TestDriftedTellsGoneFreshAndMoved checks the comparison of what was applied with the settings as they read now, against upstream's
// reconcile_mcp_servers_with_config: a server no longer there is gone, one not applied is fresh, one whose rendered settings differ
// anywhere inside them moved, and each list is sorted. A change only under the keys of upstream's view policy is one a running server
// takes up as it runs, any other is not. Only enabled servers count, and the user is told each list that holds a name.
func TestDriftedTellsGoneFreshAndMoved(t *testing.T) {
	applied := entries{
		"a": {"command": "run"},
		"b": {"command": "run", "args": "--same"},
		"d": {"url": "https://d.test/mcp", "headers": map[string]any{"X-Key": "one"}},
		"c": {"command": "run", "env": map[string]any{"TOKEN": "old"}},
	}
	now := entries{
		"b": {"command": "run", "args": "--same"},
		"c": {"command": "run", "env": map[string]any{"TOKEN": "new"}},
		"d": {"url": "https://d.test/mcp", "headers": map[string]any{"X-Key": "two"}},
		"f": {"command": "fresh"},
		"e": {"command": "fresh"},
	}
	gone, fresh, moved := drifted(applied, now)
	if !slices.Equal(gone, []string{"a"}) || !slices.Equal(fresh, []string{"e", "f"}) || !slices.Equal(moved, []string{"c", "d"}) {
		t.Fatalf("the change reads as gone %v, fresh %v, moved %v", gone, fresh, moved)
	}
	if got, want := appliedText(gone, fresh, moved[:1], moved[1:]),
		"MCP server settings changed and were applied. Added: e, f. Removed: a. Connected again: c. Updated: d."; got != want {
		t.Errorf("the user is told %q, want %q", got, want)
	}
	if got, want := appliedText(nil, []string{"x"}, nil, nil), "MCP server settings changed and were applied. Added: x."; got != want {
		t.Errorf("an added server alone is told as %q, want %q", got, want)
	}
	// What the agent sees of a server and how its calls run change as it runs, how it is reached or started does not
	was := map[string]any{"command": "run", "args": "--a", "trust": "full", mcpconfig.Filter: map[string]any{"include": []any{"x"}}}
	for _, c := range []struct {
		key    string
		value  any
		policy bool
	}{
		{"trust", "untrusted", true},
		{mcpconfig.Filter, map[string]any{"exclude": []any{"y"}}, true},
		{"timeout", 30, true},
		{"tool_costs", map[string]any{"x": map[string]any{"credits": 1.0}}, true},
		{"supports_parallel_tool_calls", true, true},
		{"runs_code", true, true},
		{"args", "--b", false},
		{"env", map[string]any{"A": "b"}, false},
		{mcpconfig.Sampling, map[string]any{"enabled": false}, false},
	} {
		now := maps.Clone(was)
		now[c.key] = c.value
		if got := policyOnly(was, now); got != c.policy {
			t.Errorf("a change of %s reads as one a running server takes up: %v", c.key, got)
		}
	}
	if gone, fresh, moved := drifted(nil, now); len(gone) != 0 || !slices.Equal(fresh, []string{"b", "c", "d", "e", "f"}) || len(moved) != 0 {
		t.Errorf("against nothing applied, the change reads as gone %v, fresh %v, moved %v", gone, fresh, moved)
	}
	if gone, fresh, moved := drifted(now, now); len(gone)+len(fresh)+len(moved) != 0 || !alike(now, now) || alike(applied, now) {
		t.Errorf("the same settings read as gone %v, fresh %v, moved %v", gone, fresh, moved)
	}
	specs := map[string]*spec{
		"on":  {Name: "on", Enabled: true, rendered: map[string]any{"command": "run"}},
		"off": {Name: "off", rendered: map[string]any{"command": "run"}},
	}
	if got := entriesOf(specs); len(got) != 1 || !got.holds(specs["on"]) || got.holds(specs["off"]) {
		t.Errorf("the specs give the entries %v", got)
	}
}

// TestAwaitingHoldsAnAddedServerWhileOff checks the discovery of a profile while tools.mcp.auto_reload is off: the first one takes every
// enabled server up as applied, a server added or changed since then waits while the one that did not change connects, and turning the
// switch on lets every server connect with its settings as they read now.
func TestAwaitingHoldsAnAddedServerWhileOff(t *testing.T) {
	m, cfg, p, _ := reloading(t, reloadSettings)
	if got := namesOf(p.awaiting()); !slices.Equal(got, []string{"one", "three"}) {
		t.Fatalf("before anything ran, the servers %v connect", got)
	}
	applied, _ := bookOf(p)
	if got := namesOf(applied); !slices.Equal(got, []string{"one", "three"}) {
		t.Fatalf("the first discovery applied %v", got)
	}
	addTwo(t, m, cfg)
	writeSetting(t, cfg, "tools.mcp.servers.three.trust", TrustUntrusted)
	if got := namesOf(p.awaiting()); !slices.Equal(got, []string{"one"}) {
		t.Fatalf("with an added and a changed server waiting, the servers %v connect", got)
	}
	if again, _ := bookOf(p); !alike(again, applied) {
		t.Fatalf("a discovery while the switch is off applied %v", namesOf(again))
	}
	writeSetting(t, cfg, mcpconfig.AutoReload, true)
	if got := namesOf(p.awaiting()); !slices.Equal(got, []string{"one", "three", "two"}) {
		t.Fatalf("with the switch on, the servers %v connect", got)
	}
}

// TestFollowedSaysOnceWhileOff checks a change of the servers settings while tools.mcp.auto_reload is off, against upstream's
// _check_config_mcp_changes: nothing is told before anything was applied, each change is told once however often the settings are looked
// at, nothing moves, and settings that read as applied again leave nothing waiting, so the next change is told again.
func TestFollowedSaysOnceWhileOff(t *testing.T) {
	m, cfg, p, heard := reloading(t, reloadSettings)
	writeSetting(t, cfg, "tools.mcp.servers.three.trust", TrustUntrusted)
	p.followed()
	if lines := heard.all(); len(lines) != 0 {
		t.Fatalf("before anything was applied, the user is told %q", lines)
	}
	p.awaiting()
	applied, _ := bookOf(p)
	p.followed()
	if lines := heard.all(); len(lines) != 0 {
		t.Fatalf("with the settings as applied, the user is told %q", lines)
	}
	writeSetting(t, cfg, "tools.mcp.servers.one.trust", TrustUntrusted)
	p.followed()
	p.followed()
	if lines := heard.all(); !slices.Equal(lines, []string{waitText}) {
		t.Fatalf("after one change, the user is told %q", lines)
	}
	addTwo(t, m, cfg)
	p.followed()
	p.followed()
	if lines := heard.all(); !slices.Equal(lines, []string{waitText, waitText}) {
		t.Fatalf("after a second change, the user is told %q", lines)
	}
	again, looked := bookOf(p)
	p.mu.Lock()
	servers, run := len(p.servers), p.run
	p.mu.Unlock()
	if !alike(again, applied) || looked == nil || servers != 0 || run != nil {
		t.Fatalf("a change that waits applied %v with %d servers and a discovery %v", namesOf(again), servers, run)
	}
	if err := m.Enable(cfg, "two", false); err != nil {
		t.Fatal(err)
	}
	writeSetting(t, cfg, "tools.mcp.servers.one.trust", nil)
	p.followed()
	if _, looked := bookOf(p); looked != nil || len(heard.all()) != 2 {
		t.Fatalf("with the settings as applied again, %v waits and the user is told %q", namesOf(looked), heard.all())
	}
	writeSetting(t, cfg, "tools.mcp.servers.one.trust", TrustUntrusted)
	p.followed()
	if lines := heard.all(); len(lines) != 3 || lines[2] != waitText {
		t.Fatalf("after the settings were as applied, a change is told as %q", lines)
	}
}

// TestFollowedAppliesWhenSwitchedOn checks that turning tools.mcp.auto_reload on is a change that applies what waited, against upstream's
// reconcile_mcp_servers_with_config: the server turned off stops, the one added connects, the one whose command changed stops and connects
// again with its new settings, its cooldown cleared, the running one whose trust changed takes it up as it runs, and the user is told
// which. The following look finds nothing more to tell.
func TestFollowedAppliesWhenSwitchedOn(t *testing.T) {
	text := "tools:\n  mcp:\n    auto_reload: false\n    servers:\n" +
		"      one:\n        command: run\n        args: --token ${MCP_RELOAD_UNSET}\n" +
		"      three:\n        command: run\n        args: --token ${MCP_RELOAD_UNSET}\n" +
		"      four:\n        command: run\n        args: --token ${MCP_RELOAD_UNSET}\n" +
		"      shipped:\n        enabled: false\n"
	m, cfg, p, heard := reloading(t, text)
	p.awaiting()
	p.mu.Lock()
	for _, name := range []string{"one", "three", "four"} {
		p.servers[name] = newServer(p, &spec{Name: name})
	}
	running := p.servers["four"]
	p.cooldown["three"], p.strikes["three"] = time.Now().Add(time.Hour), 2
	p.mu.Unlock()
	addTwo(t, m, cfg)
	writeSetting(t, cfg, "tools.mcp.servers.three.args", "--token ${MCP_RELOAD_UNSET} --again")
	writeSetting(t, cfg, "tools.mcp.servers.four.trust", TrustUntrusted)
	if err := m.Enable(cfg, "one", false); err != nil {
		t.Fatal(err)
	}
	p.followed()
	writeSetting(t, cfg, mcpconfig.AutoReload, true)
	p.followed()
	want := []string{waitText,
		"MCP server settings changed and were applied. Added: two. Removed: one. Connected again: three. Updated: four."}
	if lines := heard.all(); !slices.Equal(lines, want) {
		t.Fatalf("the user is told %q, want %q", lines, want)
	}
	p.mu.Lock()
	run := p.run
	p.mu.Unlock()
	if run == nil {
		t.Fatal("no discovery connects the servers the change added and changed")
	}
	<-run.done
	now := entriesOf(p.specs())
	p.mu.Lock()
	servers, failures, connecting := maps.Clone(p.servers), maps.Clone(p.failures), maps.Clone(p.connecting)
	_, cooling := p.cooldown["three"]
	strikes, applied, looked := p.strikes["three"], p.applied, p.looked
	p.mu.Unlock()
	if !slices.Equal(namesOf(servers), []string{"four"}) || servers["four"] != running || running.currentSpec().Trust != TrustUntrusted {
		t.Errorf("the servers %v run, four with the trust %q", namesOf(servers), running.currentSpec().Trust)
	}
	// Each server the change added or changed in how it starts is refused for the value its settings name, a failure the drop had cleared,
	// so each was tried once more and is no longer connecting
	for _, name := range []string{"two", "three"} {
		if !strings.Contains(failures[name], "MCP_RELOAD_UNSET") || connecting[name] {
			t.Errorf("%s was tried with the failure %q, connecting %v", name, failures[name], connecting[name])
		}
	}
	if failures["one"] != "" || failures["four"] != "" || cooling || strikes != 0 {
		t.Errorf("one failed with %q, four with %q, and three keeps its cooldown %v after %d strikes", failures["one"], failures["four"],
			cooling, strikes)
	}
	if !alike(applied, now) || looked != nil || !slices.Equal(namesOf(applied), []string{"four", "three", "two"}) {
		t.Errorf("the pool applied %v and keeps %v waiting", namesOf(applied), namesOf(looked))
	}
	p.followed()
	if lines := heard.all(); len(lines) != 2 {
		t.Errorf("with every change applied, the user is told %q", lines)
	}
}

// TestCloseForgetsWhatWasApplied checks what /reload-mcp and Reconnect rest on: closing the pool forgets what was applied and what waits,
// nothing is followed until a discovery applies the settings again, and that discovery applies every server as the settings read then,
// changes that waited among them, with the switch still off.
func TestCloseForgetsWhatWasApplied(t *testing.T) {
	_, cfg, p, heard := reloading(t, reloadSettings)
	p.awaiting()
	writeSetting(t, cfg, "tools.mcp.servers.three.trust", TrustUntrusted)
	p.followed()
	if applied, looked := bookOf(p); applied == nil || looked == nil {
		t.Fatalf("before the close, %v is applied and %v waits", namesOf(applied), namesOf(looked))
	}
	p.close()
	if applied, looked := bookOf(p); applied != nil || looked != nil {
		t.Fatalf("after the close, %v is applied and %v waits", namesOf(applied), namesOf(looked))
	}
	writeSetting(t, cfg, "tools.mcp.servers.one.trust", TrustUntrusted)
	p.followed()
	if lines := heard.all(); len(lines) != 1 {
		t.Fatalf("with nothing applied, the user is told %q", lines)
	}
	if got := namesOf(p.awaiting()); !slices.Equal(got, []string{"one", "three"}) {
		t.Fatalf("after the close, the servers %v connect", got)
	}
	now := entriesOf(p.specs())
	if applied, _ := bookOf(p); !alike(applied, now) || !applied.holds(p.specs()["three"]) {
		t.Fatalf("after the close, the discovery applied %v", namesOf(applied))
	}
}

// TestDropForgetsWhatWasApplied checks a server the user removes while tools.mcp.auto_reload is off: it stops at once, with what was
// applied of it, so its removal is no change that waits and nothing is told.
func TestDropForgetsWhatWasApplied(t *testing.T) {
	m, cfg, p, heard := reloading(t, reloadSettings)
	p.awaiting()
	p.mu.Lock()
	p.servers["one"] = newServer(p, &spec{Name: "one"})
	p.mu.Unlock()
	if removed, err := m.Remove(cfg, "one"); err != nil || !removed {
		t.Fatalf("removing one: %v %v", removed, err)
	}
	p.followed()
	applied, looked := bookOf(p)
	p.mu.Lock()
	_, running := p.servers["one"]
	p.mu.Unlock()
	if lines := heard.all(); len(lines) != 0 || looked != nil || running {
		t.Fatalf("after one was removed, the user is told %q, %v waits and it runs: %v", lines, namesOf(looked), running)
	}
	if !slices.Equal(namesOf(applied), []string{"three"}) {
		t.Fatalf("after one was removed, %v is applied", namesOf(applied))
	}
}

// TestRevivedKeepsTheSettingsInUseWhileOff checks the settings a parked server is tried again with: while tools.mcp.auto_reload is off and
// its settings changed, those it ran with; with the switch on, those that read now, kept as applied so nothing waits; and none for a server
// turned off or gone from the settings.
func TestRevivedKeepsTheSettingsInUseWhileOff(t *testing.T) {
	m, cfg, p, heard := reloading(t, reloadSettings)
	p.awaiting()
	running := p.specs()["three"]
	writeSetting(t, cfg, "tools.mcp.servers.three.trust", TrustUntrusted)
	if s, ok := p.revived("three", running); !ok || s != running {
		t.Fatalf("while the switch is off, three is tried again with %+v, %v", s, ok)
	}
	writeSetting(t, cfg, mcpconfig.AutoReload, true)
	s, ok := p.revived("three", running)
	if !ok || s == running || s.Trust != TrustUntrusted {
		t.Fatalf("with the switch on, three is tried again with %+v, %v", s, ok)
	}
	if applied, _ := bookOf(p); !applied.holds(s) {
		t.Fatalf("three tried again with its new settings is applied as %v", applied["three"])
	}
	p.followed()
	if lines := heard.all(); len(lines) != 0 {
		t.Fatalf("with three applied as it was tried again, the user is told %q", lines)
	}
	if err := m.Enable(cfg, "one", false); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"one", "absent"} {
		if s, ok := p.revived(name, running); ok {
			t.Errorf("%s is tried again with %+v", name, s)
		}
	}
}

// TestWorkspaceKeepsWhatWasApplied checks the first session that asks for the servers after they were applied in the profile's own
// folder: a ${workspaceFolder} in a server's settings reads in the session's folder from then on, which is no change of them, while a
// change that waited keeps waiting and is not told again.
func TestWorkspaceKeepsWhatWasApplied(t *testing.T) {
	text := "tools:\n  mcp:\n    auto_reload: false\n    servers:\n" +
		"      here:\n        command: run\n        args: --root ${workspaceFolder} --token ${MCP_RELOAD_UNSET}\n" +
		"      there:\n        command: run\n        args: --root ${workspaceFolder} --token ${MCP_RELOAD_UNSET}\n" +
		"      shipped:\n        enabled: false\n"
	_, cfg, p, heard := reloading(t, text)
	p.awaiting()
	writeSetting(t, cfg, "tools.mcp.servers.there.trust", TrustUntrusted)
	p.followed()
	work := t.TempDir()
	p.settle(work)
	specs := p.specs()
	if p.workspaceDir() != work || !strings.Contains(fmt.Sprint(specs["here"].rendered["args"]), work) {
		t.Fatalf("the servers read in %s, here as %v", p.workspaceDir(), specs["here"].rendered["args"])
	}
	if applied, _ := bookOf(p); !applied.holds(specs["here"]) || applied.holds(specs["there"]) {
		t.Fatalf("in the session's folder, the pool applied %v", applied)
	}
	if got := namesOf(p.awaiting()); !slices.Equal(got, []string{"here"}) {
		t.Fatalf("in the session's folder, the servers %v connect", got)
	}
	p.followed()
	if lines := heard.all(); len(lines) != 1 {
		t.Fatalf("in the session's folder, the user is told %q", lines)
	}
}
