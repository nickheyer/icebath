package tools

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog"
	"github.com/spf13/cast"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/packages"
	lspconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/lsp/config"
	"github.com/lotekrelay/icebath/v2/internal/terminal"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Server installation strategies.
const (
	npmInstall    = "npm"
	goInstall     = "go"
	pipInstall    = "pip"
	manualInstall = "manual"
)

// recipe defines how to install an LSP server and locate its binary.
type recipe struct {
	strategy string
	pkg      string
	bin      string
	extra    []string
}

// Last TypeScript 6.x SDK package loaded by TypeScript-based servers.
const typescriptSDKPkg = "typescript@6.0.3"

// Pinned installation recipes keyed by server/package name, built on first use.
var recipes = sync.OnceValue(func() map[string]recipe {
	return map[string]recipe{
		"ty":                                {pipInstall, "ty==0.0.112", "ty", nil},
		"pyright":                           {npmInstall, "pyright@1.1.414", "pyright-langserver", nil},
		"tsrs":                              {npmInstall, "tsrs@7.1.0-beta.tsrs3", "tsrs", nil},
		"typescript-language-server":        {npmInstall, "typescript-language-server@6.0.2", "typescript-language-server", []string{typescriptSDKPkg}},
		"@vue/language-server":              {npmInstall, "@vue/language-server@2.2.12", "vue-language-server", []string{typescriptSDKPkg}},
		"svelte-language-server":            {npmInstall, "svelte-language-server@0.18.5", "svelteserver", nil},
		"@astrojs/language-server":          {npmInstall, "@astrojs/language-server@2.17.3", "astro-ls", nil},
		"yaml-language-server":              {npmInstall, "yaml-language-server@2.0.0", "yaml-language-server", nil},
		"bash-language-server":              {npmInstall, "bash-language-server@5.8.1", "bash-language-server", nil},
		"intelephense":                      {npmInstall, "intelephense@1.18.5", "intelephense", nil},
		"dockerfile-language-server-nodejs": {npmInstall, "dockerfile-language-server-nodejs@0.15.0", "docker-langserver", nil},
		"gopls":                             {goInstall, "golang.org/x/tools/gopls@v0.24.0", "gopls", nil},
		"rust-analyzer":                     {manualInstall, "", "rust-analyzer", nil},
		"clangd":                            {manualInstall, "", "clangd", nil},
		"lua-language-server":               {manualInstall, "", "lua-language-server", nil},
		"laravel-lsp":                       {manualInstall, "", "laravel-lsp", nil},
		"powershell":                        {manualInstall, "", "pwsh", nil},
	}
})

// recipeKey returns the recipe key for a server ID, which is the ID itself unless the two differ.
func recipeKey(server string) string {
	switch server {
	case "vue-language-server":
		return "@vue/language-server"
	case "astro-language-server":
		return "@astrojs/language-server"
	case "dockerfile-ls":
		return "dockerfile-language-server-nodejs"
	case "typescript":
		return "typescript-language-server"
	}
	return server
}

// binOf returns the binary name for a recipe key, defaulting to the key itself.
func binOf(key string) string {
	if r, ok := recipes()[key]; ok && r.bin != "" {
		return r.bin
	}
	return key
}

// dir returns the profile's LSP installation directory.
func (m *Servers) dir(cfg *config.Config) string {
	return filepath.Join(cfg.ProfileDir(cfg.Profile()), "lsp")
}

// binDir returns the profile's LSP bin directory, creating it if needed.
func (m *Servers) binDir(cfg *config.Config) (string, error) {
	dir := filepath.Join(m.dir(cfg), "bin")
	if err := os.MkdirAll(dir, 0o777); err != nil {
		return dir, err
	}
	m.looksMu.Lock()
	m.bins[cfg.Profile()] = dir
	m.looksMu.Unlock()
	return dir, nil
}

// madeBinDir returns the profile's LSP bin directory, creating it once per profile.
func (m *Servers) madeBinDir(cfg *config.Config) (string, error) {
	dir := filepath.Join(m.dir(cfg), "bin")
	m.looksMu.Lock()
	made := m.bins[cfg.Profile()] == dir
	m.looksMu.Unlock()
	if made {
		return dir, nil
	}
	return m.binDir(cfg)
}

