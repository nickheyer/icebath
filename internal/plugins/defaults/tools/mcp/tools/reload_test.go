package tools

import (
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	mcpconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/mcp/config"
)

// reloadSettings defines two servers with auto_reload disabled and an unset variable so connection attempts fail deterministically, plus a disabled bundled server.
const reloadSettings = "tools:\n  mcp:\n    auto_reload: false\n    servers:\n" +
	"      one:\n        command: run\n        args: --token ${MCP_RELOAD_UNSET}\n" +
	"      three:\n        command: run\n        args: --token ${MCP_RELOAD_UNSET}\n" +
	"      shipped:\n        enabled: false\n"

// toldLines records notifications sent via Servers.say in order.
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

// reloading creates a test Servers with captured notifications and disables automatic config watching so tests invoke followed explicitly.
func reloading(t *testing.T, text string) (*Servers, *config.Config, *pool, *toldLines) {
	t.Helper()
	t.Setenv("MCP_RELOAD_UNSET", "")
	m, cfg, _ := managed(t, text)
	heard := &toldLines{}
	m.say = heard.say
	m.followOnce.Do(func() {})
	return m, cfg, m.pool(cfg), heard
}

// bookOf snapshots p.applied and p.looked under p.mu.
func bookOf(p *pool) (applied, looked entries) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return maps.Clone(p.applied), maps.Clone(p.looked)
}

// namesOf returns the sorted server map keys.
func namesOf[T any](servers map[string]T) []string {
	return slices.Sorted(maps.Keys(servers))
}

// writeSetting writes key=value through config.Change and fails the test on error.
func writeSetting(t *testing.T, cfg *config.Config, key string, value any) {
	t.Helper()
	if err := cfg.Change(key, value); err != nil {
		t.Fatal(err)
	}
}

// addTwo saves a test server named "two" referencing an unset variable.
func addTwo(t *testing.T, m *Servers, cfg *config.Config) {
	t.Helper()
	if issues, err := m.Save(cfg, "two", map[string]any{"command": "run", "args": "--token ${MCP_RELOAD_UNSET}"}); err != nil || len(issues) > 0 {
		t.Fatalf("saving two: %v %v", issues, err)
	}
}

// TestDriftedTellsGoneFreshAndMoved verifies server diffing, sorted change categories, policy-only classification, and notification formatting.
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
		t.Fatalf("drifted = gone:%v fresh:%v moved:%v", gone, fresh, moved)
	}
	if got, want := appliedText(gone, fresh, moved[:1], moved[1:]),
		"MCP server settings changed and were applied. Added: e, f. Removed: a. Connected again: c. Updated: d."; got != want {
		t.Errorf("appliedText = %q, want %q", got, want)
	}
	if got, want := appliedText(nil, []string{"x"}, nil, nil), "MCP server settings changed and were applied. Added: x."; got != want {
		t.Errorf("single-added appliedText = %q, want %q", got, want)
	}
	// Policy changes apply without reconnecting, while launch/transport changes require reconnection.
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
			t.Errorf("policyOnly(%s) = %v, want %v", c.key, got, c.policy)
		}
	}
	if gone, fresh, moved := drifted(nil, now); len(gone) != 0 || !slices.Equal(fresh, []string{"b", "c", "d", "e", "f"}) || len(moved) != 0 {
		t.Errorf("drifted(nil, now) = gone:%v fresh:%v moved:%v", gone, fresh, moved)
	}
	if gone, fresh, moved := drifted(now, now); len(gone)+len(fresh)+len(moved) != 0 || !alike(now, now) || alike(applied, now) {
		t.Errorf("identical drifted = gone:%v fresh:%v moved:%v", gone, fresh, moved)
	}
	specs := map[string]*spec{
		"on":  {Name: "on", Enabled: true, rendered: map[string]any{"command": "run"}},
		"off": {Name: "off", rendered: map[string]any{"command": "run"}},
	}
	if got := entriesOf(specs); len(got) != 1 || !got.holds(specs["on"]) || got.holds(specs["off"]) {
		t.Errorf("entriesOf = %v", got)
	}
}

