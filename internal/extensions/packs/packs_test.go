package packs

import (
	"reflect"
	"strings"
	"testing"
)

var (
	pinA = strings.Repeat("a", 40)
	pinB = strings.Repeat("b", 40)
)

func TestPackReadWhole(t *testing.T) {
	text := string(byteOrderMark) + "name: voice-pack\ndescription: Speaks\nauthor: {name: Hyper, email: h@example.org}\nversion: 1.0.0\n" +
		"plugins:\n" +
		"  - repo: owner/tts-plugin\n    ref: " + strings.ToUpper(pinA) + "\n" +
		"  - name: index-plugin\n    version: " + pinB + "\n" +
		"  - source: github:owner/mono\n    ref: " + pinA + "\n    subdir: /plugins/relay/\n" +
		"config:\n  tts-plugin:\n    voice: nova\n    speed: 2\n    rules: [{name: r1}]\n" +
		"skills: [official/devops/docker, official/devops/docker, mine/notes]\n"
	pack, err := Read([]byte(text), "voice.yaml")
	if err != nil {
		t.Fatal(err)
	}
	if pack.Name != "voice-pack" || pack.Description != "Speaks" || pack.Author != "Hyper, h@example.org" || pack.Version != "1.0.0" {
		t.Fatalf("metadata %+v", pack)
	}
	want := []Entry{{Repo: "owner/tts-plugin", Ref: pinA}, {Name: "index-plugin", Ref: pinB},
		{Repo: "owner/mono", Subdir: "plugins/relay", Ref: pinA}}
	if !reflect.DeepEqual(pack.Extensions, want) {
		t.Fatalf("extensions %+v", pack.Extensions)
	}
	if pack.Extensions[0].Address() != "https://github.com/owner/tts-plugin" || pack.Extensions[1].Address() != "" ||
		pack.Extensions[2].Shown() != "owner/mono#plugins/relay" || pack.Extensions[1].Shown() != "index-plugin" {
		t.Fatalf("addresses %+v", pack.Extensions)
	}
	seed, ok := pack.Seed("tts-plugin")
	if !ok || !reflect.DeepEqual(seed.Keys, []string{"voice", "speed", "rules"}) || seed.Values["voice"] != "nova" || seed.Values["speed"] != 2 {
		t.Fatalf("seed %+v", seed)
	}
	if !reflect.DeepEqual(pack.Skills, []string{"official/devops/docker", "mine/notes"}) {
		t.Fatalf("skills %v", pack.Skills)
	}
	nested, err := Read([]byte("pack: {name: nested, version: '2.0'}\nplugins:\n  - {name: x, ref: '"+pinA+"'}\n"), "")
	if err != nil || nested.Name != "nested" || nested.Version != "2.0" {
		t.Fatalf("nested %+v %v", nested, err)
	}
}