// candidates returns platform-specific executable filenames for base.
func candidates(base string) []string {
	if runtime.GOOS != "windows" {
		return []string{base}
	}
	return []string{base + ".cmd", base + ".exe", base + ".bat", base}
}

// existing locates an already-installed binary for name.
func (m *Servers) existing(cfg *config.Config, name string) (string, error) {
	return m.fresh(cfg).existing(name)
}

// Cache lifetime for binary lookups used by status reporting.
const lookFresh = 2 * time.Second

// look caches PATH and binary lookup results for a profile.
type look struct {
	m   *Servers
	cfg *config.Config
	// Creation time and process PATH when the cache was created.
	made    time.Time
	process string

	mu     sync.Mutex
	path   string
	pathed bool
	// Cached binary paths keyed by name; empty string means not found.
	found  map[string]string
	staged map[string]string
}

// fresh creates an unshared binary lookup cache.
func (m *Servers) fresh(cfg *config.Config) *look {
	return &look{m: m, cfg: cfg, made: time.Now(), process: os.Getenv("PATH"), found: map[string]string{}, staged: map[string]string{}}
}

// recent returns a cached lookup if it is still within lookFresh and PATH has not changed.
func (m *Servers) recent(cfg *config.Config) *look {
	profile, process := cfg.Profile(), os.Getenv("PATH")
	m.looksMu.Lock()
	defer m.looksMu.Unlock()
	if l := m.looks[profile]; l != nil && l.process == process && time.Since(l.made) < lookFresh {
		return l
	}
	l := m.fresh(cfg)
	m.looks[profile] = l
	return l
}

// lookAgain invalidates the cached binary lookup for profile.
func (m *Servers) lookAgain(profile string) {
	m.looksMu.Lock()
	defer m.looksMu.Unlock()
	delete(m.looks, profile)
}

// searchPath returns the child environment's PATH for this profile.
func (l *look) searchPath() string {
	l.mu.Lock()
	path, pathed := l.path, l.pathed
	l.mu.Unlock()
	if pathed {
		return path
	}
	env := l.m.terminal.ChildEnv(l.cfg, nil)
	key, _ := terminal.PathKey(env)
	l.mu.Lock()
	defer l.mu.Unlock()
	if !l.pathed {
		l.path, l.pathed = env[key], true
	}
	return l.path
}

// which returns the first executable found on searchPath for names.
func (l *look) which(names ...string) string {
	for _, name := range names {
		l.mu.Lock()
		path, looked := l.found[name]
		l.mu.Unlock()
		if !looked {
			path = packages.Which(name, l.searchPath())
			l.mu.Lock()
			l.found[name] = path
			l.mu.Unlock()
		}
		if path != "" {
			return path
		}
	}
	return ""
}

// existing locates an already-installed binary for name.
func (l *look) existing(name string) (string, error) {
	l.mu.Lock()
	path, looked := l.staged[name]
	l.mu.Unlock()
	if looked {
		return path, nil
	}
	path, err := l.lookFor(name)
	if err != nil {
		return "", err
	}
	l.mu.Lock()
	l.staged[name] = path
	l.mu.Unlock()
	return path, nil
}

// lookFor searches staged bins, Python tool environments, and PATH for name.
func (l *look) lookFor(name string) (string, error) {
	m, cfg := l.m, l.cfg
	bin, err := m.madeBinDir(cfg)
	if err != nil {
		return "", err
	}
	bases := []string{filepath.Join(bin, name)}
	if runtime.GOOS == "windows" {
		bases = append(bases, filepath.Join(m.dir(cfg), "node_modules", ".bin", name))
	}
	for _, base := range bases {
		for _, staged := range candidates(base) {
			if fsx.Executable(staged) {
				return staged, nil
			}
		}
	}
	if pipBinary(name) {
		path, found, err := m.packages.PythonTool(cfg, "lsp-"+name, name)
		if err != nil {
			m.logf(zerolog.WarnLevel, "[install] cannot read Python server %s: %s", name, err)
		} else if found {
			return path, nil
		}
	}
	suffixes := []string{""}
	if runtime.GOOS == "windows" {
		suffixes = []string{".cmd", ".exe", ".bat", ""}
	}
	for _, suffix := range suffixes {
		if path := l.which(name + suffix); path != "" {
			return path, nil
		}
	}
	return "", nil
}

