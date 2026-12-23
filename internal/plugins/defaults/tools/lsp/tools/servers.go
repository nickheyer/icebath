package tools

import (
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/rs/zerolog"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/packages"
	lspconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/lsp/config"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
)

// Maps file extensions to LSP language IDs, built on first use.
var languages = sync.OnceValue(func() map[string]string {
	out := map[string]string{}
	for _, l := range []struct {
		id   string
		keys []string
	}{
		{"python", []string{".py", ".pyi"}}, {"typescript", []string{".ts", ".mts", ".cts"}}, {"typescriptreact", []string{".tsx"}},
		{"javascript", []string{".js", ".mjs", ".cjs"}}, {"javascriptreact", []string{".jsx"}}, {"vue", []string{".vue"}},
		{"svelte", []string{".svelte"}}, {"astro", []string{".astro"}}, {"go", []string{".go"}}, {"rust", []string{".rs"}},
		{"ruby", []string{".rb", ".rake", ".gemspec", ".ru"}}, {"c", []string{".c", ".h"}},
		{"cpp", []string{".cc", ".cpp", ".cxx", ".hh", ".hpp", ".hxx"}}, {"csharp", []string{".cs", ".csx"}},
		{"fsharp", []string{".fs", ".fsi", ".fsx"}}, {"swift", []string{".swift"}}, {"java", []string{".java"}}, {"kotlin", []string{".kt", ".kts"}},
		{"yaml", []string{".yaml", ".yml"}}, {"json", []string{".json"}}, {"jsonc", []string{".jsonc"}}, {"lua", []string{".lua"}},
		{"php", []string{".php"}}, {"blade", []string{".blade.php"}}, {"prisma", []string{".prisma"}}, {"dart", []string{".dart"}},
		{"ocaml", []string{".ml", ".mli"}}, {"shellscript", []string{".sh", ".bash", ".zsh"}}, {"terraform", []string{".tf", ".tfvars"}},
		{"latex", []string{".tex"}}, {"bibtex", []string{".bib"}}, {"gleam", []string{".gleam"}}, {"clojure", []string{".clj", ".cljc", ".edn"}},
		{"clojurescript", []string{".cljs"}}, {"nix", []string{".nix"}}, {"typst", []string{".typ", ".typc"}}, {"haskell", []string{".hs", ".lhs"}},
		{"julia", []string{".jl"}}, {"elixir", []string{".ex", ".exs"}}, {"zig", []string{".zig", ".zon"}}, {"dockerfile", []string{".dockerfile"}},
		{"powershell", []string{".ps1", ".psm1", ".psd1"}},
	} {
		for _, key := range l.keys {
			out[key] = l.id
		}
	}
	return out
})

// Multi-part extensions checked before single-suffix extensions.
var compound = []string{".blade.php"}

// extOrName returns the lowercase extension (checking compound suffixes first) or base filename.
func extOrName(path string) string {
	base := filepath.Base(path)
	lower := strings.ToLower(base)
	for _, c := range compound {
		if strings.HasSuffix(lower, c) {
			return c
		}
	}
	if ext := filepath.Ext(strings.TrimLeft(base, ".")); ext != "" {
		return strings.ToLower(ext)
	}
	return base
}

// rootFunc resolves a server's project root for file within workspace, or empty to skip.
type rootFunc func(file, workspace string) string

// spec contains the resolved command, environment, and initialization options to spawn a server.
type spec struct {
	command []string
	env     map[string]string
	// Prepend the managed Node binary to PATH.
	node  bool
	init  map[string]any
	seeds bool
}

// server defines a built-in or custom language server.
type server struct {
	id         string
	extensions []string
	root       rootFunc
	spawn      func(b *build) (*spec, error)
	seeds      bool
	about      string
	multiRoot  bool
	language   string
	custom     bool
	// Candidate binary names on PATH and the unexpanded program name for custom servers.
	names   []string
	program string
	// Manual installation instructions when auto-install is unavailable.
	install string
	// Unexpanded display values from custom server settings.
	shown shown
	// Fallback server ID and compatibility predicate for native checkers.
	defersTo string
	declines func(root string) (bool, []stamp)
}

// shown stores unexpanded display fields for a custom server.
type shown struct {
	command, program string
	types            []string
}

// matches reports whether the server handles path.
func (s *server) matches(path string) bool { return slices.Contains(s.extensions, extOrName(path)) }

// languageFor returns the LSP language ID for path.
func (s *server) languageFor(path string) string {
	if s != nil && s.language != "" {
		return s.language
	}
	if id, ok := languages()[extOrName(path)]; ok {
		return id
	}
	return "plaintext"
}

// build provides context for building a server spawn spec.
type build struct {
	s       *service
	root    string
	trusted bool
}

