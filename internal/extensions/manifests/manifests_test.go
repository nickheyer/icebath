package manifests

import (
	"reflect"
	"regexp"
	"strings"
	"testing"
)

// Test schema mirroring host manifest structs. texts accepts either a single string or a list of strings.
type (
	texts   []string
	person  string
	choice  struct{}
	envSpec struct {
		Name   string `yaml:"name"`
		About  string `yaml:"about"`
		URL    string `yaml:"url"`
		Secret *bool  `yaml:"secret"`
	}
	manifest struct {
		Format      int       `yaml:"format"`
		Name        string    `yaml:"name"`
		Title       string    `yaml:"title"`
		Version     string    `yaml:"version"`
		Description string    `yaml:"description"`
		Author      person    `yaml:"author"`
		Icebath     string    `yaml:"icebath"`
		Works       texts     `yaml:"works"`
		Runtime     string    `yaml:"runtime"`
		Entry       texts     `yaml:"entry"`
		Needs       []envSpec `yaml:"needs"`
		Optional    []envSpec `yaml:"optional"`
		Settings    []struct {
			Key     string   `yaml:"key"`
			Title   string   `yaml:"title"`
			About   string   `yaml:"about"`
			Help    string   `yaml:"help"`
			Type    string   `yaml:"type"`
			Default any      `yaml:"default"`
			Options []choice `yaml:"options"`
			Env     texts    `yaml:"env"`
			Split   string   `yaml:"split"`
		} `yaml:"settings"`
		Skills   texts `yaml:"skills"`
		Commands []struct {
			Name   string `yaml:"name"`
			About  string `yaml:"about"`
			Prompt string `yaml:"prompt"`
		} `yaml:"commands"`
		Jobs []struct {
			Name     string `yaml:"name"`
			Schedule string `yaml:"schedule"`
			Prompt   string `yaml:"prompt"`
			Slots    []struct {
				Name string `yaml:"name"`
				Kind string `yaml:"kind"`
			} `yaml:"slots"`
		} `yaml:"jobs"`
		Servers map[string]struct {
			Command string            `yaml:"command"`
			Args    []string          `yaml:"args"`
			Env     map[string]string `yaml:"env"`
			URL     string            `yaml:"url"`
		} `yaml:"servers"`
		Grants struct {
			Read     texts `yaml:"read"`
			Write    texts `yaml:"write"`
			Net      texts `yaml:"net"`
			Env      texts `yaml:"env"`
			Kinds    texts `yaml:"kinds"`
			Requests texts `yaml:"requests"`
		} `yaml:"grants"`
		Limits struct {
			MemoryMB    int `yaml:"memory_mb"`
			CallSeconds int `yaml:"call_seconds"`
		} `yaml:"limits"`
		Adds struct {
			Tools texts `yaml:"tools"`
			Hooks texts `yaml:"hooks"`
		} `yaml:"adds"`
	}
)

var name = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,63}$`)

func checked(t *testing.T, text string) []Finding {
	t.Helper()
	text = strings.ReplaceAll(text, "\t", "  ")
	scalar := &Shape{Text: true}
	shape := ShapeOf(reflect.TypeFor[manifest](), map[reflect.Type]*Shape{
		reflect.TypeFor[texts]():   {Text: true, Items: scalar},
		reflect.TypeFor[person]():  {Text: true, Keys: map[string]*Shape{"name": scalar, "email": scalar, "url": scalar}},
		reflect.TypeFor[choice]():  {Text: true, Keys: map[string]*Shape{"value": scalar, "title": scalar, "about": scalar}},
		reflect.TypeFor[envSpec](): {Text: true, Keys: map[string]*Shape{"name": scalar, "about": scalar, "url": scalar, "secret": scalar}},
	})
	return Check("extension.yaml", []byte(text), shape, Rules{Format: 1, Name: name.MatchString, Runtimes: []string{"program", "wasm"},
		Slots: []string{"time", "enum", "text", "weekdays"}, Kinds: []string{"memory", "context", "provider", "chats"},
		Requests: []string{"tools", "messages", "models", "questions"}, Reserved: []string{"enabled", "images", "videos", "allowed"},
		Roots: []string{"$ICEBATH_HOME", "$EXTENSION_DIR", "$EXTENSION_DATA"}, Version: "1.4.0"})
}

const good = `name: clock
title: Clock
version: 1.2.0
description: Tells the time in places
runtime: wasm
entry: clock.wasm
needs: [CLOCK_API_KEY]
settings:
	- key: zone
	  title: Zone
	  about: The zone it starts in
	  type: text
	  default: UTC
	  options: [UTC, {value: Europe/Paris, title: Paris}]
commands:
	- {name: now, about: Says the time, prompt: "What time is it in $ARGUMENTS?"}
grants:
	net: [api.time.example, "*.example.org"]
	read: [$EXTENSION_DATA/zones]
	kinds: [chats]
	requests: [questions]
adds:
	tools: [time_now]