// pipBinary reports whether any pip recipe produces name.
func pipBinary(name string) bool {
	for _, r := range recipes() {
		if r.strategy == pipInstall && r.bin == name {
			return true
		}
	}
	return false
}

// installs deduplicates server installation attempts per profile and recipe key.
type installs struct {
	mu      sync.Mutex
	locks   map[string]*sync.Mutex
	results map[string]string
}

// install returns the binary path for key, installing it if auto is true.
func (m *Servers) install(ctx context.Context, cfg *config.Config, key string, auto, explicit bool) (string, error) {
	if !auto {
		return m.existing(cfg, binOf(key))
	}
	id := cfg.Profile() + "\x00" + key
	m.installs.mu.Lock()
	if path, ok := m.installs.results[id]; ok && (!explicit || path != "") {
		m.installs.mu.Unlock()
		return path, nil
	}
	lock := m.installs.locks[id]
	if lock == nil {
		lock = &sync.Mutex{}
		m.installs.locks[id] = lock
	}
	m.installs.mu.Unlock()
	lock.Lock()
	defer lock.Unlock()
	m.installs.mu.Lock()
	path, ok := m.installs.results[id]
	m.installs.mu.Unlock()
	if ok && (!explicit || path != "") {
		return path, nil
	}
	path, err := m.installRecipe(ctx, cfg, key, explicit)
	// Invalidate cached binary lookups after installation.
	m.lookAgain(cfg.Profile())
	if err == nil {
		m.installs.mu.Lock()
		m.installs.results[id] = path
		m.installs.mu.Unlock()
	}
	return path, err
}

// installRecipe locates or installs a server according to its recipe.
func (m *Servers) installRecipe(ctx context.Context, cfg *config.Config, key string, explicit bool) (string, error) {
	r, ok := recipes()[key]
	if !ok {
		return m.which(cfg, key), nil
	}
	strategy := r.strategy
	if strategy == "" {
		strategy = manualInstall
	}
	name := r.bin
	if name == "" {
		name = key
	}
	if found, err := m.existing(cfg, name); err != nil || found != "" {
		return found, err
	}
	switch strategy {
	case manualInstall:
		m.installf(ctx, zerolog.DebugLevel, "%s requires manual install (recipe=%s)", key, describe(r))
		return "", nil
	case npmInstall:
		return m.installNode(ctx, cfg, r.pkg, name, r.extra, explicit)
	case goInstall:
		return m.installGo(ctx, cfg, r.pkg, name)
	case pipInstall:
		return m.installPython(ctx, cfg, r.pkg, name, explicit)
	}
	m.lacking(ctx, key, lack{say: "Unknown install strategy “" + strategy + "”."})
	return "", nil
}

// lack describes why a server installation could not proceed.
type lack struct {
	// Missing prerequisite (for example "yarn"), or empty for other failures.
	what string
	// Remediation instructions or failure explanation.
	say string
	// True when say already includes the server name.
	named bool
	// Optional config setting and value to resolve the issue.
	setting, value string
}

// text formats the failure message for the given server names.
func (l lack) text(servers []string) string {
	names := strs.And(servers)
	switch {
	case l.named:
		return l.say
	case l.what == "":
		return strings.TrimSpace(names + " could not be installed. " + l.say)
	case len(servers) == 1:
		return names + " needs " + l.what + ". " + l.say
	}
	return names + " need " + l.what + ". " + l.say
}

// withLack attaches a callback to ctx for reporting installation blockers directly to the caller.
func withLack(ctx context.Context, tell func(lack)) context.Context {
	return context.WithValue(ctx, lackKey{}, tell)
}

type lackKey struct{}