// Servers safe to run in untrusted workspaces because they do not execute project code.
var untrustedSafe = []string{"ty", "pyright", "tsrs", "typescript", "svelte-language-server", "bash-language-server", "yaml-language-server",
	"dockerfile-ls", "intelephense", "clangd"}

// Maximum ancestor directories traversed when locating a project root.
const maxWalk = 64

// walkUp returns start and its ancestor directories up to maxWalk levels.
func walkUp(start string) []string {
	var out []string
	for dir := start; len(out) < maxWalk; {
		out = append(out, dir)
		parent := filepath.Dir(dir)
		if parent == dir {
			break
		}
		dir = parent
	}
	return out
}

func present(dir string, names []string) bool {
	for _, name := range names {
		if fsx.Exists(filepath.Join(dir, name)) {
			return true
		}
	}
	return false
}

// nearestRoot finds the nearest ancestor containing any marker (skipping Python __init__.py packages), stopping at ceiling or excludes.
func nearestRoot(file string, markers, excludes []string, ceiling string) string {
	start, err := filepath.Abs(fsx.ExpandHome(file))
	if err != nil {
		return ""
	}
	if fsx.IsFile(start) {
		start = filepath.Dir(start)
	}
	if ceiling != "" {
		if abs, err := filepath.Abs(fsx.ExpandHome(ceiling)); err == nil {
			ceiling = abs
		}
	}
	for _, dir := range walkUp(start) {
		if present(dir, excludes) {
			return ""
		}
		if !present(dir, []string{"__init__.py"}) && present(dir, markers) {
			return dir
		}
		if dir == ceiling {
			return ""
		}
	}
	return ""
}

// markersRoot returns a rootFunc that searches for markers and falls back to workspace unless excluded.
func markersRoot(markers, excludes []string) rootFunc {
	if markers == nil {
		return func(_, workspace string) string { return workspace }
	}
	return func(file, workspace string) string {
		ceiling := ""
		if workspace != "" {
			ceiling = filepath.Dir(workspace)
		}
		found := nearestRoot(file, markers, excludes, ceiling)
		if found == "" && len(excludes) > 0 && nearestRoot(file, markers, nil, ceiling) != "" {
			return ""
		}
		if found != "" {
			return found
		}
		return workspace
	}
}

// which finds the first matching executable on the profile's search path.
func (m *Servers) which(cfg *config.Config, names ...string) string {
	return m.fresh(cfg).which(names...)
}

// binary resolves a server executable from settings, PATH, or automatic installation.
func (b *build) binary(id string, names []string, recipe string) (string, error) {
	if command := b.s.settings.commands[id]; len(command) > 0 && command[0] != "" {
		if fsx.Exists(command[0]) {
			return command[0], nil
		}
	}
	if found := b.s.m.which(b.s.cfg, names...); found != "" || recipe == "" {
		return found, nil
	}
	return b.s.m.install(b.s.m.ctx, b.s.cfg, recipe, b.s.installs(), false)
}

// spec constructs a spawn spec merging configured options and environment variables.
func (b *build) spec(id string, command []string, base map[string]any, seeds bool) *spec {
	init := maps.Clone(base)
	if init == nil {
		init = map[string]any{}
	}
	maps.Copy(init, b.s.settings.inits[id])
	return &spec{command: command, env: maps.Clone(b.s.settings.envs[id]), node: true, init: init, seeds: seeds}
}

// simple builds a standard spawn function for a single binary with fixed flags.
func simple(id string, names, args []string, recipe string, base map[string]any, seeds bool, untrusted map[string]any) func(b *build) (*spec, error) {
	return func(b *build) (*spec, error) {
		bin, err := b.binary(id, names, recipe)
		if err != nil || bin == "" {
			return nil, err
		}
		init := base
		if !b.trusted && untrusted != nil {
			init = untrusted
		}
		return b.spec(id, append([]string{bin}, args...), init, seeds), nil
	}
}

// spawnPyright configures pyright using the project virtualenv when trusted.
func spawnPyright(b *build) (*spec, error) {
	bin, err := b.binary("pyright", []string{"pyright-langserver", "pyright"}, "pyright")
	if err != nil || bin == "" {
		return nil, err
	}
	name := filepath.Base(bin)
	if ext := filepath.Ext(name); strings.TrimSuffix(name, ext) == "pyright" {
		if sibling := filepath.Join(filepath.Dir(bin), "pyright-langserver"+ext); fsx.Exists(sibling) {
			bin = sibling
		}
	}
	project := ""
	if b.trusted {
		project = b.root
	}
	base := map[string]any{}
	if python := b.s.m.python(b.s.cfg, project); python != "" {
		base = map[string]any{"python": map[string]any{"pythonPath": python}}
	}
	return b.spec("pyright", []string{bin, "--stdio"}, base, false), nil
}