// TestAwaitingHoldsAnAddedServerWhileOff verifies that pending additions and changes wait while auto_reload is disabled.
func TestAwaitingHoldsAnAddedServerWhileOff(t *testing.T) {
	m, cfg, p, _ := reloading(t, reloadSettings)
	if got := namesOf(p.awaiting()); !slices.Equal(got, []string{"one", "three"}) {
		t.Fatalf("initial awaiting = %v", got)
	}
	applied, _ := bookOf(p)
	if got := namesOf(applied); !slices.Equal(got, []string{"one", "three"}) {
		t.Fatalf("initial applied = %v", got)
	}
	addTwo(t, m, cfg)
	writeSetting(t, cfg, "tools.mcp.servers.three.trust", TrustUntrusted)
	if got := namesOf(p.awaiting()); !slices.Equal(got, []string{"one"}) {
		t.Fatalf("awaiting with pending changes = %v", got)
	}
	if again, _ := bookOf(p); !alike(again, applied) {
		t.Fatalf("applied changed while auto_reload=false: %v", namesOf(again))
	}
	writeSetting(t, cfg, mcpconfig.AutoReload, true)
	if got := namesOf(p.awaiting()); !slices.Equal(got, []string{"one", "three", "two"}) {
		t.Fatalf("awaiting with auto_reload=true = %v", got)
	}
}

// TestFollowedSaysOnceWhileOff verifies deduplicated pending-change notifications while auto_reload is disabled.
func TestFollowedSaysOnceWhileOff(t *testing.T) {
	m, cfg, p, heard := reloading(t, reloadSettings)
	writeSetting(t, cfg, "tools.mcp.servers.three.trust", TrustUntrusted)
	p.followed()
	if lines := heard.all(); len(lines) != 0 {
		t.Fatalf("notified before initial discovery: %q", lines)
	}
	p.awaiting()
	applied, _ := bookOf(p)
	p.followed()
	if lines := heard.all(); len(lines) != 0 {
		t.Fatalf("notified with no changes: %q", lines)
	}
	writeSetting(t, cfg, "tools.mcp.servers.one.trust", TrustUntrusted)
	p.followed()
	p.followed()
	if lines := heard.all(); !slices.Equal(lines, []string{waitText}) {
		t.Fatalf("notifications after first change = %q", lines)
	}
	addTwo(t, m, cfg)
	p.followed()
	p.followed()
	if lines := heard.all(); !slices.Equal(lines, []string{waitText, waitText}) {
		t.Fatalf("notifications after second change = %q", lines)
	}
	again, looked := bookOf(p)
	p.mu.Lock()
	servers, run := len(p.servers), p.run
	p.mu.Unlock()
	if !alike(again, applied) || looked == nil || servers != 0 || run != nil {
		t.Fatalf("pending change mutated state: applied=%v servers=%d run=%v", namesOf(again), servers, run)
	}
	if err := m.Enable(cfg, "two", false); err != nil {
		t.Fatal(err)
	}
	writeSetting(t, cfg, "tools.mcp.servers.one.trust", nil)
	p.followed()
	if _, looked := bookOf(p); looked != nil || len(heard.all()) != 2 {
		t.Fatalf("reverted config left looked=%v notifications=%q", namesOf(looked), heard.all())
	}
	writeSetting(t, cfg, "tools.mcp.servers.one.trust", TrustUntrusted)
	p.followed()
	if lines := heard.all(); len(lines) != 3 || lines[2] != waitText {
		t.Fatalf("notifications after re-applying change = %q", lines)
	}
}

// TestFollowedAppliesWhenSwitchedOn verifies that enabling auto_reload applies pending additions, removals, reconnects, and policy updates.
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
		t.Fatalf("notifications = %q, want %q", lines, want)
	}
	p.mu.Lock()
	run := p.run
	p.mu.Unlock()
	if run == nil {
		t.Fatal("expected discovery pass for added and reconnected servers")
	}
	<-run.done
	now := entriesOf(p.specs())
	p.mu.Lock()
	servers, failures, connecting := maps.Clone(p.servers), maps.Clone(p.failures), maps.Clone(p.connecting)
	_, cooling := p.cooldown["three"]
	strikes, applied, looked := p.strikes["three"], p.applied, p.looked
	p.mu.Unlock()
	if !slices.Equal(namesOf(servers), []string{"four"}) || servers["four"] != running || running.currentSpec().Trust != TrustUntrusted {
		t.Errorf("running servers=%v, four trust=%q", namesOf(servers), running.currentSpec().Trust)
	}
	// Added and reconnected servers should have been retried and failed on the unset variable.
	for _, name := range []string{"two", "three"} {
		if !strings.Contains(failures[name], "MCP_RELOAD_UNSET") || connecting[name] {
			t.Errorf("%s failure=%q connecting=%v", name, failures[name], connecting[name])
		}
	}
	if failures["one"] != "" || failures["four"] != "" || cooling || strikes != 0 {
		t.Errorf("failures=(%q,%q) three cooling=%v strikes=%d", failures["one"], failures["four"], cooling, strikes)
	}
	if !alike(applied, now) || looked != nil || !slices.Equal(namesOf(applied), []string{"four", "three", "two"}) {
		t.Errorf("applied=%v looked=%v", namesOf(applied), namesOf(looked))
	}
	p.followed()
	if lines := heard.all(); len(lines) != 2 {
		t.Errorf("unexpected extra notifications: %q", lines)
	}
}

