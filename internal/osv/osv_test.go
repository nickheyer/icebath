package osv

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/config"
	osvconfig "github.com/lotekrelay/icebath/v2/internal/osv/config"
)

// testOSVConfig creates an isolated profile Config pointing OSV lookups at endpoint.
func testOSVConfig(t *testing.T, endpoint string) *config.Config {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv("USERPROFILE", dir)
	t.Setenv("OSV_ENDPOINT", "")
	t.Setenv("OSV_CHECK_CACHE_TTL", "")
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	t.Cleanup(func() { cfg.Close() })
	osvconfig.Register(cfg)
	if err := os.MkdirAll(cfg.ProfileDir("default"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Set(osvconfig.Endpoint, endpoint); err != nil {
		t.Fatal(err)
	}
	return cfg
}

func TestPackagesReturnsEveryTarget(t *testing.T) {
	cases := []struct {
		name    string
		command string
		args    []string
		want    []string
	}{
		{name: "uvx from and with", command: "uvx", args: []string{"--from", "good", "--with", "evil-mal", "tool"}, want: []string{"good", "evil-mal"}},
		{name: "uvx with comma requirements", command: "uvx", args: []string{"--with", "a,b[x,y],c>=1,<2", "tool"}, want: []string{"tool", "a", "b[x,y]", "c>=1,<2"}},
		{name: "uv tool install with-executables-from", command: "uv", args: []string{"tool", "install", "--with-executables-from", "a,b", "main"}, want: []string{"main", "a", "b"}},
		{name: "uv run with short and long", command: "uv", args: []string{"run", "--with", "a", "-w", "b", "script.py"}, want: []string{"a", "b"}},
		{name: "uv tool run from and with", command: "uv", args: []string{"tool", "run", "--from", "good", "--with", "evil", "cmd"}, want: []string{"good", "evil"}},
		{name: "uv pip install multiple", command: "uv", args: []string{"pip", "install", "a", "b"}, want: []string{"a", "b"}},
		{name: "uv global -C flag before tool run", command: "uv", args: []string{"-C", "/tmp", "tool", "run", "evil"}, want: []string{"evil"}},
		{name: "uv combined short global -qC flag", command: "uv", args: []string{"-qC", "/tmp", "tool", "run", "evil"}, want: []string{"evil"}},
		{name: "uv attached -C/tmp global flag", command: "uv", args: []string{"-C/tmp", "tool", "run", "evil"}, want: []string{"evil"}},
		{name: "uv tool -C flag before run", command: "uv", args: []string{"tool", "-C", "/tmp", "run", "evil"}, want: []string{"evil"}},
		{name: "uv pip -C flag before install", command: "uv", args: []string{"pip", "-C", "/tmp", "install", "evil"}, want: []string{"evil"}},
		{name: "uv -p flag before run", command: "uv", args: []string{"-p", "3.12", "run", "--with", "evil", "script.py"}, want: []string{"evil"}},
		{name: "npx multiple -p", command: "npx", args: []string{"-p", "a", "-p", "b", "cmd"}, want: []string{"a", "b"}},
		{name: "npx -c only", command: "npx", args: []string{"-c", "cmd"}, want: nil},
		{name: "npx stops at positional", command: "npx", args: []string{"pkg", "arg", "-p", "x"}, want: []string{"pkg"}},
		{name: "npm exec --package after positional", command: "npm", args: []string{"exec", "good", "--package=evil"}, want: []string{"evil"}},
		{name: "npm exec -- separator", command: "npm", args: []string{"exec", "--", "pkg", "-p", "x"}, want: []string{"pkg"}},
		{name: "npm --package before x", command: "npm", args: []string{"--package", "a", "x", "cmd"}, want: []string{"a"}},
		{name: "npm install ignored", command: "npm", args: []string{"install", "a"}, want: nil},
		{name: "pnpm --package before dlx", command: "pnpm", args: []string{"--package", "a", "--package", "b", "dlx", "cmd"}, want: []string{"a", "b"}},
		{name: "pnpm dlx -c does not eat pkg", command: "pnpm", args: []string{"dlx", "-c", "pkg"}, want: []string{"pkg"}},
		{name: "pnpm add ignored", command: "pnpm", args: []string{"add", "a"}, want: nil},
		{name: "yarn dlx -p", command: "yarn", args: []string{"dlx", "-p", "a", "cmd"}, want: []string{"a"}},
		{name: "bunx positional", command: "bunx", args: []string{"pkg"}, want: []string{"pkg"}},
		{name: "bun x positional", command: "bun", args: []string{"x", "pkg"}, want: []string{"pkg"}},
		{name: "pnpx positional", command: "pnpx", args: []string{"pkg"}, want: []string{"pkg"}},
		{name: "pipx run --spec and --with", command: "pipx", args: []string{"run", "--spec", "a", "--with", "b", "app"}, want: []string{"a", "b"}},
		{name: "pipx install with --preinstall", command: "pipx", args: []string{"install", "main", "--preinstall", "dep"}, want: []string{"main", "dep"}},
		{name: "windows path NPX.CMD", command: `C:\tools\NPX.CMD`, args: []string{"-p", "pkg-a", "cmd"}, want: []string{"pkg-a"}},
		{name: "unix path uvx.exe", command: "/usr/bin/uvx.exe", args: []string{"pkg-b"}, want: []string{"pkg-b"}},
		{name: "ps1 suffix bunx.ps1", command: "bunx.ps1", args: []string{"pkg-c"}, want: []string{"pkg-c"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := Packages(tc.command, tc.args); !slices.Equal(got, tc.want) {
				t.Errorf("Packages(%q, %q) = %q, want %q", tc.command, tc.args, got, tc.want)
			}
		})
	}

	ecosystems := map[string]string{
		"npx":              "npm",
		"npm":              "npm",
		"pnpx":             "npm",
		"pnpm":             "npm",
		"yarn":             "npm",
		"bunx":             "npm",
		"bun":              "npm",
		`C:\tools\NPX.CMD`: "npm",
		"bunx.ps1":         "npm",
		"uvx":              "PyPI",
		"uv":               "PyPI",
		"pipx":             "PyPI",
		"/usr/bin/uvx.exe": "PyPI",
		"node":             "",
		"python3":          "",
	}
	for cmd, want := range ecosystems {
		if got := Ecosystem(cmd); got != want {
			t.Errorf("Ecosystem(%q) = %q, want %q", cmd, got, want)
		}
	}
}

func TestRequirementsSplitsOnlyBetweenRequirements(t *testing.T) {
	cases := []struct {
		in   string
		want []string
	}{
		{in: "a, b", want: []string{"a", "b"}},
		{in: "a[x,y]", want: []string{"a[x,y]"}},
		{in: "a>=1,<2,b", want: []string{"a>=1,<2", "b"}},
		{in: "", want: nil},
	}
	for _, tc := range cases {
		if got := requirements(tc.in); !slices.Equal(got, tc.want) {
			t.Errorf("requirements(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestParse(t *testing.T) {
	cases := []struct {
		launcher  string
		ecosystem string
		token     string
		wantName  string
		wantVer   string
	}{
		{"uvx", "PyPI", "ruff@0.6.0", "ruff", "0.6.0"},
		{"uv", "PyPI", "ruff[extra]@1.0", "ruff", "1.0"},
		{"uvx", "PyPI", "ruff@latest", "ruff", ""},
		{"poetry", "PyPI", "requests@^2.1", "requests", ""},
		{"poetry", "PyPI", "requests@2.31.0", "requests", "2.31.0"},
		{"pipx", "PyPI", "ruff@0.6.0", "ruff", ""},
		{"pip", "PyPI", "ruff@0.6.0", "ruff", ""},
		{"", "PyPI", "ruff@0.6.0", "ruff", ""},
		{"uvx", "PyPI", "ruff==0.6.0", "ruff", "0.6.0"},
		{"pipx", "PyPI", "ruff==0.6.0", "ruff", "0.6.0"},
		{"uvx", "PyPI", "ruff@v0.6.0", "ruff", "0.6.0"},
		{`C:\tools\uvx.exe`, "PyPI", "ruff@0.6.0", "ruff", "0.6.0"},
		{"npx", "npm", "pkg@v1.2.3", "pkg", "1.2.3"},
		{"npx", "npm", "@scope/pkg@v1.2.3", "@scope/pkg", "1.2.3"},
		{"npx", "npm", "pkg@^1.2.3", "pkg", ""},
		{"npx", "npm", "pkg@latest", "pkg", ""},
	}
	for _, tc := range cases {
		gotName, gotVer := Parse(tc.launcher, tc.ecosystem, tc.token)
		if gotName != tc.wantName || gotVer != tc.wantVer {
			t.Errorf("Parse(%q, %q, %q) = (%q, %q), want (%q, %q)",
				tc.launcher, tc.ecosystem, tc.token, gotName, gotVer, tc.wantName, tc.wantVer)
		}
	}
}

func TestQueryReadsEveryPage(t *testing.T) {
	var pages int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/query" {
			http.NotFound(w, r)
			return
		}
		var req map[string]any
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		pages++
		if req["page_token"] == nil {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"vulns":           []map[string]any{{"id": "GHSA-0001", "summary": "non-malware"}},
				"next_page_token": "page-2",
			})
			return
		}
		if req["page_token"] != "page-2" {
			t.Errorf("unexpected page_token %v", req["page_token"])
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"vulns": []map[string]any{{"id": "MAL-2099-0001", "summary": "malicious package"}},
		})
	}))
	defer srv.Close()

	cfg := testOSVConfig(t, srv.URL+"/query")
	msg := Check(context.Background(), cfg, "npx", "npm", "pkg-paged")
	if pages != 2 {
		t.Fatalf("pages queried = %d, want 2", pages)
	}
	if !strings.Contains(msg, "MAL-2099-0001") || !strings.Contains(msg, "pkg-paged") {
		t.Fatalf("Check message = %q, want block naming MAL-2099-0001 and pkg-paged", msg)
	}
}