// lacking reports an installation blocker via the context callback or logs a warning.
func (m *Servers) lacking(ctx context.Context, pkg string, l lack) {
	if tell, ok := ctx.Value(lackKey{}).(func(lack)); ok {
		tell(l)
		return
	}
	m.logf(zerolog.WarnLevel, "[install] %s", l.text([]string{pkg}))
}

// describe formats a recipe as compact JSON for logging.
func describe(r recipe) string {
	fields := map[string]any{"strategy": r.strategy, "pkg": r.pkg, "bin": r.bin}
	if r.extra != nil {
		fields["extra_pkgs"] = r.extra
	}
	data, _ := json.Marshal(fields)
	return string(data)
}

// withSay attaches a callback to ctx for streaming installation progress messages.
func withSay(ctx context.Context, say func(text string)) context.Context {
	return context.WithValue(ctx, sayKey{}, say)
}

type sayKey struct{}

// installf sends an info-level message to the caller's progress callback or logs it.
func (m *Servers) installf(ctx context.Context, level zerolog.Level, format string, args ...any) {
	if say, ok := ctx.Value(sayKey{}).(func(text string)); ok && level >= zerolog.InfoLevel {
		say(fmt.Sprintf(format, args...))
		return
	}
	m.logf(level, "[install] "+format, args...)
}

// run executes an installer command with timeout, saving output on failure.
func (m *Servers) run(ctx context.Context, cfg *config.Config, runner *packages.Runner, pkg string, timeout time.Duration, name string,
	args ...string) bool {
	limited, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	cmd := runner.Command(limited, name, args...)
	var output bytes.Buffer
	cmd.Stdin, cmd.Stdout, cmd.Stderr = nil, &output, &output
	cmd.WaitDelay = time.Second
	err := cmd.Run()
	tool := runner.Name
	// Save full installer output to a log file and reference it in the error message.
	kept := func(said string) string {
		if log := packages.Keep(cfg, "lsp-"+tool, strings.ToValidUTF8(output.String(), "\uFFFD")); log != "" {
			return said + " Full output saved to " + log + "."
		}
		return said
	}
	if limited.Err() == context.DeadlineExceeded {
		m.lacking(ctx, pkg, lack{say: kept("Installing with " + tool + " took longer than " + strs.Span(timeout) + ", so it was stopped.")})
		return false
	}
	if err != nil {
		exit, exited := errors.AsType[*exec.ExitError](err)
		if !exited {
			m.lacking(ctx, pkg, lack{say: tool + " could not be started. The error was: " + strs.Sentence(err.Error())})
			return false
		}
		said := fmt.Sprintf("%s ended with exit code %d.", tool, exit.ExitCode())
		where := m.dir(cfg)
		if !fsx.IsDir(where) {
			where = ""
		}
		if held := m.packages.HeldBack(ctx, runner, name, where, output.String()); held != "" {
			said = held
		}
		m.lacking(ctx, pkg, lack{say: kept(said)})
		return false
	}
	return true
}

// managedBinary returns the installed managed program's executable, or "" when it is not installed.
func (m *Servers) managedBinary(name string) string {
	if got, err := m.packages.Installed(name, false); err == nil && got != nil {
		return got.Binary
	}
	return ""
}

// link symlinks or copies target into the profile's bin directory.
func (m *Servers) link(cfg *config.Config, target string) (string, error) {
	bin, err := m.binDir(cfg)
	if err != nil {
		return "", err
	}
	link := filepath.Join(bin, filepath.Base(target))
	if !fsx.Exists(link) {
		if os.Symlink(target, link) != nil && fsx.Copy(target, link) != nil {
			return target, nil
		}
	}
	if fsx.Exists(link) {
		return link, nil
	}
	return target, nil
}

// Installation command arguments for supported Node package managers, built on first use.
var nodeArgs = sync.OnceValue(func() map[string]func(dir string) []string {
	return map[string]func(dir string) []string{
		"npm": func(dir string) []string {
			return []string{"install", "--prefix", dir, "--silent", "--no-fund", "--no-audit"}
		},
		"pnpm": func(dir string) []string { return []string{"add", "--dir", dir} },
		"yarn": func(dir string) []string { return []string{"--cwd", dir, "add"} },
	}
})