// python locates the Python interpreter from VIRTUAL_ENV, project venvs, or the managed Python.
func (m *Servers) python(cfg *config.Config, project string) string {
	var venvs []string
	if v := cfg.Getenv("VIRTUAL_ENV"); v != "" {
		venvs = append(venvs, v)
	}
	if project != "" {
		venvs = append(venvs, filepath.Join(project, ".venv"), filepath.Join(project, "venv"))
	}
	for _, venv := range venvs {
		for _, sub := range []string{"bin/python", "bin/python3", "Scripts/python.exe"} {
			if p := filepath.Join(venv, filepath.FromSlash(sub)); fsx.Exists(p) {
				return p
			}
		}
	}
	if installed, err := m.packages.Installed(packages.Python, false); err == nil && installed != nil {
		return installed.Binary
	}
	return ""
}

// shellcheckOption extracts shellcheckPath from bash-language-server initialization options.
func shellcheckOption(init map[string]any) (any, bool) {
	if v := init["shellcheckPath"]; pyTruthy(v) {
		return v, false
	}
	if ide, ok := init["bashIde"].(map[string]any); ok {
		return ide["shellcheckPath"], true
	}
	return nil, false
}

// shellcheckOf resolves the shellcheck binary path from options or PATH.
func shellcheckOf(init map[string]any, which func(names ...string) string) (path, given string) {
	value, _ := shellcheckOption(init)
	if text, ok := value.(string); ok && strings.TrimSpace(text) != "" {
		given = text
		if whole := fsx.ExpandHome(strings.TrimSpace(text)); fsx.Executable(whole) {
			return whole, given
		}
	}
	return which("shellcheck"), given
}

// shellcheckWarning returns a deduplication key and warning text for missing or invalid shellcheck.
func shellcheckWarning(path, given string) (string, string) {
	switch {
	case path == "" && given != "":
		return "shellcheck", "bash-language-server disabled: configured shellcheckPath (" + given + ") is not executable and shellcheck is not on PATH. " +
			"Install shellcheck, or fix shellcheckPath in " + lspconfig.Servers + ".bash-language-server." + lspconfig.Init + "."
	case path == "":
		return "shellcheck", "bash-language-server disabled: shellcheck is required for diagnostics. Install shellcheck, or set shellcheckPath in " +
			lspconfig.Servers + ".bash-language-server." + lspconfig.Init + "."
	case given != "" && path != fsx.ExpandHome(strings.TrimSpace(given)):
		return "shellcheck-path", "bash-language-server cannot run configured shellcheckPath (" + given + "); using " + path + " from PATH instead."
	}
	return "", ""
}

// shellcheck resolves the shellcheck binary and logs any configuration warning once.
func (b *build) shellcheck() string {
	path, given := shellcheckOf(b.s.settings.inits["bash-language-server"], func(names ...string) string { return b.s.m.which(b.s.cfg, names...) })
	if key, text := shellcheckWarning(path, given); text != "" {
		b.s.m.warnOnce(key, text)
	}
	return path
}

// spawnBash configures bash-language-server when shellcheck is available.
func spawnBash(b *build) (*spec, error) {
	shellcheck := b.shellcheck()
	if shellcheck == "" {
		return nil, nil
	}
	bin, err := b.binary("bash-language-server", []string{"bash-language-server"}, "bash-language-server")
	if err != nil || bin == "" {
		return nil, err
	}
	sp := b.spec("bash-language-server", []string{bin, "start"}, nil, false)
	if value, nested := shellcheckOption(sp.init); value != nil {
		if !nested {
			sp.init["shellcheckPath"] = shellcheck
		} else if ide, ok := sp.init["bashIde"].(map[string]any); ok {
			ide = maps.Clone(ide)
			ide["shellcheckPath"] = shellcheck
			sp.init["bashIde"] = ide
		}
	}
	return sp, nil
}

// vueReinstall returns instructions to reinstall @vue/language-server.
func vueReinstall(dir string) string {
	return "delete " + filepath.Join(dir, "node_modules", "@vue") + " and " + filepath.Join(dir, "bin", "vue-language-server") +
		"*, then run /lsp install vue-language-server"
}

// nodeTrees returns candidate node_modules directories ordered by priority.
func (s *service) nodeTrees(bin, root string) []string {
	trees := []string{filepath.Join(s.m.dir(s.cfg), "node_modules")}
	if root != "" {
		trees = append(trees, filepath.Join(root, "node_modules"))
	}
	real := fsx.Resolved(bin)
	marker := string(filepath.Separator) + "node_modules" + string(filepath.Separator)
	if i := strings.LastIndex(real, marker); i >= 0 {
		trees = append([]string{real[:i+len(marker)-1]}, trees...)
	}
	return trees
}