// TestCloseForgetsWhatWasApplied verifies that pool.close clears applied and pending state so the next discovery loads fresh settings.
func TestCloseForgetsWhatWasApplied(t *testing.T) {
	_, cfg, p, heard := reloading(t, reloadSettings)
	p.awaiting()
	writeSetting(t, cfg, "tools.mcp.servers.three.trust", TrustUntrusted)
	p.followed()
	if applied, looked := bookOf(p); applied == nil || looked == nil {
		t.Fatalf("before close: applied=%v looked=%v", namesOf(applied), namesOf(looked))
	}
	p.close()
	if applied, looked := bookOf(p); applied != nil || looked != nil {
		t.Fatalf("after close: applied=%v looked=%v", namesOf(applied), namesOf(looked))
	}
	writeSetting(t, cfg, "tools.mcp.servers.one.trust", TrustUntrusted)
	p.followed()
	if lines := heard.all(); len(lines) != 1 {
		t.Fatalf("unexpected notification when applied is nil: %q", lines)
	}
	if got := namesOf(p.awaiting()); !slices.Equal(got, []string{"one", "three"}) {
		t.Fatalf("after close awaiting = %v", got)
	}
	now := entriesOf(p.specs())
	if applied, _ := bookOf(p); !alike(applied, now) || !applied.holds(p.specs()["three"]) {
		t.Fatalf("after close applied = %v", namesOf(applied))
	}
}

// TestDropForgetsWhatWasApplied verifies that Remove stops the server and clears its applied state immediately even when auto_reload is off.
func TestDropForgetsWhatWasApplied(t *testing.T) {
	m, cfg, p, heard := reloading(t, reloadSettings)
	p.awaiting()
	p.mu.Lock()
	p.servers["one"] = newServer(p, &spec{Name: "one"})
	p.mu.Unlock()
	if removed, err := m.Remove(cfg, "one"); err != nil || !removed {
		t.Fatalf("Remove(one) = %v, %v", removed, err)
	}
	p.followed()
	applied, looked := bookOf(p)
	p.mu.Lock()
	_, running := p.servers["one"]
	p.mu.Unlock()
	if lines := heard.all(); len(lines) != 0 || looked != nil || running {
		t.Fatalf("after removal: notifications=%q looked=%v running=%v", lines, namesOf(looked), running)
	}
	if !slices.Equal(namesOf(applied), []string{"three"}) {
		t.Fatalf("after removal applied = %v", namesOf(applied))
	}
}

// TestRevivedKeepsTheSettingsInUseWhileOff verifies revived spec selection across auto_reload settings and disabled/removed servers.
func TestRevivedKeepsTheSettingsInUseWhileOff(t *testing.T) {
	m, cfg, p, heard := reloading(t, reloadSettings)
	p.awaiting()
	running := p.specs()["three"]
	writeSetting(t, cfg, "tools.mcp.servers.three.trust", TrustUntrusted)
	if s, ok := p.revived("three", running); !ok || s != running {
		t.Fatalf("auto_reload=false revived = %+v, %v", s, ok)
	}
	writeSetting(t, cfg, mcpconfig.AutoReload, true)
	s, ok := p.revived("three", running)
	if !ok || s == running || s.Trust != TrustUntrusted {
		t.Fatalf("auto_reload=true revived = %+v, %v", s, ok)
	}
	if applied, _ := bookOf(p); !applied.holds(s) {
		t.Fatalf("revived spec not recorded in applied: %v", applied["three"])
	}
	p.followed()
	if lines := heard.all(); len(lines) != 0 {
		t.Fatalf("unexpected notification after revive: %q", lines)
	}
	if err := m.Enable(cfg, "one", false); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"one", "absent"} {
		if s, ok := p.revived(name, running); ok {
			t.Errorf("revived(%s) = %+v, want false", name, s)
		}
	}
}

// TestWorkspaceKeepsWhatWasApplied verifies that pinning the workspace folder rebases matching applied specs without dismissing pending changes.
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
		t.Fatalf("workspaceDir=%s here.args=%v", p.workspaceDir(), specs["here"].rendered["args"])
	}
	if applied, _ := bookOf(p); !applied.holds(specs["here"]) || applied.holds(specs["there"]) {
		t.Fatalf("rebased applied = %v", applied)
	}
	if got := namesOf(p.awaiting()); !slices.Equal(got, []string{"here"}) {
		t.Fatalf("awaiting after workspace rebase = %v", got)
	}
	p.followed()
	if lines := heard.all(); len(lines) != 1 {
		t.Fatalf("notifications after workspace rebase = %q", lines)
	}
}