// nodeManager validates and returns the configured Node package manager, or empty if unknown.
func (m *Servers) nodeManager(ctx context.Context, cfg *config.Config, pkg string) string {
	raw := cfg.GetString(lspconfig.PackageManager)
	pm := strings.ToLower(strings.TrimSpace(raw))
	if raw == "" {
		pm = "npm"
	}
	if _, ok := nodeArgs()[pm]; !ok {
		written := strings.TrimSpace(cast.ToString(cfg.Written(lspconfig.PackageManager)))
		m.lacking(ctx, pkg, lack{what: "npm, pnpm or yarn", say: "Set Installer under Advanced in /lsp to one of them, not “" + written + "”.",
			setting: lspconfig.PackageManager, value: "npm"})
		return ""
	}
	return pm
}

// nodeTool resolves a Node toolchain executable or falls back to PATH.
func (m *Servers) nodeTool(cfg *config.Config, command string) (string, error) {
	if strings.ContainsAny(command, `/\`) {
		if runtime.GOOS == "windows" {
			if fsx.IsFile(command) {
				return command, nil
			}
			return "", nil
		}
		return m.which(cfg, command), nil
	}
	base := strings.ToLower(command)
	for _, suffix := range []string{".cmd", ".exe", ".ps1"} {
		base = strings.TrimSuffix(base, suffix)
	}
	pkg := map[string]string{"node": packages.Node, "npm": packages.NPM, "npx": packages.NPM}[base]
	if pkg == "" {
		return m.which(cfg, command), nil
	}
	got, err := m.packages.Installed(pkg, false)
	if err != nil || got == nil || got.Binary == "" {
		return "", err
	}
	if base != "npx" {
		return got.Binary, nil
	}
	names := []string{"npx"}
	if runtime.GOOS == "windows" {
		names = []string{"npx.cmd", "npx.exe", "npx"}
	}
	for _, name := range names {
		if candidate := filepath.Join(filepath.Dir(got.Binary), name); fsx.IsFile(candidate) {
			return candidate, nil
		}
	}
	return "", nil
}

// installNode installs an npm package into the profile's LSP directory and links its binary.
func (m *Servers) installNode(ctx context.Context, cfg *config.Config, pkg, name string, extra []string, explicit bool) (string, error) {
	pm := m.nodeManager(ctx, cfg, pkg)
	if pm == "" {
		return "", nil
	}
	tool, err := m.nodeTool(cfg, pm)
	if err != nil {
		return "", err
	}
	// pnpm is the user's own when one is on PATH, otherwise the managed copy, which is set up like npm when neither exists.
	managed := map[string]string{"npm": packages.NPM, "pnpm": packages.PNPM}[pm]
	if tool == "" && pm == "pnpm" {
		tool = m.managedBinary(packages.PNPM)
	}
	if tool == "" && managed != "" {
		if _, err := m.packages.Ensure(ctx, cfg, managed, packages.Ensuring{Explicit: explicit}); err != nil {
			m.lacking(ctx, pkg, lack{what: pm, say: "icebath could not set up " + pm + ". " + strs.Full(err.Error())})
			return "", nil
		}
		if pm == "pnpm" {
			tool = m.managedBinary(packages.PNPM)
		} else if tool, err = m.nodeTool(cfg, "npm"); err != nil {
			return "", err
		}
	}
	if tool == "" {
		m.lacking(ctx, pkg, lack{what: pm, say: "Install " + pm + ", or set Installer under Advanced in /lsp to npm.", setting: lspconfig.PackageManager,
			value: "npm"})
		return "", nil
	}
	if _, err := m.binDir(cfg); err != nil {
		return "", err
	}
	dir := m.dir(cfg)
	// The managed pnpm brings its own store and Node; any other installer runs beside the managed Node and npm.
	env := []string{packages.NPM}
	if pm == "pnpm" && tool == m.managedBinary(packages.PNPM) {
		env = []string{packages.PNPM}
	}
	runner := &packages.Runner{Name: pm, Env: m.packages.EnvFor(env, m.terminal.ChildEnv(cfg, nil))}
	specs := append([]string{pkg}, extra...)
	hold, check := m.releaseHold(ctx, cfg, runner, pm, tool, dir, specs)
	args := append(append(nodeArgs()[pm](dir), specs...), hold...)
	m.installf(ctx, zerolog.InfoLevel, "Running %s %s", pm, strings.Join(args, " "))
	if !m.run(ctx, cfg, runner, pkg, 300*time.Second, tool, args...) {
		return "", nil
	}
	// A release age exception covers only its own exact versions: anything else younger than the hold that came in with it is refused.
	if check != nil {
		young, err := check.Check(ctx, cfg, runner, tool)
		if len(young) > 0 {
			said := "Did not install " + pkg + ": its release age exception would also bring in " + strs.And(young) + ", newer than the " +
				"minimum release age. Add them to Release age exceptions in /config to allow them as well."
			if err != nil {
				said += " " + strs.Full(err.Error())
			}
			m.lacking(ctx, pkg, lack{say: said})
			return "", nil
		}
	}
	if pm == "npm" {
		if err := m.packages.RecordTree(cfg, dir); err != nil {
			m.installf(ctx, zerolog.DebugLevel, "%s could not be recorded for /programs update: %s", dir, err)
		}
	}
	for _, found := range candidates(filepath.Join(dir, "node_modules", ".bin", name)) {
		if !fsx.Exists(found) {
			continue
		}
		if ext := strings.ToLower(filepath.Ext(found)); runtime.GOOS == "windows" && (ext == ".cmd" || ext == ".bat") {
			return found, nil
		}
		return m.link(cfg, found)
	}
	m.lacking(ctx, pkg, lack{say: pm + " installed " + pkg + ", but binary " + name + " was not found."})
	return "", nil
}

// installGo installs a Go module into the profile's LSP bin directory.
func (m *Servers) installGo(ctx context.Context, cfg *config.Config, pkg, name string) (string, error) {
	goBin := m.which(cfg, "go")
	if goBin == "" {
		m.lacking(ctx, pkg, lack{what: "Go", say: "Install Go and ensure it is on your PATH."})
		return "", nil
	}
	bin, err := m.binDir(cfg)
	if err != nil {
		return "", err
	}
	m.installf(ctx, zerolog.InfoLevel, "Running go install %s into %s", pkg, bin)
	env := m.terminal.ChildEnv(cfg, nil)
	env["GOBIN"] = bin
	if !m.run(ctx, cfg, &packages.Runner{Name: "go", Env: env}, pkg, 600*time.Second, goBin, "install", pkg) {
		return "", nil
	}
	path := filepath.Join(bin, name)
	if runtime.GOOS == "windows" {
		path = strings.TrimSuffix(path, filepath.Ext(path)) + ".exe"
	}
	if fsx.Exists(path) {
		return path, nil
	}
	m.lacking(ctx, pkg, lack{say: "Go installed " + pkg + ", but binary " + name + " was not found."})
	return "", nil
}

// installPython installs a Python server in a dedicated managed environment.
func (m *Servers) installPython(ctx context.Context, cfg *config.Config, pkg, name string, explicit bool) (string, error) {
	if _, err := m.packages.Environment(ctx, cfg, packages.EnvironmentOptions{Name: "lsp-" + name, Requirements: []string{pkg}, Explicit: explicit,
		Timeout: 300 * time.Second, Executable: name}); err != nil {
		m.lacking(ctx, pkg, lack{say: "icebath could not set up a Python environment. " + strs.Full(err.Error())})
		return "", nil
	}
	path, found, err := m.packages.PythonTool(cfg, "lsp-"+name, name)
	if err != nil || !found {
		return "", err
	}
	return path, nil
}

// warnings returns configuration warnings for active servers, such as missing shellcheck.
func (l *look) warnings(s *service) []string {
	const bash = "bash-language-server"
	if s.settings.disabled[bash] {
		return nil
	}
	if _, text := shellcheckWarning(shellcheckOf(s.settings.inits[bash], l.which)); text != "" {
		return []string{text}
	}
	return nil
}
