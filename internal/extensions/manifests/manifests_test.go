package manifests

import (
	"reflect"
	"regexp"
	"strings"
	"testing"
)

// Types of a manifest as the host reads them, the custom ones by the shapes the host gives them; texts is what the host reads as one word
// or a list of them, named apart from the package's own function words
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

// A table of manifests and what each is told, each finding at its level and line
func TestManifestFindings(t *testing.T) {
	for _, f := range checked(t, good) {
		if f.Level != Noted {
			t.Errorf("the good manifest is told %+v", f)
		}
	}
	cases := []struct {
		name, text string
		level      Level
		line       int
		says       string
	}{
		{"not YAML", "name: clock\n  bad: x\n", Refused, 2, "It is not YAML icebath can read: line 2: mapping values are not allowed"},
		{"no mapping", "- a\n", Refused, 0, "holds no mapping of keys"},
		{"no name", "title: X\n", Refused, 1, "The manifest has no name"},
		{"a name it can't have", "name: My Clock\n", Refused, 1, "The name My Clock can't be used"},
		{"unknown key", "name: clock\nruntme: wasm\n", Warned, 2, "The manifest has the key runtme, which icebath does not read, so it is left out. Did you mean runtime?"},
		{"unknown nested key", "name: clock\ngrants:\n  netw: [a.example]\n", Warned, 3, "Grants has the key netw, which icebath does not read, so it is left out. Did you mean net?"},
		{"wrong kind", "name: clock\nentry: {a: b}\n", Refused, 2, "Entry must be text or a list, not a mapping."},
		{"no list", "name: clock\nsettings: zone\n", Refused, 2, "Settings must be a list, not text."},
		{"format", "format: 2\nname: clock\n", Refused, 1, "The manifest is of format 2, and this icebath reads 1 at most."},
		{"runtime", "name: clock\nruntime: python\nentry: main.py\n", Refused, 2, "It runs as python. icebath runs extensions as a program or a wasm module."},
		{"no entry", "name: clock\nruntime: program\n", Refused, 1, "It runs as program but has no entry naming what starts it."},
		{"two modules", "name: clock\nruntime: wasm\nentry: [a.wasm, b.wasm]\n", Refused, 3, "It runs as wasm, which takes one entry"},
		{"entry outside", "name: clock\nruntime: program\nentry: ../run\n", Refused, 3, "Its entry ../run must be a file inside its folder."},
		{"entry taken as wasm", "name: clock\nentry: clock.wasm\n", Noted, 2, "It names no runtime, so its entry clock.wasm runs as a wasm module."},
		{"memory", "name: clock\nruntime: wasm\nentry: a.wasm\nlimits:\n  memory_mb: 8\n", Refused, 5, "limits.memory_mb is 8. It must be a number from 16 to 4096."},
		{"tools without code", "name: clock\nadds:\n  tools: [now]\n", Refused, 3, "It says it adds tools or hooks but has no code to run them."},
		{"newer icebath", "name: clock\nicebath: '>=9.0'\n", Refused, 2, "It needs icebath 9.0, newer than this one, 1.4.0."},
		{"icebath range", "name: clock\nicebath: '>=1.0, <2'\n", Warned, 2, "icebath reads the version it needs as one version, or >= one"},
		{"no version", "name: clock\n", Warned, 1, "It has no version"},
		{"odd version", "name: clock\nversion: soon\n", Warned, 2, "The version soon is no version icebath compares"},
		{"no description", "name: clock\n", Warned, 1, "It has no description"},
		{"skills outside", "name: clock\nskills: ../shared\n", Refused, 2, "Skills names ../shared, which must be inside its folder."},
		{"command without prompt", "name: clock\ncommands:\n  - {name: now}\n", Refused, 3, "The command now has no prompt to send."},
		{"command twice", "name: clock\ncommands:\n  - {name: now, about: a, prompt: p}\n  - {name: now, about: a, prompt: q}\n", Warned, 4, "The command now is given twice"},
		{"slot kind", "name: clock\njobs:\n  - name: wake\n    schedule: '{when}'\n    prompt: Wake\n    slots:\n      - {name: when, kind: date}\n",
			Refused, 7, "The slot when of the job wake is of the kind date, which is none of time, enum, text or weekdays."},
		{"slot not filled", "name: clock\njobs:\n  - {name: wake, schedule: '{when}', prompt: Wake}\n", Warned, 3, "The job wake names {when} in its schedule or prompt, which none of its slots fills."},
		{"reserved setting", "name: clock\nsettings:\n  - {key: enabled, about: On.}\n", Refused, 3, "The setting enabled can't be used."},
		{"unknown type", "name: clock\nsettings:\n  - {key: tint, type: colour, about: The tint.}\n", Warned, 3, "The setting tint is of the type colour, which icebath does not know"},
		{"default of another kind", "name: clock\nsettings:\n  - {key: loud, type: toggle, default: very, about: Loud.}\n", Warned, 3, "The default of the setting loud is no true or false"},
		{"split of no list", "name: clock\nsettings:\n  - {key: zone, type: text, split: lines, about: The zone.}\n", Warned, 3, "The setting zone says how it splits, which only a list does."},
		{"unknown split", "name: clock\nsettings:\n  - {key: zones, type: list, split: tabs, about: The zones.}\n", Warned, 3, "The setting zones splits as tabs, which icebath does not know, so it splits into words. It takes words, names, lines or arguments."},
		{"copy", "name: clock\nsettings:\n  - {key: zone, title: The zone its clock starts in on its first day, about: Where its time is.}\n", Warned, 3,
			"The copy of the setting zone: its title is 45 characters long, over 28."},
		{"copy words", "name: clock\nsettings:\n  - {key: zone, title: Zone, about: Where its time is.}\n", Warned, 3, "its about holds the word its."},
		{"kind no build takes", "name: clock\ngrants:\n  kinds: [memroy]\n", Warned, 3, "It grants the kind memroy, which this icebath has none of, so the grant reaches nothing. Did you mean memory?"},
		{"request no build answers", "name: clock\ngrants:\n  requests: [mail]\n", Warned, 3, "It grants the request mail, which this icebath has none of"},
		{"no whole path", "name: clock\ngrants:\n  read: [notes]\n", Warned, 3, "It grants read of notes, which is no whole path"},
		{"every file", "name: clock\ngrants:\n  write: ['~']\n", Warned, 3, "It grants write of ~, every file there"},
		{"every host", "name: clock\ngrants:\n  net: '*'\n", Warned, 3, "It grants every host of the web"},
		{"no host", "name: clock\ngrants:\n  net: [https://api.example.com/v1]\n", Warned, 3, "which is no host name"},
		{"variable in lower case", "name: clock\nneeds: [api_key]\n", Warned, 2, "It names the variable api_key, which is not in capitals"},
		{"no variable", "name: clock\noptional:\n  - name: 1KEY\n", Refused, 3, "It names 1KEY as a variable, which can't be the name of one."},
		{"server with nothing", "name: clock\nservers:\n  db: {args: [x]}\n", Warned, 3, "The MCP server db names neither a command nor a url"},
		{"server over http", "name: clock\nservers:\n  db: {url: 'http://db.example'}\n", Noted, 3, "The MCP server db is reached over plain http"},
		{"works with no extension", "name: clock\nworks: [Calendar App]\n", Warned, 2, "It works with Calendar App, which is no name of an extension."},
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
			t.Errorf("%s: want %q at line %d (level %d), told %+v", c.name, c.says, c.line, c.level, told)
		}
	}
}

func TestCopyAndNearest(t *testing.T) {
	if problems := Copy("Zone", "Where the clock starts.", "", "Clock"); len(problems) != 0 {
		t.Errorf("good copy told %v", problems)
	}
	problems := Copy("Clock zone", "", "No period", "Clock")
	for _, want := range []string{"its title repeats the title of the extension.", "it says nothing of what it does under about.",
		"its help does not end with a period or a question mark."} {
		if !strings.Contains(strings.Join(problems, "\n"), want) {
			t.Errorf("want %q in %v", want, problems)
		}
	}
	if got := OptionCopy("Paris", "The city."); len(got) != 1 || !strings.Contains(got[0], "ends with a period") {
		t.Errorf("option copy %v", got)
	}
	for word, want := range map[string]string{"runtme": "runtime", "grnts": "grants", "settings": "settings", "zzzzzz": ""} {
		if got := Nearest(word, []string{"runtime", "grants", "settings"}); got != want {
			t.Errorf("nearest of %s is %q, want %q", word, got, want)
		}
	}
}