// vueMajor returns the major version of @vue/language-server found in trees, or 0 if unreadable.
func vueMajor(trees []string) int {
	for _, tree := range trees {
		raw, err := os.ReadFile(filepath.Join(tree, "@vue", "language-server", "package.json"))
		if err != nil || !utf8.Valid(raw) {
			continue
		}
		dec := json.NewDecoder(strings.NewReader(strings.TrimPrefix(string(raw), "\uFEFF")))
		dec.UseNumber()
		var manifest map[string]any
		if dec.Decode(&manifest) != nil {
			continue
		}
		if _, err := dec.Token(); err != io.EOF {
			continue
		}
		var version string
		switch v := manifest["version"].(type) {
		case string:
			version = v
		case json.Number:
			version = v.String()
		}
		head, _, _ := strings.Cut(version, ".")
		if major, err := strconv.Atoi(strings.TrimSpace(head)); err == nil {
			return major
		}
	}
	return 0
}

// typescriptSDK returns the first typescript/lib directory containing typescript.js.
func typescriptSDK(trees []string) string {
	for _, tree := range trees {
		lib := filepath.Join(tree, "typescript", "lib")
		if fsx.IsFile(filepath.Join(lib, "typescript.js")) {
			return lib
		}
	}
	return ""
}

// spawnVue configures @vue/language-server 2.x with hybrid mode disabled and an explicit TypeScript SDK.
func spawnVue(b *build) (*spec, error) {
	bin, err := b.binary("vue-language-server", []string{"vue-language-server"}, "@vue/language-server")
	if err != nil || bin == "" {
		return nil, err
	}
	trees := b.s.nodeTrees(bin, b.root)
	dir := b.s.m.dir(b.s.cfg)
	if vueMajor(trees) >= 3 {
		b.s.m.warnOnce("vue-tunnel", "Installed @vue/language-server is 3.x, which requires a client tsserver tunnel that icebath does not support. "+
			"To use 2.x instead, "+vueReinstall(dir)+".")
		return nil, nil
	}
	sdk := typescriptSDK(trees)
	if sdk == "" {
		b.s.m.warnOnce("vue-tsdk", "vue-language-server could not find a TypeScript SDK (typescript/lib/typescript.js); Vue files will not be checked. "+
			"Reinstall it to include one: "+vueReinstall(dir)+".")
		return nil, nil
	}
	return b.spec("vue-language-server", []string{bin, "--stdio"}, map[string]any{"typescript": map[string]any{"tsdk": sdk},
		"vue": map[string]any{"hybridMode": false}}, false), nil
}

// spawnTypescript configures typescript-language-server, pinning its bundled SDK in untrusted workspaces.
func spawnTypescript(b *build) (*spec, error) {
	bin, err := b.binary("typescript", []string{"typescript-language-server"}, "typescript-language-server")
	if err != nil || bin == "" {
		return nil, err
	}
	base := map[string]any{}
	if !b.trusted {
		sdk := typescriptSDK(b.s.nodeTrees(bin, ""))
		if sdk == "" {
			b.s.m.warnOnce("ts-untrusted", "typescript-language-server cannot check this untrusted workspace without a bundled TypeScript SDK. "+
				"Reinstall it with /lsp install typescript, or trust this workspace with /lsp trust.")
			return nil, nil
		}
		base = map[string]any{"tsserver": map[string]any{"path": sdk}}
	}
	return b.spec("typescript", []string{bin, "--stdio"}, base, true), nil
}

// npmOS returns the operating system name in the @tsrs/<os>-<arch> npm packages for this build, or an empty string when tsrs does not
// publish a package for this operating system.
func npmOS() string {
	switch runtime.GOOS {
	case "linux":
		return "linux"
	case "darwin":
		return "darwin"
	case "windows":
		return "win32"
	}
	return ""
}

// npmArch returns the architecture name in the @tsrs/<os>-<arch> npm packages for this build, or an empty string when tsrs does not
// publish a package for this architecture.
func npmArch() string {
	switch runtime.GOARCH {
	case "amd64":
		return "x64"
	case "arm64":
		return "arm64"
	}
	return ""
}

// tsrsNative locates the native tsrs binary in @tsrs/<os>-<arch> to avoid Node wrapper overhead.
func tsrsNative(launcher string) string {
	if npmOS() == "" || npmArch() == "" {
		return launcher
	}
	modules := ""
	for dir := filepath.Dir(fsx.Resolved(launcher)); ; dir = filepath.Dir(dir) {
		if filepath.Base(dir) == "node_modules" {
			modules = dir
			break
		}
		if filepath.Dir(dir) == dir {
			return launcher
		}
	}
	exe := "tsrs"
	if npmOS() == "win32" {
		exe = "tsrs.exe"
	}
	base := npmOS() + "-" + npmArch()
	for _, pkg := range []string{base, base + "-gnu", base + "-musl"} {
		if candidate := filepath.Join(modules, "@tsrs", pkg, exe); fsx.Executable(candidate) {
			return candidate
		}
	}
	return launcher
}

