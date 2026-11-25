package coderun

import (
	"slices"
	"strings"
	"testing"
)

// The tools of a session as the case has them: each by its name, on and able to run unless the case says off, what it lacks, or that the
// offer leaves it out
func session(states map[string]string, names ...string) []Tool {
	known := map[string]Tool{
		"terminal":       {Name: "terminal", Group: "Terminal", Commands: true},
		"process_manage": {Name: "process_manage", Group: "Terminal", Code: true},
		"execute_code":   {Name: "execute_code", Group: "Code execution", Code: true},
		"browser_exec":   {Name: "browser_exec", Group: "Browser", Code: true},
		"verify_project": {Name: "verify_project", Group: "Verify", Code: true},
		"browser_cdp":    {Name: "browser_cdp", Group: "Browser"},
		"read_file":      {Name: "read_file", Group: "Files"},
		"remote_shell":   {Name: "remote_shell", Group: "Remote", Commands: true},
	}
	out := make([]Tool, 0, len(names))
	for _, name := range names {
		tool := known[name]
		tool.On = true
		state := states[name]
		switch {
		case state == "off":
			tool.On = false
		case state == "left":
			tool.Left = true
		case strings.HasPrefix(state, "lacks:"):
			tool.Lacks = strings.TrimPrefix(state, "lacks:")
		}
		out = append(out, tool)
	}
	return out
}

// Tools a session is offered: those on, lacking nothing and not left out, but those held back
func offered(tools []Tool, held []int) []string {
	var out []string
	for i, tool := range tools {
		if tool.On && tool.Lacks == "" && !tool.Left && !slices.Contains(held, i) {
			out = append(out, tool.Name)
		}
	}
	return out
}

func TestWhichToolsAreOfferedForWhichSettings(t *testing.T) {
	every := []string{"terminal", "process_manage", "execute_code", "browser_exec", "verify_project", "browser_cdp", "read_file"}
	cases := []struct {
		name    string
		tools   []string
		states  map[string]string
		offered []string
		why     Why
		person  string
		model   string
	}{
		{name: "the terminal on: every tool that runs code is offered beside it", tools: every,
			offered: every},
		{name: "the terminal turned off: every tool that runs code goes with it", tools: every, states: map[string]string{"terminal": "off"},
			offered: []string{"browser_cdp", "read_file"}, why: Why{Group: "terminal", Off: true},
			person: "It runs code the agent writes, which is running commands by another name, so it is offered only while the terminal is, " +
				"and the terminal is off.",
			model: "'browser_exec' runs code you write, which is running commands by another name, and the terminal is off in this session, so " +
				"it is not offered either. The tool was NOT invoked. Don't retry it. If the task needs it, ask the user to turn the terminal on, " +
				"otherwise continue without it."},
		{name: "the terminal unable to run: the tools that run code are held back, saying what it lacks", tools: every,
			states:  map[string]string{"terminal": "lacks:it needs Docker running"},
			offered: []string{"browser_cdp", "read_file"}, why: Why{Group: "terminal", Lacks: "it needs Docker running"},
			person: "It runs code the agent writes, which is running commands by another name, so it is offered only while the terminal is, " +
				"and the terminal can't run. It needs Docker running.",
			model: "'browser_exec' runs code you write, which is running commands by another name, and the terminal can't run in this session, " +
				"so it is not offered either. The tool was NOT invoked. Don't retry it. It needs Docker running. If the task needs it, ask the " +
				"user to set the terminal up, otherwise continue without it."},
		{name: "the terminal left out of a subagent's toolsets: the tools that run code are left out too", tools: every,
			states:  map[string]string{"terminal": "left"},
			offered: []string{"browser_cdp", "read_file"}, why: Why{Group: "terminal", Left: true},
			person: "It runs code the agent writes, which is running commands by another name, so it is offered only while the terminal is, " +
				"and the terminal is not offered.",
			model: "'browser_exec' runs code you write, which is running commands by another name, and the terminal is not offered in this " +
				"session, so it is not offered either. The tool was NOT invoked. Don't retry it. Continue without it."},
		{name: "every tool that runs code turned off with the terminal: nothing is held back", tools: every,
			states:  map[string]string{"terminal": "off", "process_manage": "off", "execute_code": "off", "browser_exec": "off", "verify_project": "off"},
			offered: []string{"browser_cdp", "read_file"}},
		{name: "a tool that runs code and lacks something is not one held back: it can't run anyway", tools: every,
			states:  map[string]string{"terminal": "off", "execute_code": "lacks:it needs Python", "verify_project": "off"},
			offered: []string{"browser_cdp", "read_file"}, why: Why{Group: "terminal", Off: true}},
		{name: "the browser's code tool alone turned off: the rest stays beside the terminal", tools: every,
			states:  map[string]string{"browser_exec": "off"},
			offered: []string{"terminal", "process_manage", "execute_code", "verify_project", "browser_cdp", "read_file"}},
		{name: "nothing here runs commands: the tools that run code are not offered", tools: []string{"execute_code", "browser_exec", "read_file"},
			offered: []string{"read_file"}, why: Why{},
			person: "It runs code the agent writes, which is running commands by another name, and nothing here runs commands, so it is not offered.",
			model: "'browser_exec' runs code you write, which is running commands by another name, and nothing runs commands in this session, so " +
				"it is not offered either. The tool was NOT invoked. Don't retry it. Continue without it."},
		{name: "one of two tools that run commands on: the door stands open", tools: append(slices.Clone(every), "remote_shell"),
			states: map[string]string{"terminal": "off"}, offered: append(slices.Clone(every[1:]), "remote_shell")},
		{name: "one of two tools that run commands unable to run and the other off: what the first lacks is said",
			tools:  append(slices.Clone(every), "remote_shell"),
			states: map[string]string{"terminal": "off", "remote_shell": "lacks:the host is down"}, offered: []string{"browser_cdp", "read_file"},
			why: Why{Group: "terminal", Lacks: "the host is down"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			tools := session(c.states, c.tools...)
			held, why := Held(tools)
			if got := offered(tools, held); !slices.Equal(got, c.offered) {
				t.Fatalf("offered %v, want %v", got, c.offered)
			}
			if len(held) == 0 {
				if why != (Why{}) {
					t.Fatalf("nothing held back, and why says %+v", why)
				}
				return
			}
			if why != c.why {
				t.Fatalf("why %+v, want %+v", why, c.why)
			}
			if c.person != "" && why.Person() != c.person {
				t.Fatalf("a person reads %q, want %q", why.Person(), c.person)
			}
			if c.model != "" && why.Model("browser_exec") != c.model {
				t.Fatalf("the model reads %q, want %q", why.Model("browser_exec"), c.model)
			}
		})
	}
}
