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
		// The text renaming comes to, the rendered text before it with these replaced, in order
		from, into []string
	}{
		"keeps its place, its comments and its references": {
			text: "# my servers\nnet:\n  servers:\n    # the first\n    one: # runs here\n      command: run\n      url: ${NET_URL}\n" +
				"    # the second\n    two:\n      command: go\n",
			path: []string{"net", "servers", "one"}, to: "three", from: []string{"    one:"}, into: []string{"    three:"},
		},
		"keeps its anchor, the aliases of it still standing for it": {
			text: "net:\n  servers:\n    one: &base\n      command: run\n    two: *base\n",
			path: []string{"net", "servers", "one"}, to: "three", from: []string{"    one: &base"}, into: []string{"    three: &base"},
		},
		"spells a name anew where names ignore case": {
			text: "net:\n  headers:\n    # who calls\n    Authorization: Bearer ${TOKEN}\n    Accept: text/plain\n",
			path: []string{"net", "headers", "Authorization"}, to: "authorization", caseless: true,
			from: []string{"    Authorization: Bearer"}, into: []string{"    authorization: Bearer"},
		},
		"quotes a name that would read as another kind": {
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
					t.Fatalf("the text before holds no %q:\n%s", tc.from[i], before)
				}
				want = strings.Replace(want, tc.from[i], tc.into[i], 1)
			}
			if string(after) != want {
				t.Fatalf("renamed, the text reads\n%s\nrather than\n%s", after, want)
			}
			// Every comment the person wrote is there still
			for line := range strings.SplitSeq(tc.text, "\n") {
				if _, comment, ok := strings.Cut(line, "# "); ok && !strings.Contains(string(after), comment) {
					t.Fatalf("renamed, the text lost the comment %q:\n%s", comment, after)
				}
			}
			// What it reads as afterwards is what it read as before, under the new name
			_, settings, err := parse(after)
			if err != nil {
				t.Fatal(err)
			}
			_, was, _ := parse(before)
			parent := tc.path[:len(tc.path)-1]
			old, _ := lookup(was, keyPathOf(tc.path))
			now, _ := lookup(settings, keyPathOf(append(append([]string{}, parent...), tc.to)))
			if !equal(old, now) {
				t.Fatalf("the entry held %v and holds %v", old, now)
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
		t.Fatalf("renamed over another entry: %v", err)
	}
	// Where names ignore case, a name another entry spells otherwise is taken too
	_, err = rename(content(&doc), keyPathOf([]string{"net", "servers", "one"}), "TWO", true)
	if _, taken := errors.AsType[*takenError](err); !taken {
		t.Fatalf("renamed over another entry in another case: %v", err)
	}
	if renamed, err := rename(content(&doc), keyPathOf([]string{"net", "servers", "none"}), "three", false); renamed || err != nil {
		t.Fatalf("renamed an entry that is not there: %v %v", renamed, err)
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
		t.Fatalf("the servers hold %v:\n%s", held, after)
	}
}

// Path of the names, each answering only as it is written
func keyPathOf(parts []string) keyPath {
	var path keyPath
	for _, part := range parts {
		path.add(part, exact)
	}
	return path
}
