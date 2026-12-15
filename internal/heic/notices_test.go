package heic

import (
	"bytes"
	"go/build"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// notices reads the repository's THIRD_PARTY_NOTICES file.
func notices(t *testing.T) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("..", "..", "THIRD_PARTY_NOTICES"))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// requiredModules reads every module path and version listed in the require directives of go.mod.
func requiredModules(t *testing.T, root string) map[string]string {
	t.Helper()
	mod, err := os.ReadFile(filepath.Join(root, "go.mod"))
	if err != nil {
		t.Fatal(err)
	}
	required := map[string]string{}
	inRequire := false
	for line := range strings.Lines(string(mod)) {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "//") || trimmed == "" {
			continue
		}
		if strings.HasPrefix(trimmed, "require (") {
			inRequire = true
			continue
		}
		if inRequire {
			if trimmed == ")" {
				inRequire = false
				continue
			}
			f := strings.Fields(trimmed)
			if len(f) >= 2 && strings.HasPrefix(f[1], "v") {
				required[f[0]] = f[1]
			}
			continue
		}
		if rest, ok := strings.CutPrefix(trimmed, "require "); ok {
			f := strings.Fields(rest)
			if len(f) >= 2 && strings.HasPrefix(f[1], "v") {
				required[f[0]] = f[1]
			}
		}
	}
	return required
}

// TestTheNoticesCarryTheCopiedLicenses verifies that THIRD_PARTY_NOTICES includes verbatim license text
// for each third-party package copied into internal/heic (gen2brain/heic and gen2brain/h265).
func TestTheNoticesCarryTheCopiedLicenses(t *testing.T) {
	all := notices(t)
	for _, path := range []string{"LICENSE", filepath.Join("heif", "LICENSE"), filepath.Join("hevc", "LICENSE")} {
		license, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Contains(all, bytes.TrimRight(license, "\n")) {
			t.Errorf("THIRD_PARTY_NOTICES does not include %s", path)
		}
	}
}

// TestTheNoticesFollowGoMod verifies that every module in THIRD_PARTY_NOTICES matches the version in go.mod
// and reproduces the license and notice files from that version in the module cache.
func TestTheNoticesFollowGoMod(t *testing.T) {
	required := requiredModules(t, filepath.Join("..", ".."))
	cache := os.Getenv("GOMODCACHE")
	if cache == "" {
		cache = filepath.Join(filepath.SplitList(build.Default.GOPATH)[0], "pkg", "mod")
	}
	escape := func(path string) string {
		var b strings.Builder
		for _, r := range path {
			if r >= 'A' && r <= 'Z' {
				b.WriteByte('!')
				r += 'a' - 'A'
			}
			b.WriteRune(r)
		}
		return b.String()
	}
	sections := strings.Split(string(notices(t)), "\n"+strings.Repeat("=", 100)+"\n")
	modules := 0
	for _, section := range sections[1:] {
		title, body, _ := strings.Cut(section, "\n")
		fields := strings.Fields(strings.TrimPrefix(title, "Module: "))
		if !strings.HasPrefix(title, "Module: ") || len(fields) != 2 {
			continue
		}
		modules++
		path, version := fields[0], fields[1]
		if required[path] != version {
			t.Errorf("THIRD_PARTY_NOTICES lists %s %s, go.mod requires %q", path, version, required[path])
			continue
		}
		folder := filepath.Join(cache, escape(path)+"@"+version)
		for _, part := range strings.Split(body, "\nFile: ")[1:] {
			name, text, _ := strings.Cut(part, "\n\n")
			want, err := os.ReadFile(filepath.Join(folder, name))
			if err != nil {
				t.Errorf("%s %s: %v", path, version, err)
				continue
			}
			if !strings.HasPrefix(text, strings.TrimRight(string(want), "\n")) {
				t.Errorf("THIRD_PARTY_NOTICES does not match %s in %s %s", name, path, version)
			}
		}
	}
	if modules == 0 {
		t.Error("THIRD_PARTY_NOTICES has zero module sections")
	}
}

// TestTheNoticesNameEveryLinkedModule verifies that every go.mod module imported directly by non-test Go code
// has a Module section in THIRD_PARTY_NOTICES.
func TestTheNoticesNameEveryLinkedModule(t *testing.T) {
	root, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	required := requiredModules(t, root)
	noticed := map[string]bool{}
	for _, section := range strings.Split(string(notices(t)), "\n"+strings.Repeat("=", 100)+"\n")[1:] {
		title, _, _ := strings.Cut(section, "\n")
		fields := strings.Fields(strings.TrimPrefix(title, "Module: "))
		if strings.HasPrefix(title, "Module: ") && len(fields) == 2 {
			noticed[fields[0]] = true
		}
	}
	fset := token.NewFileSet()
	imported := map[string]string{}
	err = filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		base := entry.Name()
		if entry.IsDir() {
			if path != root && (strings.HasPrefix(base, ".") || strings.HasPrefix(base, "_") ||
				base == "dev" || base == "testdata" || base == "node_modules") {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(base, ".go") || strings.HasSuffix(base, "_test.go") {
			return nil
		}
		parsed, err := parser.ParseFile(fset, path, nil, parser.ImportsOnly)
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		for _, spec := range parsed.Imports {
			pkg, err := strconv.Unquote(spec.Path.Value)
			if err != nil {
				return err
			}
			best := ""
			for mod := range required {
				if (pkg == mod || strings.HasPrefix(pkg, mod+"/")) && len(mod) > len(best) {
					best = mod
				}
			}
			if best != "" {
				if _, seen := imported[best]; !seen {
					imported[best] = filepath.ToSlash(rel)
				}
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(imported) == 0 {
		t.Fatal("zero directly imported go.mod modules found in non-test Go files")
	}
	for mod, file := range imported {
		if !noticed[mod] {
			t.Errorf("module %s (imported by %s) is missing from THIRD_PARTY_NOTICES", mod, file)
		}
	}
}
