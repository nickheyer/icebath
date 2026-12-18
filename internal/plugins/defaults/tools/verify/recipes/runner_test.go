package recipes

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"unicode/utf8"
)

// TestDrainTailCountsDroppedRunesAccurately verifies that drainTail counts omitted runes rather than bytes for multibyte output.
func TestDrainTailCountsDroppedRunesAccurately(t *testing.T) {
	// Total input exceeds the 64 KiB ring (34,134 three-byte runes = 102,402 bytes).
	const totalRunes = 34134
	input := strings.Repeat("中", totalRunes)
	got := drainTail(strings.NewReader(input))
	keptRunes := utf8.RuneCount(got.data)
	if !utf8.Valid(got.data) {
		t.Fatalf("drainTail produced invalid UTF-8 tail")
	}
	if wantDropped := totalRunes - keptRunes; got.dropped != wantDropped {
		t.Fatalf("drainTail dropped = %d runes, want %d (kept %d)", got.dropped, wantDropped, keptRunes)
	}
	clipped := tailClipped(decode(got.data), got.dropped)
	wantPrefix := fmt.Sprintf("[%d earlier characters omitted.", totalRunes-tailChars)
	if !strings.HasPrefix(clipped, wantPrefix) {
		t.Fatalf("tailClipped prefix = %q, want prefix %q", clipped[:min(len(clipped), 80)], wantPrefix)
	}
}

// TestRecipePartsFollowTheProjectFiles verifies how a detected recipe follows the project files: the port named in a start command, the
// script and install commands for each package manager, the entry file that lets a toolchain project start, and the Makefile target
// picked for each phase.
func TestRecipePartsFollowTheProjectFiles(t *testing.T) {
	for command, want := range map[string]int{"vite --port 5174": 5174, "PORT=8080 node server.js": 8080, "next dev -p 3001": 3001,
		"node server.js": 0} {
		if got := portOf(command); got != want {
			t.Errorf("portOf(%q) = %d, want %d", command, got, want)
		}
	}
	for manager, want := range map[string][3]string{
		"pnpm":   {"pnpm dev", "pnpm install", ""},
		"bun":    {"bun run dev", "bun install", ""},
		"yarn":   {"yarn dev", "yarn install", ""},
		"":       {"npm run dev", "npm install", ""},
		"uv":     {"npm run dev", "npm install", "uv sync"},
		"poetry": {"npm run dev", "npm install", "poetry install"},
		"pipenv": {"npm run dev", "npm install", "pipenv install"},
	} {
		if got := [3]string{runScript(manager, "dev"), nodeInstall(manager), pythonInstall(manager)}; got != want {
			t.Errorf("commands for manager %q = %q, want %q", manager, got, want)
		}
	}
	rust := t.TempDir()
	if err := os.WriteFile(filepath.Join(rust, "Cargo.toml"), []byte("[package]\nname = \"app\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if r, err := detectToolchain(rust); err != nil || r == nil || r.Kind != "rust" || r.Start != "" {
		t.Fatalf("Rust project without src/main.rs gave %+v, %v", r, err)
	}
	if err := os.MkdirAll(filepath.Join(rust, "src"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(rust, "src", "main.rs"), []byte("fn main() {}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if r, err := detectToolchain(rust); err != nil || r == nil || r.Start != "cargo run" {
		t.Errorf("Rust project with src/main.rs gave %+v, %v", r, err)
	}
	made := t.TempDir()
	makefile := "install:\n\tnpm ci\nbuild: deps\n\tgo build ./...\ncheck:\n\tgo vet ./...\n.PHONY: build\nserve:\n\t./serve\n"
	if err := os.WriteFile(filepath.Join(made, "Makefile"), []byte(makefile), 0o600); err != nil {
		t.Fatal(err)
	}
	r, err := detectMake(made)
	if err != nil || r == nil {
		t.Fatalf("detectMake gave %+v, %v", r, err)
	}
	if !slices.Equal(r.Bootstrap, []string{"make install"}) || !slices.Equal(r.Build, []string{"make build"}) ||
		!slices.Equal(r.Test, []string{"make check"}) || r.Start != "make serve" ||
		!slices.Contains(r.Evidence, "Targets: install, build, check, .PHONY, serve") {
		t.Errorf("detectMake picked %+v", r)
	}
}