// spawnTsrs configures the Rust-based tsrs TypeScript 7 language server.
func spawnTsrs(b *build) (*spec, error) {
	bin, err := b.binary("tsrs", []string{"tsrs"}, "tsrs")
	if err != nil || bin == "" {
		return nil, err
	}
	if len(b.s.settings.commands["tsrs"]) == 0 {
		bin = tsrsNative(bin)
	}
	return b.spec("tsrs", []string{bin, "--lsp", "--stdio"}, nil, false), nil
}

// psesBundle tries the server command, then the bundlePath option, then the bundle setting.
func (b *build) psesBundle() string {
	var candidates []string
	if command := b.s.settings.commands["powershell"]; len(command) > 0 {
		candidates = append(candidates, command[0])
	}
	if path, ok := b.s.settings.inits["powershell"]["bundlePath"].(string); ok && path != "" {
		candidates = append(candidates, path)
	}
	candidates = append(candidates, b.s.settings.bundle, filepath.Join(b.s.m.dir(b.s.cfg), "PowerShellEditorServices"))
	for _, candidate := range candidates {
		if candidate == "" {
			continue
		}
		candidate = fsx.ExpandHome(candidate)
		if fsx.IsFile(filepath.Join(candidate, "PowerShellEditorServices", "Start-EditorServices.ps1")) {
			return candidate
		}
		if fsx.IsFile(filepath.Join(candidate, "Start-EditorServices.ps1")) {
			return filepath.Dir(candidate)
		}
	}
	return ""
}

// spawnPowershell configures PowerShellEditorServices using pwsh.
func spawnPowershell(b *build) (*spec, error) {
	pwsh := b.s.m.which(b.s.cfg, "pwsh", "powershell")
	if pwsh == "" {
		return nil, nil
	}
	bundle := b.psesBundle()
	if bundle == "" {
		b.s.m.warnOnce("pses-bundle", "powershell: pwsh found but the PowerShellEditorServices bundle is missing. Download the release zip from "+
			"https://github.com/PowerShell/PowerShellEditorServices/releases, extract it, and either set "+lspconfig.Servers+".powershell.command to the "+
			"bundle path, or unzip it to "+lspconfig.PowerShellBundle+" ("+b.s.settings.bundle+").")
		return nil, nil
	}
	sessions := filepath.Join(b.s.m.dir(b.s.cfg), "pses")
	if err := os.MkdirAll(sessions, 0o777); err != nil {
		return nil, err
	}
	start := filepath.Join(bundle, "PowerShellEditorServices", "Start-EditorServices.ps1")
	inner := "& '" + start + "' -BundledModulesPath '" + bundle + "' -LogPath '" + filepath.Join(sessions, "pses.log") + "' -SessionDetailsPath '" +
		filepath.Join(sessions, fmt.Sprintf("pses-session-%d.json", os.Getpid())) + "' -FeatureFlags @() -AdditionalModules @() -HostName Icebath " +
		"-HostProfileId icebath -HostVersion 1.0.0 -Stdio -LogLevel Normal"
	init := map[string]any{}
	for k, v := range b.s.settings.inits["powershell"] {
		if k != "bundlePath" {
			init[k] = v
		}
	}
	return &spec{command: []string{pwsh, "-NoLogo", "-NoProfile", "-NonInteractive", "-ExecutionPolicy", "Bypass", "-Command", inner},
		env: maps.Clone(b.s.settings.envs["powershell"]), init: init}, nil
}

// entryOptions configures a built-in server entry.
type entryOptions struct {
	markers   []string
	excludes  []string
	root      rootFunc
	spawn     func(b *build) (*spec, error)
	names     []string
	args      []string
	recipe    string
	init      map[string]any
	seeds     bool
	untrusted map[string]any
	multiRoot bool
	install   string
	defersTo  string
	declines  func(root string) (bool, []stamp)
}

// entry constructs a built-in server definition with default marker-based root detection and spawning.
func entry(id string, extensions []string, about string, o entryOptions) *server {
	root := o.root
	if root == nil {
		root = markersRoot(o.markers, o.excludes)
	}
	names := o.names
	if len(names) == 0 {
		names = []string{id}
	}
	spawn := o.spawn
	if spawn == nil {
		spawn = simple(id, names, o.args, o.recipe, o.init, o.seeds, o.untrusted)
	}
	return &server{id: id, extensions: extensions, root: root, spawn: spawn, seeds: o.seeds, about: about, multiRoot: o.multiRoot, names: names,
		install: o.install, defersTo: o.defersTo, declines: o.declines}
}