// Every refusal of a pack, in words that name the line and what to do
func TestPackRefusals(t *testing.T) {
	entry := "plugins:\n  - {repo: o/r, ref: " + pinA + "}\n"
	cases := []struct {
		name, text, says string
	}{
		{"no mapping", "- a\n- b\n", "Line 1: The pack p.yaml is no mapping of keys"},
		{"not YAML", "name: [\n", "is not YAML icebath can read"},
		{"empty", "", "The pack p.yaml is empty"},
		{"no name", entry, "Line 1: The pack p.yaml has no name"},
		{"no plugins", "name: p\n", "lists no extension"},
		{"empty plugins", "name: p\nplugins: []\n", "Line 2: The pack p.yaml lists no extension under plugins"},
		{"plugins no list", "name: p\nplugins: {repo: o/r}\n", "Plugins of the pack p.yaml must be a list"},
		{"unknown key", "name: p\ncolour: red\n" + entry, "Line 2: The pack p.yaml has the key colour at its top, which no pack takes there"},
		{"unknown key of an entry", "name: p\nplugins:\n  - {repo: o/r, ref: " + pinA + ", branch: main}\n",
			"has the key branch in the extension o/r, which no pack takes there"},
		{"unknown key of pack", "pack: {name: p, colour: red}\n" + entry, "has the key colour under pack, which no pack takes there"},
		{"meta no mapping", "pack: [p]\n" + entry, "The pack p.yaml must hold a mapping of keys under pack."},
		{"entry no mapping", "name: p\nplugins:\n  - just-a-name\n", "The extension number 1 of the pack p.yaml must be a mapping"},
		{"entry with nothing", "name: p\nplugins:\n  - {ref: " + pinA + "}\n", "has neither a name nor a repo"},
		{"branch pin", "name: p\nplugins:\n  - {repo: owner/repo, ref: main}\n", "The extension owner/repo of the pack p.yaml is pinned to main, which is no commit"},
		{"tag pin", "name: p\nplugins:\n  - {name: x, version: v1.2.0}\n", "pinned to v1.2.0, which is no commit"},
		{"short pin", "name: p\nplugins:\n  - {repo: o/r, ref: " + pinA[:39] + "}\n", "which is no commit"},
		{"long pin", "name: p\nplugins:\n  - {repo: o/r, ref: " + pinA + "a}\n", "which is no commit"},
		{"no pin", "name: p\nplugins:\n  - {repo: o/r}\n", "is pinned to nothing"},
		{"both repo and source", "name: p\nplugins:\n  - {repo: o/r, source: o/s, ref: " + pinA + "}\n", "gives both repo and source"},
		{"empty subdir", "name: p\nplugins:\n  - {repo: o/r, ref: " + pinA + ", subdir: /}\n", "names no folder under subdir"},
		{"subdir of a name", "name: p\nplugins:\n  - {name: x, ref: " + pinA + ", subdir: a}\n", "names a folder under subdir but no repository"},
		{"seed no mapping", "name: p\n" + entry + "config:\n  tts: loud\n", "must be a mapping of their keys to values"},
		{"seed key no text", "name: p\n" + entry + "config:\n  tts:\n    1: x\n", "have a key 1 that is not text"},
		{"reserved grant", "name: p\n" + entry + "config:\n  tts:\n    granted_capabilities: [tools]\n", "sets granted_capabilities of tts, which is reserved"},
		{"reserved allow", "name: p\n" + entry + "config:\n  tts:\n    profiles: [{allow_tool_override: true}]\n", "sets profiles.allow_tool_override of tts, which is reserved"},
		{"reserved enabled", "name: p\n" + entry + "config:\n  tts:\n    enabled: true\n", "sets enabled of tts, which is reserved"},
		{"secret key", "name: p\n" + entry + "config:\n  tts:\n    api_key: x\n", "sets api_key of tts, whose name says it holds a secret"},
		{"secret key below", "name: p\n" + entry + "config:\n  tts:\n    settings: {MY_TOKEN: x}\n", "sets settings.MY_TOKEN of tts, whose name says it holds a secret"},
		{"secret value", "name: p\n" + entry + "config:\n  tts:\n    voice: ghp_abcdefghij0123456789\n", "seeds voice of tts with what reads as a secret"},
		{"secret value in an address", "name: p\n" + entry + "config:\n  db:\n    hosts: ['postgres://app:hunter2@db.example.com/app']\n", "seeds hosts of db with what reads as a secret"},
		{"skills no list", "name: p\n" + entry + "skills: docker\n", "Skills of the pack p.yaml must be a list"},
		{"key given twice", "name: p\nname: q\n" + entry, "Line 2: The pack p.yaml gives name twice at its top."},
	}
	for _, c := range cases {
		_, err := Read([]byte(c.text), "p.yaml")
		if err == nil || !strings.Contains(err.Error(), c.says) {
			t.Errorf("%s: want %q, got %v", c.name, c.says, err)
		}
	}
	for _, key := range []string{"api_key", "MY_TOKEN", "password", "auth_header", "private_key", "passwd"} {
		if Forbidden(key, false) != "secret" {
			t.Errorf("%s is no secret-shaped key", key)
		}
	}
	for _, key := range []string{"granted_capabilities", "capabilities_consent", "allow_anything"} {
		if Forbidden(key, false) != "reserved" {
			t.Errorf("%s is not reserved", key)
		}
	}
	if Forbidden("enabled", false) != "" || Forbidden("voice", true) != "" {
		t.Error("an own word below the top or a plain key is refused")
	}
}

func TestPackBounds(t *testing.T) {
	big := append([]byte("name: p\n#"), []byte(strings.Repeat("x", MaxBytes))...)
	if _, err := Read(big, "big.yaml"); err == nil || !strings.Contains(err.Error(), "The pack big.yaml is larger than 1 MB, the most a pack may be.") {
		t.Fatalf("oversized: %v", err)
	}
	if _, err := Read([]byte("name: p\xff\n"), "bad.yaml"); err == nil || !strings.Contains(err.Error(), "bytes that are not UTF-8") {
		t.Fatalf("not UTF-8: %v", err)
	}
}

func TestPackStripAndWrite(t *testing.T) {
	values := map[string]any{"voice": "nova", "api_key": "sk-ant-x", "enabled": true,
		"smtp":  map[string]any{"host": "mail.example", "password": "hunter2", "token_url": "https://x"},
		"rules": []any{map[string]any{"name": "r1", "auth_token": "t"}, "ghp_abcdefghij0123456789"}}
	kept, left := Strip(values)
	want := map[string]any{"voice": "nova", "smtp": map[string]any{"host": "mail.example"}, "rules": []any{map[string]any{"name": "r1"}}}
	if !reflect.DeepEqual(kept, want) {
		t.Fatalf("kept %v", kept)
	}
	if !reflect.DeepEqual(left, []string{"api_key", "enabled", "rules.auth_token", "rules", "smtp.password", "smtp.token_url"}) {
		t.Fatalf("left %v", left)
	}
	pack := &Pack{Name: "exported", Description: "From a profile", Version: "1.0.0",
		Extensions: []Entry{{Name: "clock", Ref: pinA}, {Repo: Repository("https://github.com/owner/mono.git"), Subdir: "relay", Ref: pinB}},
		Seeds:      []Seed{{Extension: "clock", Keys: []string{"zone", "rules"}, Values: map[string]any{"zone": "UTC", "rules": []any{"a"}}}},
		Skills:     []string{"official/devops/docker"}}
	text, err := Write(pack, []string{"local-hack: copied from a folder of this computer, which no pack can fetch"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(string(text), "# Left out: local-hack: copied from a folder of this computer") {
		t.Fatalf("comment missing:\n%s", text)
	}
	back, err := Read(text, "exported")
	if err != nil {
		t.Fatalf("%v\n%s", err, text)
	}
	if !reflect.DeepEqual(back, pack) {
		t.Fatalf("round trip\n%+v\n%+v\n%s", back, pack, text)
	}
}
