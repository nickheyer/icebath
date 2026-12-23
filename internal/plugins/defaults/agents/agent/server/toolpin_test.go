package server

import (
	"bytes"
	"strings"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/prompt"
	"github.com/lotekrelay/icebath/v2/internal/tools"
)

// A carried tool that acts on the user's computer is rendered again when that computer connects, changes or goes away, and every other
// carried definition keeps its bytes.
func TestCarriedDeviceToolsFollowTheUsersComputer(t *testing.T) {
	schema := func(about string) map[string]any {
		return map[string]any{"description": about, "parameters": map[string]any{"type": "object",
			"properties": map[string]any{"path": map[string]any{"type": "string"}}}}
	}
	reads := tools.Def{Name: "read_thing", Schema: schema("Read a thing."), Device: &tools.DeviceUse{}}
	screen := tools.Def{Name: "see_thing", Schema: schema("Look at the screen."), Device: &tools.DeviceUse{Screen: true}}
	plain := tools.Def{Name: "plain_thing", Schema: schema("Do a thing here.")}
	defs := map[string]tools.Def{reads.Name: reads, screen.Name: screen, plain.Name: plain}
	rendered := func(def tools.Def, env *tools.Env) pinTool {
		t.Helper()
		raw, ok := pinDefinition(def, env)
		if !ok {
			t.Fatalf("pinDefinition(%s) failed", def.Name)
		}
		return pinTool{name: def.Name, raw: raw}
	}
	shown := func(pinned []pinTool) string {
		var b strings.Builder
		for _, tool := range pinned {
			b.WriteString(tool.name + "=" + string(tool.raw) + "\n")
		}
		return b.String()
	}
	takes := func(tool pinTool) bool { return strings.Contains(string(tool.raw), `"`+prompt.DeviceArgument+`"`) }
	none := &tools.Env{}
	carried := []pinTool{rendered(reads, none), rendered(screen, none), rendered(plain, none)}
	for _, tool := range carried {
		if takes(tool) {
			t.Fatalf("%s takes the device parameter in a session with no computer", tool.name)
		}
	}
	kept := bytes.Clone(carried[2].raw)

	// A computer that connects brings the parameter to the tools that act on it, and to a screen tool only when it can drive its desktop.
	laptop := &tools.Env{Device: &prompt.Device{ID: "d1", OS: "linux", Host: "this server"}}
	connected := devicedPin(carried, map[string]pinTool{}, defs, laptop)
	if !takes(connected[0]) || takes(connected[1]) || takes(connected[2]) || !bytes.Equal(connected[2].raw, kept) {
		t.Fatalf("after a computer without a drivable desktop connected: %s", shown(connected))
	}
	desktop := &tools.Env{Device: &prompt.Device{ID: "d2", OS: "linux", Host: "this server", ComputerUse: true}}
	// A definition built this turn is taken as built.
	built := map[string]pinTool{screen.Name: rendered(screen, desktop)}
	switched := devicedPin(connected, built, defs, desktop)
	if !takes(switched[0]) || !takes(switched[1]) || !bytes.Equal(switched[1].raw, built[screen.Name].raw) || !bytes.Equal(switched[2].raw, kept) {
		t.Fatalf("after the session switched to a computer with a drivable desktop: %s", shown(switched))
	}
	if laptop.Device.Fingerprint() == desktop.Device.Fingerprint() || none.Device.Fingerprint() != "" {
		t.Fatalf("fingerprints do not tell the computers apart: %q, %q, %q", laptop.Device.Fingerprint(), desktop.Device.Fingerprint(),
			none.Device.Fingerprint())
	}

	// A computer that went away takes the parameter with it.
	gone := devicedPin(switched, map[string]pinTool{}, defs, none)
	for i, tool := range gone {
		if takes(tool) || !bytes.Equal(tool.raw, rendered(defs[tool.name], none).raw) {
			t.Fatalf("after the computer went away, tool %d (%s) = %s", i, tool.name, tool.raw)
		}
	}
}

// A tool the fold built for the first time waits while it is held and joins at the end of the carried list once it is not, and no
// carried definition moves or changes.
func TestAToolThatIsNotHeldJoinsTheCarriedList(t *testing.T) {
	carried := []pinTool{{name: "first_thing", raw: []byte(`{"n":1}`)}, {name: "second_thing", raw: []byte(`{"n":2}`)}}
	fresh := []pinTool{{name: "late_thing", raw: []byte(`{"n":3}`)}, {name: "second_thing", raw: []byte(`{"n":20}`)},
		{name: "first_thing", raw: []byte(`{"n":10}`)}}
	stays := func(string) bool { return true }
	names := func(pinned []pinTool) string {
		var b strings.Builder
		for _, tool := range pinned {
			b.WriteString(tool.name + "=" + string(tool.raw) + " ")
		}
		return b.String()
	}
	held := merge(carried, fresh, stays, map[string]bool{"first_thing": true, "second_thing": true, "late_thing": true})
	if got := names(held); got != `first_thing={"n":1} second_thing={"n":2} ` {
		t.Errorf("merge with the new tool held = %s, want the carried list untouched", got)
	}
	joined := merge(carried, fresh, stays, map[string]bool{"first_thing": true, "second_thing": true})
	if got := names(joined); got != `first_thing={"n":1} second_thing={"n":2} late_thing={"n":3} ` {
		t.Errorf("merge with the new tool not held = %s, want it appended after the carried list", got)
	}
}