var (
	jsMarkers = []string{"package-lock.json", "bun.lockb", "bun.lock", "pnpm-lock.yaml", "yarn.lock", "package.json", "tsconfig.json"}
	pyMarkers = []string{"pyproject.toml", "setup.py", "setup.cfg", "requirements.txt", "Pipfile", "pyrightconfig.json"}
	tsExts    = []string{".ts", ".tsx", ".js", ".jsx", ".mjs", ".cjs", ".mts", ".cts"}
)

// Built-in language servers in priority order, built on first use. Pinned commands take precedence, and native checkers lead for low
// latency.
var builtins = sync.OnceValue(func() []*server {
	rootTypescript := markersRoot(jsMarkers, []string{"deno.json", "deno.jsonc"})
	return []*server{
		entry("ty", []string{".py", ".pyi"}, "Python: Astral ty", entryOptions{markers: pyMarkers, args: []string{"server"}, recipe: "ty",
			untrusted: map[string]any{"untrustedWorkspace": true}, multiRoot: true, defersTo: "pyright", declines: configuresPyright}),
		entry("pyright", []string{".py", ".pyi"}, "Python: Microsoft pyright", entryOptions{markers: pyMarkers, spawn: spawnPyright, multiRoot: true,
			names: []string{"pyright-langserver", "pyright"}}),
		entry("tsrs", tsExts, "JavaScript/TypeScript: tsrs, TypeScript 7 in Rust", entryOptions{root: rootTypescript, spawn: spawnTsrs,
			names: []string{"tsrs"}, defersTo: "typescript", declines: needsTypeScript6}),
		entry("typescript", tsExts, "JavaScript/TypeScript: typescript-language-server", entryOptions{root: rootTypescript, spawn: spawnTypescript,
			seeds: true, names: []string{"typescript-language-server"}}),
		entry("vue-language-server", []string{".vue"}, "Vue.js: @vue/language-server", entryOptions{root: rootTypescript, spawn: spawnVue,
			names: []string{"vue-language-server"}}),
		entry("svelte-language-server", []string{".svelte"}, "Svelte: svelte-language-server", entryOptions{root: rootTypescript,
			names: []string{"svelteserver", "svelte-language-server"}, args: []string{"--stdio"}, recipe: "svelte-language-server",
			untrusted: map[string]any{"isTrusted": false}}),
		entry("astro-language-server", []string{".astro"}, "Astro: @astrojs/language-server", entryOptions{root: rootTypescript,
			names: []string{"astro-ls", "astro-language-server"}, args: []string{"--stdio"}, recipe: "@astrojs/language-server"}),
		entry("gopls", []string{".go"}, "Go: gopls", entryOptions{markers: []string{"go.work", "go.mod", "go.sum"}, recipe: "gopls"}),
		entry("rust-analyzer", []string{".rs"}, "Rust: rust-analyzer", entryOptions{markers: []string{"Cargo.toml", "Cargo.lock"}, recipe: "rust-analyzer",
			install: "Install rust-analyzer with rustup component add rust-analyzer."}),
		entry("clangd", []string{".c", ".cpp", ".cc", ".cxx", ".h", ".hh", ".hpp", ".hxx"}, "C/C++: clangd", entryOptions{
			markers: []string{"compile_commands.json", "compile_flags.txt", ".clangd"}, args: []string{"--background-index", "--clang-tidy"}, recipe: "clangd",
			install: "Install clangd with your system's package manager, such as apt install clangd or brew install llvm."}),
		entry("bash-language-server", []string{".sh", ".bash", ".zsh", ".ksh"}, "Bash: bash-language-server", entryOptions{spawn: spawnBash, names: []string{"bash-language-server"}}),
		entry("yaml-language-server", []string{".yaml", ".yml"}, "YAML: yaml-language-server", entryOptions{args: []string{"--stdio"},
			recipe: "yaml-language-server"}),
		entry("lua-language-server", []string{".lua"}, "Lua: emmylua_ls or lua-language-server", entryOptions{
			markers: []string{".emmyrc.json", ".luarc.json", ".luarc.jsonc", ".luacheckrc", ".stylua.toml", "stylua.toml", "selene.toml", "selene.yml"},
			names:   []string{"emmylua_ls", "lua-language-server"}, recipe: "lua-language-server",
			install: "Install emmylua_ls with cargo install emmylua_ls, or lua-language-server with your system's package manager, such as brew " +
				"install lua-language-server."}),
		entry("laravel-lsp", []string{".blade.php"}, "Laravel Blade: laravel-lsp, installed with composer global require laravel/lsp", entryOptions{
			markers: []string{"artisan", "composer.json", "composer.lock"}, args: []string{"lsp"}, install: "Install laravel-lsp with composer global require laravel/lsp."}),
		entry("intelephense", []string{".php"}, "PHP: intelephense", entryOptions{markers: []string{"composer.json", "composer.lock", ".php-version"},
			args: []string{"--stdio"}, recipe: "intelephense", init: map[string]any{"telemetry": map[string]any{"enabled": false}}}),
		entry("ocaml-lsp", []string{".ml", ".mli"}, "OCaml: ocaml-lsp", entryOptions{markers: []string{"dune-project", "dune-workspace", ".merlin", "opam"},
			names: []string{"ocamllsp"}, install: "Install ocaml-lsp with opam install ocaml-lsp-server."}),
		entry("dockerfile-ls", []string{".dockerfile", "Dockerfile"}, "Dockerfile: dockerfile-language-server-nodejs", entryOptions{
			names: []string{"docker-langserver"}, args: []string{"--stdio"}, recipe: "dockerfile-language-server-nodejs"}),
		entry("terraform-ls", []string{".tf", ".tfvars"}, "Terraform: terraform-ls", entryOptions{markers: []string{".terraform.lock.hcl", "terraform.tfstate"},
			args: []string{"serve"}, init: map[string]any{"experimentalFeatures": map[string]any{"prefillRequiredFields": true, "validateOnSave": true}},
			install: "Install terraform-ls from HashiCorp, such as brew install hashicorp/tap/terraform-ls."}),
		entry("dart", []string{".dart"}, "Dart: built-in language server", entryOptions{markers: []string{"pubspec.yaml", "analysis_options.yaml"},
			args: []string{"language-server", "--lsp"}, install: "Install the Dart SDK, which includes the dart language server."}),
		entry("haskell-language-server", []string{".hs", ".lhs"}, "Haskell: haskell-language-server", entryOptions{
			markers: []string{"stack.yaml", "cabal.project", "hie.yaml"}, names: []string{"haskell-language-server-wrapper", "haskell-language-server"},
			args: []string{"--lsp"}, install: "Install haskell-language-server with ghcup install hls."}),
		entry("julia", []string{".jl"}, "Julia: LanguageServer.jl", entryOptions{markers: []string{"Project.toml", "Manifest.toml"},
			args:    []string{"--startup-file=no", "--history-file=no", "-e", "using LanguageServer; runserver()"},
			install: "Install Julia, then add the Julia package LanguageServer."}),
		entry("clojure-lsp", []string{".clj", ".cljs", ".cljc", ".edn"}, "Clojure: clojure-lsp", entryOptions{
			markers: []string{"deps.edn", "project.clj", "shadow-cljs.edn", "bb.edn", "build.boot"}, args: []string{"listen"},
			install: "Install clojure-lsp with brew install clojure-lsp/brew/clojure-lsp."}),
		entry("nixd", []string{".nix"}, "Nix: nixd", entryOptions{root: func(file, workspace string) string {
			if root := nearestRoot(file, []string{"flake.nix"}, nil, ""); root != "" {
				return root
			}
			return workspace
		}, install: "Install nixd with nix profile install nixpkgs#nixd."}),
		entry("zls", []string{".zig", ".zon"}, "Zig: zls", entryOptions{markers: []string{"build.zig"}, install: "Install zls with your system's package manager, such as brew install zls."}),
		entry("gleam", []string{".gleam"}, "Gleam: built-in language server", entryOptions{markers: []string{"gleam.toml"}, args: []string{"lsp"}, install: "Install Gleam, which includes the gleam language server."}),
		entry("elixir-ls", []string{".ex", ".exs"}, "Elixir: elixir-ls", entryOptions{markers: []string{"mix.exs", "mix.lock"},
			names: []string{"elixir-ls", "language_server.sh"}, install: "Install elixir-ls with brew install elixir-ls, or from the elixir-ls releases on GitHub."}),
		entry("prisma", []string{".prisma"}, "Prisma: built-in language server", entryOptions{markers: []string{"schema.prisma", "prisma/schema.prisma"},
			args: []string{"language-server"}, install: "Install the Prisma CLI (npm install -g prisma), which includes the prisma language server."}),
		entry("kotlin-language-server", []string{".kt", ".kts"}, "Kotlin: kotlin-language-server", entryOptions{
			markers: []string{"settings.gradle", "settings.gradle.kts", "build.gradle", "build.gradle.kts", "pom.xml"},
			install: "Install kotlin-language-server with brew install kotlin-language-server."}),
		entry("jdtls", []string{".java"}, "Java: Eclipse JDT Language Server", entryOptions{
			markers: []string{"pom.xml", "build.gradle", "build.gradle.kts", ".project", ".classpath", "settings.gradle"}, install: "Install jdtls with brew install jdtls."}),
		entry("powershell", []string{".ps1", ".psm1", ".psd1"}, "PowerShell: PowerShellEditorServices (manual install)", entryOptions{
			markers: []string{"PSScriptAnalyzerSettings.psd1"}, spawn: spawnPowershell, names: []string{"pwsh", "powershell"},
			install: "Install PowerShell, then extract PowerShellEditorServices from GitHub into the profile's lsp folder."}),
	}
})

