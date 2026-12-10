package home

import (
	"io/fs"
	"path/filepath"
	"strings"
	"testing"
)

// Verify home directory, permissions, ownership, and refusal messages across environment variable and fact combinations.
func TestTheHomeIsWorkedOutFromTheVariables(t *testing.T) {
	root := string(filepath.Separator)
	config, user, cwd := filepath.Join(root, "cfg"), filepath.Join(root, "users", "ann"), filepath.Join(root, "work")
	cases := []struct {
		name  string
		vars  map[string]string
		facts Facts
		// asRoot runs as UID 0; otherwise UID defaults to 1001 unless set in facts.
		asRoot bool
		// Expected root directory, pinned profile, suffix, and error substring.
		root, pinned, suffix, err string
		mode, made                fs.FileMode
		asked                     bool
		kept                      string
		uid, gid                  int
		by                        string
		// Expected substrings in refusal messages.
		refused []string
	}{
		{name: "default config directory and owner-only mode", root: filepath.Join(config, "icebath"),
			mode: 0o700, uid: -1, gid: -1},
		{name: "suffix appended to default directory", vars: map[string]string{SuffixVariable: "-beta"}, root: filepath.Join(config, "icebath-beta"),
			suffix: "-beta", mode: 0o700, uid: -1, gid: -1},
		{name: "suffix with path separator rejected", vars: map[string]string{SuffixVariable: "a/b"}, root: filepath.Join(config, "icebath"),
			mode: 0o700, uid: -1, gid: -1, refused: []string{SuffixVariable, "not allowed in directory names"}},
		{name: "suffix ending in dot rejected", vars: map[string]string{SuffixVariable: "-x."}, root: filepath.Join(config, "icebath"),
			mode: 0o700, uid: -1, gid: -1, refused: []string{"ends with a dot"}},
		{name: "whitespace-only suffix rejected", vars: map[string]string{SuffixVariable: "   "}, root: filepath.Join(config, "icebath"),
			mode: 0o700, uid: -1, gid: -1, refused: []string{"only spaces"}},
		{name: "overlong suffix rejected", vars: map[string]string{SuffixVariable: strings.Repeat("x", 49)},
			root: filepath.Join(config, "icebath"), mode: 0o700, uid: -1, gid: -1, refused: []string{"exceeds 48"}},
		{name: "suffix with control character rejected", vars: map[string]string{SuffixVariable: "-a\tb"}, root: filepath.Join(config, "icebath"),
			mode: 0o700, uid: -1, gid: -1, refused: []string{"control or invalid"}},
		{name: "ICEBATH_HOME overrides suffix", vars: map[string]string{Variable: filepath.Join(root,
			"srv", "ib"), SuffixVariable: "-beta"}, root: filepath.Join(root, "srv", "ib"), mode: 0o700, uid: -1, gid: -1,
			refused: []string{SuffixVariable, Variable, "ignored"}},
		{name: "tilde expands to user home", vars: map[string]string{Variable: "~/ib"}, root: filepath.Join(user, "ib"),
			mode: 0o700, uid: -1, gid: -1},
		{name: "variables in ICEBATH_HOME expanded", vars: map[string]string{Variable: "${BASE}/ib", "BASE": filepath.Join(root, "data")},
			root: filepath.Join(root, "data", "ib"), mode: 0o700, uid: -1, gid: -1},
		{name: "relative path resolved against cwd", vars: map[string]string{Variable: "ib"}, root: filepath.Join(cwd, "ib"),
			mode: 0o700, uid: -1, gid: -1},
		{name: "profile subdirectory pins profile", vars: map[string]string{Variable: filepath.Join(root, "srv", "ib", "profiles", "work")},
			root: filepath.Join(root, "srv", "ib"), pinned: "work", mode: 0o700, uid: -1, gid: -1},
		{name: "missing config dir and ICEBATH_HOME errors", facts: Facts{Config: "-"}, err: Variable},
		{name: "requested octal mode applied", vars: map[string]string{ModeVariable: "0750"}, root: filepath.Join(config, "icebath"), mode: 0o750,
			asked: true, uid: -1, gid: -1},
		{name: "0o prefix and setgid supported", vars: map[string]string{ModeVariable: "0o2770"}, root: filepath.Join(config, "icebath"),
			mode: 0o770 | fs.ModeSetgid, asked: true, uid: -1, gid: -1},
		{name: "non-octal mode rejected", vars: map[string]string{ModeVariable: "rwx"}, root: filepath.Join(config, "icebath"),
			mode: 0o700, uid: -1, gid: -1, refused: []string{ModeVariable, "not a valid octal mode"}},
		{name: "mode above 7777 rejected", vars: map[string]string{ModeVariable: "17777"}, root: filepath.Join(config, "icebath"),
			mode: 0o700, uid: -1, gid: -1, refused: []string{"exceeds 7777"}},
		{name: "mode locking out owner rejected", vars: map[string]string{ModeVariable: "0644"}, root: filepath.Join(config, "icebath"),
			mode: 0o700, uid: -1, gid: -1, refused: []string{"prevents the owner"}},
		{name: "package manager manages modes", vars: map[string]string{ModeVariable: "0755"},
			facts: Facts{Managed: "nixos"}, root: filepath.Join(config, "icebath"), mode: 0o700, made: 0o770, kept: "the package manager nixos", uid: -1,
			gid: -1, refused: []string{"nixos manages"}},
		{name: "container delegates modes to deployment", facts: Facts{Contained: true}, root: filepath.Join(config, "icebath"),
			mode: 0o700, made: 0o777, kept: "the container", uid: -1, gid: -1},
		{name: "ICEBATH_CONTAINER delegates modes", vars: map[string]string{ContainerVariable: "1"}, root: filepath.Join(config, "icebath"),
			mode: 0o700, made: 0o777, kept: "the container", uid: -1, gid: -1},
		{name: "explicit mode honored in container", vars: map[string]string{ModeVariable: "0711"},
			facts: Facts{Contained: true}, root: filepath.Join(config, "icebath"), mode: 0o711, asked: true, uid: -1, gid: -1},
		{name: "ICEBATH_SKIP_CHMOD delegates modes", vars: map[string]string{SkipVariable: "1"}, root: filepath.Join(config, "icebath"),
			mode: 0o700, made: 0o777, kept: SkipVariable, uid: -1, gid: -1},
		{name: "Windows ignores POSIX mode and UID variables", vars: map[string]string{ModeVariable: "0750",
			"ICEBATH_UID": "1000"}, facts: Facts{Windows: true, UID: -1}, root: filepath.Join(config, "icebath"), mode: 0o700, made: Private, kept: "Windows",
			uid: -1, gid: -1, refused: []string{"ACLs", "accounts rather than numeric IDs"}},
		{name: "root applies requested UID and GID", vars: map[string]string{"ICEBATH_UID": "1000",
			"ICEBATH_GID": "1001"}, asRoot: true, root: filepath.Join(config, "icebath"), mode: 0o700, uid: 1000, gid: 1001,
			by: "ICEBATH_UID and ICEBATH_GID"},
		{name: "PUID and PGID used as fallback", vars: map[string]string{"PUID": "1026", "PGID": "100"},
			asRoot: true, root: filepath.Join(config, "icebath"), mode: 0o700, uid: 1026, gid: 100, by: "PUID and PGID"},
		{name: "ICEBATH_UID takes precedence over PUID", vars: map[string]string{"ICEBATH_UID": "1000", "PUID": "1026"}, asRoot: true,
			root: filepath.Join(config, "icebath"), mode: 0o700, uid: 1000, gid: -1, by: "ICEBATH_UID"},
		{name: "non-numeric ID rejected", vars: map[string]string{"ICEBATH_UID": "ann"}, asRoot: true,
			root: filepath.Join(config, "icebath"), mode: 0o700, uid: -1, gid: -1, refused: []string{"ICEBATH_UID", "not an integer"}},
		{name: "out-of-range ID rejected", vars: map[string]string{"ICEBATH_GID": "-2"}, asRoot: true,
			root: filepath.Join(config, "icebath"), mode: 0o700, uid: -1, gid: -1, refused: []string{"ICEBATH_GID", "outside the valid range"}},
		{name: "non-root cannot reassign ownership", vars: map[string]string{"ICEBATH_UID": "1000"},
			facts: Facts{UID: 1001}, root: filepath.Join(config, "icebath"), mode: 0o700, uid: -1, gid: -1,
			refused: []string{"running as user 1001", "cannot reassign ownership"}},
		{name: "non-root matching own UID succeeds silently", vars: map[string]string{"ICEBATH_UID": "1001"}, facts: Facts{UID: 1001},
			root: filepath.Join(config, "icebath"), mode: 0o700, uid: -1, gid: -1},
		{name: "root preserves existing directory owner", asRoot: true, facts: Facts{OwnerUID: 1000, OwnerGID: 1000},
			root: filepath.Join(config, "icebath"), mode: 0o700, uid: 1000, gid: 1000, by: "the directory owner"},
		{name: "image mode ignores ICEBATH_UID", vars: map[string]string{"ICEBATH_UID": "0"}, facts: Facts{UID: 10000, Imaged: true,
			Contained: true}, root: filepath.Join(config, "icebath"), mode: 0o700, made: 0o777, kept: "the container", uid: -1, gid: -1},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			facts := c.facts
			facts.Getenv = func(name string) string { return c.vars[name] }
			switch facts.Config {
			case "":
				facts.Config = config
			case "-":
				facts.Config = ""
			}
			facts.User, facts.Cwd = user, cwd
			if facts.OwnerUID == 0 && facts.OwnerGID == 0 {
				facts.OwnerUID, facts.OwnerGID = -1, -1
			}
			switch {
			case c.asRoot:
				facts.UID = 0
			case facts.UID == 0:
				facts.UID = 1001
			}
			got, err := Resolve(facts)
			if c.err != "" {
				if err == nil || !strings.Contains(err.Error(), c.err) {
					t.Fatalf("Resolve() = %+v, %v; want error containing %s", got, err, c.err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if got.Root != c.root || got.Pinned != c.pinned || got.Suffix != c.suffix {
				t.Fatalf("root=%s pinned=%q suffix=%q; want %s, %q, %q", got.Root, got.Pinned, got.Suffix, c.root,
					c.pinned, c.suffix)
			}
			if got.Mode != c.mode || got.ModeAsked != c.asked || got.Kept != c.kept {
				t.Fatalf("mode=%s asked=%v kept=%q; want %s, %v, %q", Octal(got.Mode), got.ModeAsked, got.Kept, Octal(c.mode),
					c.asked, c.kept)
			}
			wantMade := c.made
			if wantMade == 0 {
				wantMade = c.mode
			}
			if got.Made != wantMade {
				t.Fatalf("made=%s; want %s", Octal(got.Made), Octal(wantMade))
			}
			if got.UID != c.uid || got.GID != c.gid || got.By != c.by {
				t.Fatalf("owner=%d:%d by=%q; want %d:%d by %q", got.UID, got.GID, got.By, c.uid, c.gid, c.by)
			}
			said := strings.Join(got.Refused, " ")
			if len(c.refused) == 0 && said != "" {
				t.Fatalf("unexpected refusals: %q", said)
			}
			for _, words := range c.refused {
				if !strings.Contains(said, words) {
					t.Fatalf("refusals %q missing %q", said, words)
				}
			}
			for _, refusal := range got.Refused {
				if !strings.HasSuffix(refusal, ".") || strings.ToUpper(refusal[:1]) != refusal[:1] {
					t.Fatalf("refusal %q is not a complete sentence", refusal)
				}
			}
		})
	}
}
