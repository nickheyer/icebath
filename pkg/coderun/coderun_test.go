package coderun

import (
	"slices"
	"strings"
	"testing"
)

// session constructs a Tool slice from known definitions and per-tool state overrides ("off", "left", "lacks:...").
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

// offered returns names of tools that are enabled, ready, included, and not withheld.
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
		{name: "terminal enabled offers all code tools", tools: every,
			offered: every},
		{name: "terminal disabled withholds code tools", tools: every, states: map[string]string{"terminal": "off"},
			offered: []string{"browser_cdp", "read_file"}, why: Why{Group: "terminal", Off: true},
			person: "Runs agent-generated code and requires the terminal, but the terminal is disabled.",
			model: "'browser_exec' executes agent-written code, so it is unavailable because the terminal is disabled in this session. " +
				"The tool was NOT invoked. Do not retry it. Ask the user to enable the terminal if needed, or continue without it."},
		{name: "terminal missing prerequisite withholds code tools", tools: every,
			states:  map[string]string{"terminal": "lacks:it needs Docker running"},
			offered: []string{"browser_cdp", "read_file"}, why: Why{Group: "terminal", Lacks: "it needs Docker running"},
			person: "Runs agent-generated code and requires the terminal, but the terminal cannot run. It needs Docker running.",
			model: "'browser_exec' executes agent-written code, so it is unavailable because the terminal cannot run in this session. " +
				"The tool was NOT invoked. Do not retry it. It needs Docker running. Ask the user to configure the terminal if needed, " +
				"or continue without it."},
		{name: "terminal excluded from toolset withholds code tools", tools: every,
			states:  map[string]string{"terminal": "left"},
			offered: []string{"browser_cdp", "read_file"}, why: Why{Group: "terminal", Left: true},
			person: "Runs agent-generated code and requires the terminal, but the terminal is excluded.",
			model: "'browser_exec' executes agent-written code, so it is unavailable because the terminal is excluded in this session. " +
				"The tool was NOT invoked. Do not retry it. Continue without it."},
		{name: "all code tools disabled withholds nothing", tools: every,
			states:  map[string]string{"terminal": "off", "process_manage": "off", "execute_code": "off", "browser_exec": "off", "verify_project": "off"},
			offered: []string{"browser_cdp", "read_file"}},
		{name: "code tool missing prerequisite is not listed as withheld", tools: every,
			states:  map[string]string{"terminal": "off", "execute_code": "lacks:it needs Python", "verify_project": "off"},
			offered: []string{"browser_cdp", "read_file"}, why: Why{Group: "terminal", Off: true}},
		{name: "single disabled code tool leaves others offered", tools: every,
			states:  map[string]string{"browser_exec": "off"},
			offered: []string{"terminal", "process_manage", "execute_code", "verify_project", "browser_cdp", "read_file"}},
		{name: "no command tool withholds code tools", tools: []string{"execute_code", "browser_exec", "read_file"},
			offered: []string{"read_file"}, why: Why{},
			person: "Runs agent-generated code and requires a command-execution tool, but none is available.",
			model: "'browser_exec' executes agent-written code, so it is unavailable because no command-execution tool is available in this session. " +
				"The tool was NOT invoked. Do not retry it. Continue without it."},
		{name: "second command tool enabled leaves code tools offered", tools: append(slices.Clone(every), "remote_shell"),
			states: map[string]string{"terminal": "off"}, offered: append(slices.Clone(every[1:]), "remote_shell")},
		{name: "first enabled command tool prerequisite is reported",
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
					t.Fatalf("nothing withheld, but why = %+v", why)
				}
				return
			}
			if why != c.why {
				t.Fatalf("why = %+v, want %+v", why, c.why)
			}
			if c.person != "" && why.Person() != c.person {
				t.Fatalf("Person() = %q, want %q", why.Person(), c.person)
			}
			if c.model != "" && why.Model("browser_exec") != c.model {
				t.Fatalf("Model() = %q, want %q", why.Model("browser_exec"), c.model)
			}
		})
	}
}