// matching returns all servers in the slice that handle path, preserving order.
func matching(path string, servers []*server) []*server {
	var out []*server
	for _, s := range servers {
		if s.matches(path) {
			out = append(out, s)
		}
	}
	return out
}

// builtinHandles reports whether any built-in server handles extension.
func builtinHandles(extension string) bool {
	for _, s := range builtins() {
		if slices.Contains(s.extensions, extension) {
			return true
		}
	}
	return false
}

func builtin(id string) bool {
	return slices.ContainsFunc(builtins(), func(s *server) bool { return s.id == id })
}

// spawnCustom builds a spawn function for a user-defined server.
func spawnCustom(id string, command []string, program string) func(b *build) (*spec, error) {
	return func(b *build) (*spec, error) {
		if len(command) == 0 {
			b.s.m.warnOnce("custom:"+id, fmt.Sprintf("Language server %s has no command. Set %s.%s.%s to start it.", id, lspconfig.Servers, id,
				lspconfig.Command))
			return nil, nil
		}
		bin := b.s.m.which(b.s.cfg, fsx.ExpandHome(command[0]))
		if bin == "" {
			b.s.m.warnOnce("custom:"+id, fmt.Sprintf("Language server %s cannot start: executable %s not found on PATH.", id, program))
			return nil, nil
		}
		return b.spec(id, append([]string{bin}, command[1:]...), nil, false), nil
	}
}

