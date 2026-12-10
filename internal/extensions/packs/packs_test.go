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

// Verify pack validation errors include line numbers and clear reasons.
func TestPackRefusals(t *testing.T) {
	entry := "plugins:\n  - {repo: o/r, ref: " + pinA + "}\n"
	cases := []struct {
		name, text, says string
	}{
		{"no mapping", "- a\n- b\n", "Line 1: Pack p.yaml must be a YAML mapping"},
		{"not YAML", "name: [\n", "is not valid YAML"},
		{"empty", "", "Pack p.yaml is empty"},
		{"no name", entry, "Line 1: Pack p.yaml requires a name"},
		{"no plugins", "name: p\n", "has no extensions"},
		{"empty plugins", "name: p\nplugins: []\n", "Line 2: Pack p.yaml has an empty plugins list"},
		{"plugins not a list", "name: p\nplugins: {repo: o/r}\n", "plugins in pack p.yaml must be a list"},
		{"unknown key", "name: p\ncolour: red\n" + entry, "Line 2: Pack p.yaml has unknown key colour at top level; valid keys"},
		{"unknown entry key", "name: p\nplugins:\n  - {repo: o/r, ref: " + pinA + ", branch: main}\n",
			"has unknown key branch in extension o/r; valid keys"},
		{"unknown key of pack", "pack: {name: p, colour: red}\n" + entry, "has unknown key colour under pack; valid keys"},
		{"meta no mapping", "pack: [p]\n" + entry, "Pack p.yaml must contain a mapping under pack."},
		{"entry no mapping", "name: p\nplugins:\n  - just-a-name\n", "Extension number 1 in pack p.yaml must be a mapping"},
		{"entry with nothing", "name: p\nplugins:\n  - {ref: " + pinA + "}\n", "requires either a name or a repo"},
		{"branch pin", "name: p\nplugins:\n  - {repo: owner/repo, ref: main}\n", "Extension owner/repo in pack p.yaml pins ref main, which is not a 40-character commit hash"},
		{"tag pin", "name: p\nplugins:\n  - {name: x, version: v1.2.0}\n", "pins ref v1.2.0, which is not a 40-character commit hash"},
		{"short pin", "name: p\nplugins:\n  - {repo: o/r, ref: " + pinA[:39] + "}\n", "is not a 40-character commit hash"},
		{"long pin", "name: p\nplugins:\n  - {repo: o/r, ref: " + pinA + "a}\n", "is not a 40-character commit hash"},
		{"no pin", "name: p\nplugins:\n  - {repo: o/r}\n", "requires ref set to a full 40-character commit hash"},
		{"both repo and source", "name: p\nplugins:\n  - {repo: o/r, source: o/s, ref: " + pinA + "}\n", "specifies both repo and source"},
		{"empty subdir", "name: p\nplugins:\n  - {repo: o/r, ref: " + pinA + ", subdir: /}\n", "has an empty subdir"},
		{"subdir with a name", "name: p\nplugins:\n  - {name: x, ref: " + pinA + ", subdir: a}\n", "specifies subdir without a repository"},
		{"seed not a mapping", "name: p\n" + entry + "config:\n  tts: loud\n", "must map keys to values"},
		{"seed key no text", "name: p\n" + entry + "config:\n  tts:\n    1: x\n", "contain non-string key 1"},
		{"reserved grant", "name: p\n" + entry + "config:\n  tts:\n    granted_capabilities: [tools]\n", "cannot set reserved key granted_capabilities for tts"},
		{"reserved allow", "name: p\n" + entry + "config:\n  tts:\n    profiles: [{allow_tool_override: true}]\n", "cannot set reserved key profiles.allow_tool_override for tts"},
		{"reserved enabled", "name: p\n" + entry + "config:\n  tts:\n    enabled: true\n", "cannot set reserved key enabled for tts"},
		{"secret key", "name: p\n" + entry + "config:\n  tts:\n    api_key: x\n", "cannot set secret-named key api_key for tts"},
		{"secret key below", "name: p\n" + entry + "config:\n  tts:\n    settings: {MY_TOKEN: x}\n", "cannot set secret-named key settings.MY_TOKEN for tts"},
		{"secret value", "name: p\n" + entry + "config:\n  tts:\n    voice: ghp_abcdefghij0123456789\n", "cannot set voice for tts to a secret-like value"},
		{"secret value in URL", "name: p\n" + entry + "config:\n  db:\n    hosts: ['postgres://app:hunter2@db.example.com/app']\n", "cannot set hosts for db to a secret-like value"},
		{"skills not a list", "name: p\n" + entry + "skills: docker\n", "skills in pack p.yaml must be a list"},
		{"key given twice", "name: p\nname: q\n" + entry, "Line 2: Pack p.yaml specifies duplicate key name at top level."},
	}
	for _, c := range cases {
		_, err := Read([]byte(c.text), "p.yaml")
		if err == nil || !strings.Contains(err.Error(), c.says) {
			t.Errorf("%s: want %q, got %v", c.name, c.says, err)
		}
	}
	for _, key := range []string{"api_key", "MY_TOKEN", "password", "auth_header", "private_key", "passwd"} {
		if Forbidden(key, false) != "secret" {
			t.Errorf("%s is not treated as a secret-shaped key", key)
		}
	}
	for _, key := range []string{"granted_capabilities", "capabilities_consent", "allow_anything"} {
		if Forbidden(key, false) != "reserved" {
			t.Errorf("%s is not reserved", key)
		}
	}
	if Forbidden("enabled", false) != "" || Forbidden("voice", true) != "" {
		t.Error("expected top-level-only reserved word below top or plain key to be allowed")
	}
}

func TestPackBounds(t *testing.T) {
	big := append([]byte("name: p\n#"), []byte(strings.Repeat("x", MaxBytes))...)
	if _, err := Read(big, "big.yaml"); err == nil || !strings.Contains(err.Error(), "Pack big.yaml exceeds the 1 MB limit.") {
		t.Fatalf("oversized: %v", err)
	}
	if _, err := Read([]byte("name: p\xff\n"), "bad.yaml"); err == nil || !strings.Contains(err.Error(), "invalid UTF-8 bytes") {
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
	text, err := Write(pack, []string{"local-hack: copied from a local folder, which packs cannot fetch"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(string(text), "# Omitted: local-hack: copied from a local folder") {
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
