package home

import (
	"io/fs"
	"path/filepath"
	"strings"
	"testing"
)

// The home worked out for each combination of the variables and the facts, and every refusal in words naming its variable
func TestTheHomeIsWorkedOutFromTheVariables(t *testing.T) {
	root := string(filepath.Separator)
	config, user, cwd := filepath.Join(root, "cfg"), filepath.Join(root, "users", "ann"), filepath.Join(root, "work")
	cases := []struct {
		name  string
		vars  map[string]string
		facts Facts
		// The process runs as root. Any other runs as the user 1001 unless its facts name a user
		asRoot bool
		// The folder and the profile it pins, the suffix taken, and an error naming what when no folder can be named
		root, pinned, suffix, err string
		mode, made                fs.FileMode
		asked                     bool
		kept                      string
		uid, gid                  int
		by                        string
		// Words each refusal holds, in order
		refused []string
	}{
		{name: "nothing set names the config folder's icebath, the owner's alone", root: filepath.Join(config, "icebath"),
			mode: 0o700, uid: -1, gid: -1},
		{name: "a suffix goes after the name", vars: map[string]string{SuffixVariable: "-beta"}, root: filepath.Join(config, "icebath-beta"),
			suffix: "-beta", mode: 0o700, uid: -1, gid: -1},
		{name: "a suffix with a separator is refused", vars: map[string]string{SuffixVariable: "a/b"}, root: filepath.Join(config, "icebath"),
			mode: 0o700, uid: -1, gid: -1, refused: []string{SuffixVariable, "no name of a folder takes"}},
		{name: "a suffix ending in a dot is refused", vars: map[string]string{SuffixVariable: "-x."}, root: filepath.Join(config, "icebath"),
			mode: 0o700, uid: -1, gid: -1, refused: []string{"ends with a dot"}},
		{name: "a suffix of spaces is refused", vars: map[string]string{SuffixVariable: "   "}, root: filepath.Join(config, "icebath"),
			mode: 0o700, uid: -1, gid: -1, refused: []string{"only spaces"}},
		{name: "a suffix too long is refused", vars: map[string]string{SuffixVariable: strings.Repeat("x", 49)},
			root: filepath.Join(config, "icebath"), mode: 0o700, uid: -1, gid: -1, refused: []string{"longer than 48"}},
		{name: "a suffix no one sees is refused", vars: map[string]string{SuffixVariable: "-a\tb"}, root: filepath.Join(config, "icebath"),
			mode: 0o700, uid: -1, gid: -1, refused: []string{"no one sees"}},
		{name: "ICEBATH_HOME names the folder, and a suffix beside it is said unused", vars: map[string]string{Variable: filepath.Join(root,
			"srv", "ib"), SuffixVariable: "-beta"}, root: filepath.Join(root, "srv", "ib"), mode: 0o700, uid: -1, gid: -1,
			refused: []string{SuffixVariable, Variable, "not used"}},
		{name: "a ~ in ICEBATH_HOME is the user's home", vars: map[string]string{Variable: "~/ib"}, root: filepath.Join(user, "ib"),
			mode: 0o700, uid: -1, gid: -1},
		{name: "variables in ICEBATH_HOME are filled in", vars: map[string]string{Variable: "${BASE}/ib", "BASE": filepath.Join(root, "data")},
			root: filepath.Join(root, "data", "ib"), mode: 0o700, uid: -1, gid: -1},
		{name: "a path from the working folder is taken from it", vars: map[string]string{Variable: "ib"}, root: filepath.Join(cwd, "ib"),
			mode: 0o700, uid: -1, gid: -1},
		{name: "a profile's folder pins that profile", vars: map[string]string{Variable: filepath.Join(root, "srv", "ib", "profiles", "work")},
			root: filepath.Join(root, "srv", "ib"), pinned: "work", mode: 0o700, uid: -1, gid: -1},
		{name: "no config folder and no ICEBATH_HOME is no folder at all", facts: Facts{Config: "-"}, err: Variable},
		{name: "a mode asked is taken", vars: map[string]string{ModeVariable: "0750"}, root: filepath.Join(config, "icebath"), mode: 0o750,
			asked: true, uid: -1, gid: -1},
		{name: "a mode with 0o and set-group is taken", vars: map[string]string{ModeVariable: "0o2770"}, root: filepath.Join(config, "icebath"),
			mode: 0o770 | fs.ModeSetgid, asked: true, uid: -1, gid: -1},
		{name: "a mode that is no octal is refused", vars: map[string]string{ModeVariable: "rwx"}, root: filepath.Join(config, "icebath"),
			mode: 0o700, uid: -1, gid: -1, refused: []string{ModeVariable, "not an octal mode"}},
		{name: "a mode past 7777 is refused", vars: map[string]string{ModeVariable: "17777"}, root: filepath.Join(config, "icebath"),
			mode: 0o700, uid: -1, gid: -1, refused: []string{"over 7777"}},
		{name: "a mode that shuts the owner out is refused", vars: map[string]string{ModeVariable: "0644"}, root: filepath.Join(config, "icebath"),
			mode: 0o700, uid: -1, gid: -1, refused: []string{"keeps the owner from"}},
		{name: "a package manager keeps the modes whatever is asked", vars: map[string]string{ModeVariable: "0755"},
			facts: Facts{Managed: "nixos"}, root: filepath.Join(config, "icebath"), mode: 0o700, made: 0o770, kept: "the package manager nixos", uid: -1,
			gid: -1, refused: []string{"nixos manages the install"}},
		{name: "a container leaves the modes to the deployment", facts: Facts{Contained: true}, root: filepath.Join(config, "icebath"),
			mode: 0o700, made: 0o777, kept: "the container", uid: -1, gid: -1},
		{name: "ICEBATH_CONTAINER does too", vars: map[string]string{ContainerVariable: "1"}, root: filepath.Join(config, "icebath"),
			mode: 0o700, made: 0o777, kept: "the container", uid: -1, gid: -1},
		{name: "a mode asked in a container is taken, as alpha took it", vars: map[string]string{ModeVariable: "0711"},
			facts: Facts{Contained: true}, root: filepath.Join(config, "icebath"), mode: 0o711, asked: true, uid: -1, gid: -1},
		{name: "ICEBATH_SKIP_CHMOD leaves the modes", vars: map[string]string{SkipVariable: "1"}, root: filepath.Join(config, "icebath"),
			mode: 0o700, made: 0o777, kept: SkipVariable, uid: -1, gid: -1},
		{name: "Windows decides by its access lists and refuses a mode and ids", vars: map[string]string{ModeVariable: "0750",
			"ICEBATH_UID": "1000"}, facts: Facts{Windows: true, UID: -1}, root: filepath.Join(config, "icebath"), mode: 0o700, made: Private, kept: "Windows",
			uid: -1, gid: -1, refused: []string{"access lists", "accounts rather than ids"}},
		{name: "a process running as root gives its files to the ids asked", vars: map[string]string{"ICEBATH_UID": "1000",
			"ICEBATH_GID": "1001"}, asRoot: true, root: filepath.Join(config, "icebath"), mode: 0o700, uid: 1000, gid: 1001,
			by: "ICEBATH_UID and ICEBATH_GID"},
		{name: "PUID and PGID name them where ICEBATH_UID and ICEBATH_GID do not", vars: map[string]string{"PUID": "1026", "PGID": "100"},
			asRoot: true, root: filepath.Join(config, "icebath"), mode: 0o700, uid: 1026, gid: 100, by: "PUID and PGID"},
		{name: "ICEBATH_UID goes before PUID", vars: map[string]string{"ICEBATH_UID": "1000", "PUID": "1026"}, asRoot: true,
			root: filepath.Join(config, "icebath"), mode: 0o700, uid: 1000, gid: -1, by: "ICEBATH_UID"},
		{name: "an id that is no number is refused", vars: map[string]string{"ICEBATH_UID": "ann"}, asRoot: true,
			root: filepath.Join(config, "icebath"), mode: 0o700, uid: -1, gid: -1, refused: []string{"ICEBATH_UID", "not a whole number"}},
		{name: "an id out of range is refused", vars: map[string]string{"ICEBATH_GID": "-2"}, asRoot: true,
			root: filepath.Join(config, "icebath"), mode: 0o700, uid: -1, gid: -1, refused: []string{"ICEBATH_GID", "outside the ids"}},
		{name: "a user asking for another owner is told it can't give files away", vars: map[string]string{"ICEBATH_UID": "1000"},
			facts: Facts{UID: 1001}, root: filepath.Join(config, "icebath"), mode: 0o700, uid: -1, gid: -1,
			refused: []string{"runs as the user 1001", "can't give files away"}},
		{name: "a user asking for itself changes nothing", vars: map[string]string{"ICEBATH_UID": "1001"}, facts: Facts{UID: 1001},
			root: filepath.Join(config, "icebath"), mode: 0o700, uid: -1, gid: -1},
		{name: "root in a user's folder gives what it makes to that person", asRoot: true, facts: Facts{OwnerUID: 1000, OwnerGID: 1000},
			root: filepath.Join(config, "icebath"), mode: 0o700, uid: 1000, gid: 1000, by: "the owner of the folder"},
		{name: "in the image the ids are its start's", vars: map[string]string{"ICEBATH_UID": "0"}, facts: Facts{UID: 10000, Imaged: true,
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
					t.Fatalf("worked out %+v, %v; want an error naming %s", got, err, c.err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if got.Root != c.root || got.Pinned != c.pinned || got.Suffix != c.suffix {
				t.Fatalf("the folder is %s pinning %q with suffix %q; want %s pinning %q with %q", got.Root, got.Pinned, got.Suffix, c.root,
					c.pinned, c.suffix)
			}
			if got.Mode != c.mode || got.ModeAsked != c.asked || got.Kept != c.kept {
				t.Fatalf("folders are made %s, asked %v, kept by %q; want %s, %v, %q", Octal(got.Mode), got.ModeAsked, got.Kept, Octal(c.mode),
					c.asked, c.kept)
			}
			wantMade := c.made
			if wantMade == 0 {
				wantMade = c.mode
			}
			if got.Made != wantMade {
				t.Fatalf("new folders are made %s; want %s", Octal(got.Made), Octal(wantMade))
			}
			if got.UID != c.uid || got.GID != c.gid || got.By != c.by {
				t.Fatalf("given to %d:%d by %q; want %d:%d by %q", got.UID, got.GID, got.By, c.uid, c.gid, c.by)
			}
			said := strings.Join(got.Refused, " ")
			if len(c.refused) == 0 && said != "" {
				t.Fatalf("refused %q", said)
			}
			for _, words := range c.refused {
				if !strings.Contains(said, words) {
					t.Fatalf("the refusals %q do not say %q", said, words)
				}
			}
			for _, refusal := range got.Refused {
				if !strings.HasSuffix(refusal, ".") || strings.ToUpper(refusal[:1]) != refusal[:1] {
					t.Fatalf("the refusal %q is no whole sentence", refusal)
				}
			}
		})
	}
}