// texts extracts a non-empty slice of non-empty strings from v.
func texts(v any) ([]string, bool) {
	var list []any
	switch held := v.(type) {
	case []any:
		list = held
	case []string:
		list = anyList(held)
	}
	if len(list) == 0 {
		return nil, false
	}
	out := make([]string, len(list))
	for i, item := range list {
		s, ok := item.(string)
		if !ok || s == "" {
			return nil, false
		}
		out[i] = s
	}
	return out, true
}

// endings parses file extensions from a string or list in custom server config.
func endings(v any) []string {
	switch held := v.(type) {
	case string:
		return fileTypes(held)
	case []string:
		return fileTypes(strings.Join(held, " "))
	case []any:
		var words []string
		for _, item := range held {
			if item != nil {
				words = append(words, fmt.Sprint(item))
			}
		}
		return fileTypes(strings.Join(words, " "))
	}
	return nil
}

// customs builds server definitions from user-configured entries.
func (m *Servers) customs(entries []serverEntry) []*server {
	var out []*server
	for _, e := range entries {
		if builtin(e.id) {
			continue
		}
		if _, has := e.raw[lspconfig.Extensions]; !has {
			continue
		}
		command := commandOf(e.raw[lspconfig.Command])
		extensions := endings(e.raw[lspconfig.Extensions])
		if len(command) == 0 || len(extensions) == 0 {
			m.logf(zerolog.WarnLevel, "Language server %s checks no file until both %s.%s.%s and %s.%s.%s are set.", e.id, lspconfig.Servers, e.id,
				lspconfig.Command, lspconfig.Servers, e.id, lspconfig.Extensions)
		}
		program := ""
		if len(command) > 0 {
			program = command[0]
		}
		seen := shown{command: commandLineOf(e.written[lspconfig.Command]), types: endings(e.written[lspconfig.Extensions])}
		if words := commandOf(e.written[lspconfig.Command]); len(words) > 0 {
			seen.program = words[0]
		}
		var markers []string
		if list, ok := e.raw[lspconfig.RootMarkers].([]any); ok {
			for _, item := range list {
				if marker := fmt.Sprint(item); item != nil && marker != "" {
					markers = append(markers, marker)
				}
			}
		}
		about := "Custom language server"
		if len(extensions) == 0 {
			about = "Custom language server (inactive until file extensions are configured)"
		}
		if text, ok := e.written[lspconfig.Description].(string); ok && strings.TrimSpace(text) != "" {
			about = strings.TrimSpace(text)
		}
		language, _ := e.raw[lspconfig.LanguageID].(string)
		out = append(out, &server{id: e.id, extensions: extensions, root: markersRoot(markers, nil),
			spawn: spawnCustom(e.id, command, seen.program), about: about, language: language, custom: true, names: []string{program},
			program: program, shown: seen})
	}
	return out
}
