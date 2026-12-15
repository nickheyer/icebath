package config

import (
	"errors"
	"strings"
	"testing"

	"go.yaml.in/yaml/v3"
)

func TestRenameInPlace(t *testing.T) {
	for name, tc := range map[string]struct {
		text     string
		path     []string
		to       string
		caseless bool
		// Substrings expected to change in order during rendering.
		from, into []string
	}{
		"preserves order, comments, and references": {
			text: "# my servers\nnet:\n  servers:\n    # the first\n    one: # runs here\n      command: run\n      url: ${NET_URL}\n" +
				"    # the second\n    two:\n      command: go\n",
			path: []string{"net", "servers", "one"}, to: "three", from: []string{"    one:"}, into: []string{"    three:"},
		},
		"preserves anchors for existing aliases": {
			text: "net:\n  servers:\n    one: &base\n      command: run\n    two: *base\n",
			path: []string{"net", "servers", "one"}, to: "three", from: []string{"    one: &base"}, into: []string{"    three: &base"},
		},
		"recases key in case-insensitive mapping": {
			text: "net:\n  headers:\n    # who calls\n    Authorization: Bearer ${TOKEN}\n    Accept: text/plain\n",
			path: []string{"net", "headers", "Authorization"}, to: "authorization", caseless: true,
			from: []string{"    Authorization: Bearer"}, into: []string{"    authorization: Bearer"},
		},
		"quotes numeric key name": {
			text: "net:\n  servers:\n    one:\n      command: run\n",
			path: []string{"net", "servers", "one"}, to: "123", from: []string{"    one:"}, into: []string{`    "123":`},
		},
	} {
		t.Run(name, func(t *testing.T) {
			var doc yaml.Node
			if err := yaml.Unmarshal([]byte(tc.text), &doc); err != nil {
				t.Fatal(err)
			}
			before, err := render(&doc, []byte(tc.text), false)
			if err != nil {
				t.Fatal(err)
			}
			var path keyPath
			for _, part := range tc.path {
				path.add(part, exact)
			}
			renamed, err := rename(content(&doc), path, tc.to, tc.caseless)
			if err != nil || !renamed {
				t.Fatalf("renamed %v: %v", renamed, err)
			}
			settle(&doc)
			after, err := render(&doc, []byte(tc.text), false)
			if err != nil {
				t.Fatal(err)
			}
			want := string(before)
			for i := range tc.from {
				if !strings.Contains(want, tc.from[i]) {
					t.Fatalf("missing %q in initial text:\n%s", tc.from[i], before)
				}
				want = strings.Replace(want, tc.from[i], tc.into[i], 1)
			}
			if string(after) != want {
				t.Fatalf("after rename:\n%s\nwant:\n%s", after, want)
			}
			// Preserve all existing comments.
			for line := range strings.SplitSeq(tc.text, "\n") {
				if _, comment, ok := strings.Cut(line, "# "); ok && !strings.Contains(string(after), comment) {
					t.Fatalf("lost comment %q after rename:\n%s", comment, after)
				}
			}
			// Decoded value matches under the new key.
			_, settings, err := parse(after)
			if err != nil {
				t.Fatal(err)
			}
			_, was, _ := parse(before)
			parent := tc.path[:len(tc.path)-1]
			old, _ := lookup(was, keyPathOf(tc.path))
			now, _ := lookup(settings, keyPathOf(append(append([]string{}, parent...), tc.to)))
			if !equal(old, now) {
				t.Fatalf("decoded value changed from %v to %v", old, now)
			}
		})
	}
}

func TestRenameRefusesATakenName(t *testing.T) {
	text := "net:\n  servers:\n    one:\n      command: run\n    two:\n      command: go\n"
	var doc yaml.Node
	if err := yaml.Unmarshal([]byte(text), &doc); err != nil {
		t.Fatal(err)
	}
	_, err := rename(content(&doc), keyPathOf([]string{"net", "servers", "one"}), "two", false)
	if _, taken := errors.AsType[*takenError](err); !taken {
		t.Fatalf("expected takenError for exact collision, got %v", err)
	}
	// Case-insensitive mappings also reject differing-case collisions.
	_, err = rename(content(&doc), keyPathOf([]string{"net", "servers", "one"}), "TWO", true)
	if _, taken := errors.AsType[*takenError](err); !taken {
		t.Fatalf("expected takenError for case-insensitive collision, got %v", err)
	}
	if renamed, err := rename(content(&doc), keyPathOf([]string{"net", "servers", "none"}), "three", false); renamed || err != nil {
		t.Fatalf("rename missing entry = (%v, %v), want (false, nil)", renamed, err)
	}
}

func TestRenameTakesANameThroughAMerge(t *testing.T) {
	text := "base: &base\n  one:\n    command: run\nnet:\n  servers:\n    <<: *base\n    two:\n      command: go\n"
	var doc yaml.Node
	if err := yaml.Unmarshal([]byte(text), &doc); err != nil {
		t.Fatal(err)
	}
	if renamed, err := rename(content(&doc), keyPathOf([]string{"net", "servers", "one"}), "three", false); !renamed || err != nil {
		t.Fatalf("renamed %v: %v", renamed, err)
	}
	settle(&doc)
	after, err := render(&doc, []byte(text), false)
	if err != nil {
		t.Fatal(err)
	}
	_, settings, err := parse(after)
	if err != nil {
		t.Fatal(err)
	}
	servers, _ := lookup(settings, keyPathOf([]string{"net", "servers"}))
	held, _ := servers.(map[string]any)
	if _, there := held["one"]; there || Dig(held, "three.command") != "run" || Dig(held, "two.command") != "go" {
		t.Fatalf("unexpected servers map %v:\n%s", held, after)
	}
}

// keyPathOf constructs an exact-match keyPath from parts.
func keyPathOf(parts []string) keyPath {
	var path keyPath
	for _, part := range parts {
		path.add(part, exact)
	}
	return path
}

func TestPlainKeysNamesAliasKeys(t *testing.T) {
	text := "n: &n port\nserver:\n  *n : 1 # keep this comment\n"
	var doc yaml.Node
	if err := yaml.Unmarshal([]byte(text), &doc); err != nil {
		t.Fatal(err)
	}
	root := content(&doc)
	PlainKeys(root)
	var server *yaml.Node
	for i := 0; i+1 < len(root.Content); i += 2 {
		if root.Content[i].Value == "server" {
			server = root.Content[i+1]
			break
		}
	}
	if server == nil || len(server.Content) < 2 {
		t.Fatal("missing server mapping")
	}
	key := server.Content[0]
	if key.Kind != yaml.ScalarNode || key.Value != "port" || key.Anchor != "" {
		t.Fatalf("key node = (kind=%v value=%q anchor=%q), want ScalarNode \"port\" without anchor",
			key.Kind, key.Value, key.Anchor)
	}
	encoded, err := render(&doc, []byte(text), false)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(encoded), "# keep this comment") {
		t.Fatalf("line comment lost after encoding:\n%s", encoded)
	}
}