`

// Verify finding text, severity level, and source line across manifest validation cases.
func TestManifestFindings(t *testing.T) {
	for _, f := range checked(t, good) {
		if f.Level != Noted {
			t.Errorf("unexpected finding on good manifest: %+v", f)
		}
	}
	cases := []struct {
		name, text string
		level      Level
		line       int
		says       string
	}{
		{"not YAML", "name: clock\n  bad: x\n", Refused, 2, "Invalid YAML: line 2: mapping values are not allowed"},
		{"no mapping", "- a\n", Refused, 0, "must be a YAML mapping"},
		{"no name", "title: X\n", Refused, 1, "Manifest requires a name"},
		{"invalid name", "name: My Clock\n", Refused, 1, "Invalid name My Clock"},
		{"unknown key", "name: clock\nruntme: wasm\n", Warned, 2, "The manifest has unknown key runtme; ignored. Did you mean runtime?"},
		{"unknown nested key", "name: clock\ngrants:\n  netw: [a.example]\n", Warned, 3, "Grants has unknown key netw; ignored. Did you mean net?"},
		{"styles", "name: clock\nstyles: [styles/dusk.yaml]\n", Warned, 2, NoStyles},
		{"styles outside", "name: clock\nstyles: ../shared\n", Warned, 2, NoStyles},
		{"wrong kind", "name: clock\nentry: {a: b}\n", Refused, 2, "Entry must be text or a list, not a mapping."},
		{"no list", "name: clock\nsettings: zone\n", Refused, 2, "Settings must be a list, not text."},
		{"format", "format: 2\nname: clock\n", Refused, 1, "Manifest format 2 exceeds the maximum supported format 1."},
		{"runtime", "name: clock\nruntime: python\nentry: main.py\n", Refused, 2, "Unsupported runtime python; must be program or wasm."},
		{"no entry", "name: clock\nruntime: program\n", Refused, 1, "Runtime program requires an entry command or file."},
		{"two modules", "name: clock\nruntime: wasm\nentry: [a.wasm, b.wasm]\n", Refused, 3, "Runtime wasm accepts only a single entry"},
		{"entry outside", "name: clock\nruntime: program\nentry: ../run\n", Refused, 3, "Entry ../run must be a relative path inside the extension folder."},
		{"entry inferred as wasm", "name: clock\nentry: clock.wasm\n", Noted, 2, "No runtime specified; entry clock.wasm will run as a WebAssembly module."},
		{"memory", "name: clock\nruntime: wasm\nentry: a.wasm\nlimits:\n  memory_mb: 8\n", Refused, 5, "limits.memory_mb is 8; must be between 16 and 4096."},
		{"tools without code", "name: clock\nadds:\n  tools: [now]\n", Refused, 3, "Declares tools or hooks in adds, but no runtime or entry is configured to execute them."},
		{"newer icebath", "name: clock\nicebath: '>=9.0'\n", Refused, 2, "Requires icebath 9.0, which is newer than the current version 1.4.0."},
		{"icebath range", "name: clock\nicebath: '>=1.0, <2'\n", Warned, 2, "icebath constraint expects a single version or >= version"},
		{"no version", "name: clock\n", Warned, 1, "No version specified"},
		{"odd version", "name: clock\nversion: soon\n", Warned, 2, "Version soon is not comparable"},
		{"no description", "name: clock\n", Warned, 1, "No description specified"},
		{"skills outside", "name: clock\nskills: ../shared\n", Refused, 2, "Skills path ../shared must stay within the extension folder."},
		{"command without prompt", "name: clock\ncommands:\n  - {name: now}\n", Refused, 3, "Command now has no prompt."},
		{"command twice", "name: clock\ncommands:\n  - {name: now, about: a, prompt: p}\n  - {name: now, about: a, prompt: q}\n", Warned, 4, "Command now is declared more than once"},
		{"slot kind", "name: clock\njobs:\n  - name: wake\n    schedule: '{when}'\n    prompt: Wake\n    slots:\n      - {name: when, kind: date}\n",
			Refused, 7, "Slot when in job wake has invalid kind date; valid kinds are time, enum, text or weekdays."},
		{"slot undefined", "name: clock\njobs:\n  - {name: wake, schedule: '{when}', prompt: Wake}\n", Warned, 3, "Job wake references {when} in its schedule or prompt, which is not defined in slots."},
		{"reserved setting", "name: clock\nsettings:\n  - {key: enabled, about: On.}\n", Refused, 3, "Invalid setting key enabled"},
		{"unknown type", "name: clock\nsettings:\n  - {key: tint, type: colour, about: The tint.}\n", Warned, 3, "Setting tint has unknown type colour"},
		{"wrong default type", "name: clock\nsettings:\n  - {key: loud, type: toggle, default: very, about: Loud.}\n", Warned, 3, "Default for setting loud is not true or false"},
		{"split on non-list", "name: clock\nsettings:\n  - {key: zone, type: text, split: lines, about: The zone.}\n", Warned, 3, "Setting zone specifies split, which only applies to list settings."},
		{"unknown split", "name: clock\nsettings:\n  - {key: zones, type: list, split: tabs, about: The zones.}\n", Warned, 3, "Setting zones uses unknown split mode tabs; falling back to words. Valid modes: words, names, lines or arguments."},
		{"copy", "name: clock\nsettings:\n  - {key: zone, title: The zone its clock starts in on its first day, about: Where its time is.}\n", Warned, 3,
			"Text for setting zone: title is 45 characters long (max 28)."},
		{"copy words", "name: clock\nsettings:\n  - {key: zone, title: Zone, about: Where its time is.}\n", Warned, 3, "about contains the word its."},
		{"unknown kind", "name: clock\ngrants:\n  kinds: [memroy]\n", Warned, 3, "Unknown granted kind memroy; ignored. Did you mean memory?"},
		{"unknown request", "name: clock\ngrants:\n  requests: [mail]\n", Warned, 3, "Unknown granted request mail; ignored."},
		{"relative path", "name: clock\ngrants:\n  read: [notes]\n", Warned, 3, "Read grant notes is not an absolute path"},
		{"every file", "name: clock\ngrants:\n  write: ['~']\n", Warned, 3, "Write grant ~ allows access to all files there"},
		{"every host", "name: clock\ngrants:\n  net: '*'\n", Warned, 3, "Wildcard host grant (*) allows all web hosts"},
		{"invalid host", "name: clock\ngrants:\n  net: [https://api.example.com/v1]\n", Warned, 3, "Invalid host pattern"},
		{"lowercase variable", "name: clock\nneeds: [api_key]\n", Warned, 2, "Env var api_key should be uppercase"},
		{"invalid variable", "name: clock\noptional:\n  - name: 1KEY\n", Refused, 3, "Invalid env var name 1KEY"},
		{"server with nothing", "name: clock\nservers:\n  db: {args: [x]}\n", Warned, 3, "MCP server db has neither a command nor a url"},
		{"server over http", "name: clock\nservers:\n  db: {url: 'http://db.example'}\n", Noted, 3, "MCP server db uses plain http"},
		{"invalid works", "name: clock\nworks: [Calendar App]\n", Warned, 2, "works lists invalid extension name Calendar App."},
	}
	for _, c := range cases {
		found := false
		var told []Finding
		for _, f := range checked(t, c.text) {
			told = append(told, f)
			if f.Level == c.level && f.Line == c.line && strings.Contains(f.Text, c.says) && f.File == "extension.yaml" {
				found = true
			}
		}
		if !found {
			t.Errorf("%s: want %q at line %d (level %d), got %+v", c.name, c.says, c.line, c.level, told)
		}
	}
}

// Verify that the key styles at the top of a manifest, wherever its paths point, is warned about once with the sentence that extensions
// carry no styles and never refuses the manifest, and that styles nested elsewhere is an ordinary unknown key.
func TestStylesAreIgnored(t *testing.T) {
	for _, text := range []string{"name: clock\nstyles: [styles/dusk.yaml, ../shared/dawn.yaml, /etc/noon.yaml]\n", "name: clock\nstyles:\n"} {
		told := 0
		for _, f := range checked(t, text) {
			if f.Level == Refused {
				t.Errorf("%q: a manifest naming styles is refused: %+v", text, f)
			}
			if strings.Contains(strings.ToLower(f.Text), "style") {
				told++
				if f.Text != NoStyles || f.Level != Warned || f.Line != 2 {
					t.Errorf("%q: styles finding = %+v, want %q warned at line 2", text, f, NoStyles)
				}
			}
		}
		if told != 1 {
			t.Errorf("%q: %d findings about styles, want 1", text, told)
		}
	}
	for _, f := range checked(t, "name: clock\ngrants:\n  styles: [a]\n") {
		if f.Text == NoStyles {
			t.Errorf("a nested styles key got the top-level styles warning: %+v", f)
		}
	}
}

func TestCopyAndNearest(t *testing.T) {
	if problems := Copy("Zone", "Where the clock starts.", "", "Clock"); len(problems) != 0 {
		t.Errorf("unexpected copy problems: %v", problems)
	}
	problems := Copy("Clock zone", "", "No period", "Clock")
	for _, want := range []string{"title repeats the extension title.", "about text is missing.",
		"help must end with a period or question mark."} {
		if !strings.Contains(strings.Join(problems, "\n"), want) {
			t.Errorf("want %q in %v", want, problems)
		}
	}
	if got := OptionCopy("Paris", "The city."); len(got) != 1 || !strings.Contains(got[0], "must not end with a period") {
		t.Errorf("option copy %v", got)
	}
	for word, want := range map[string]string{"runtme": "runtime", "grnts": "grants", "settings": "settings", "zzzzzz": ""} {
		if got := Nearest(word, []string{"runtime", "grants", "settings"}); got != want {
			t.Errorf("Nearest(%q) = %q, want %q", word, got, want)
		}
	}
}
