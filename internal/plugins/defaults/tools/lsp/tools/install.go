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

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/packages"
	lspconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/lsp/config"
	"github.com/nickheyer/icebath/v2/internal/terminal"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Ways a recipe installs its server
const (
	npmInstall    = "npm"
	goInstall     = "go"
	pipInstall    = "pip"
	manualInstall = "manual"
)

// How one server package installs and the binary it gives
type recipe struct {
	strategy string
	pkg      string
	bin      string
	extra    []string
}

// The last TypeScript release of the line that ships a JavaScript SDK, which the servers that host TypeScript load
const typescriptSDKPkg = "typescript@6.0.3"

// Recipes by their key. Each names an exact version, as an install fetches from the registry the first time a file needs it and a bare name
// or a range takes whatever was published last
var recipes = map[string]recipe{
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

// Recipe key of a server where the two differ
var recipeOf = map[string]string{"vue-language-server": "@vue/language-server", "astro-language-server": "@astrojs/language-server",
	"dockerfile-ls": "dockerfile-language-server-nodejs", "typescript": "typescript-language-server"}

func recipeKey(server string) string {
	if key, ok := recipeOf[server]; ok {
		return key
	}
	return server
}

// Binary a recipe key gives, the key itself when no recipe names one
func binOf(key string) string {
	if r, ok := recipes[key]; ok && r.bin != "" {
		return r.bin
	}
	return key
}

// Folder the profile's language servers are installed in
func (m *Manager) dir(cfg *config.Config) string {
	return filepath.Join(cfg.ProfileDir(cfg.Profile()), "lsp")
}

// Folder the installed binaries are linked into, made when missing
func (m *Manager) binDir(cfg *config.Config) (string, error) {
	dir := filepath.Join(m.dir(cfg), "bin")
	if err := os.MkdirAll(dir, 0o777); err != nil {
		return dir, err
	}
	m.looksMu.Lock()
	m.bins[cfg.Profile()] = dir
	m.looksMu.Unlock()
	return dir, nil
}

// Folder the installed binaries are linked into as a look for one of them sees it: made the first time it is needed, as an install makes
// it again before it puts anything there
func (m *Manager) madeBinDir(cfg *config.Config) (string, error) {
	dir := filepath.Join(m.dir(cfg), "bin")
	m.looksMu.Lock()
	made := m.bins[cfg.Profile()] == dir
	m.looksMu.Unlock()
	if made {
		return dir, nil
	}
	return m.binDir(cfg)
}

// Names a staged binary may have on this machine, the wrappers Windows runs before the bare name
func candidates(base string) []string {
	if runtime.GOOS != "windows" {
		return []string{base}
	}
	return []string{base + ".cmd", base + ".exe", base + ".bat", base}
}

// Binary of a name that is there already: staged in the profile, npm's own bin folder on Windows, a Python server's environment, then PATH
func (m *Manager) existing(cfg *config.Config, name string) (string, error) {
	return m.fresh(cfg).existing(name)
}

// How long a look at where the programs of a profile's servers are answers the status of its servers, so a program installed outside
// icebath shows within it
const lookFresh = 2 * time.Second

// One look at where the programs of a profile's servers are: the search path its servers start with, made from their environment once,
// and each program looked for on it or among the profile's own, looked for once
type look struct {
	m   *Manager
	cfg *config.Config
	// When it was made and the PATH of this process then, which a look kept for later calls holds to
	made    time.Time
	process string

	mu     sync.Mutex
	path   string
	pathed bool
	// Programs looked for on the search path, and those looked for among the profile's own first, by name, empty for one not there
	found  map[string]string
	staged map[string]string
}

// Look at where the profile's programs are that no other call shares
func (m *Manager) fresh(cfg *config.Config) *look {
	return &look{m: m, cfg: cfg, made: time.Now(), process: os.Getenv("PATH"), found: map[string]string{}, staged: map[string]string{}}
}

// Look at where the profile's programs are that the status of its servers shares: the last one while it is younger than lookFresh, nothing
// here installed a server or changed the servers since and this process's PATH is the same, otherwise a new one
func (m *Manager) recent(cfg *config.Config) *look {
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

// Lets go of the look at where the profile's programs are, once something here installed a server or changed the servers
func (m *Manager) lookAgain(profile string) {
	m.looksMu.Lock()
	defer m.looksMu.Unlock()
	delete(m.looks, profile)
}

// Search path the profile's servers start with, made from their environment the first time it is needed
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

// Full path of the first command of the names on the search path the profile's servers start with, empty when none is there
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

// Binary of a name that is there already: staged in the profile, npm's own bin folder on Windows, a Python server's environment, then PATH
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

// Binary of a name looked for in the places existing names, in their order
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

// Whether a pip recipe gives the binary
func pipBinary(name string) bool {
	for _, r := range recipes {
		if r.strategy == pipInstall && r.bin == name {
			return true
		}
	}
	return false
}

// Installs done by key, each tried once a process unless a user asks again
type installs struct {
	mu      sync.Mutex
	locks   map[string]*sync.Mutex
	results map[string]string
}

// Binary of a recipe: installed when auto says so, otherwise only looked for. Explicit when a user asked, which tries again what failed
// before and installs the package manager's npm whatever lazy installs allow
func (m *Manager) install(ctx context.Context, cfg *config.Config, key string, auto, explicit bool) (string, error) {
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
	// What the install put in place shows at the next reading of how the servers stand
	m.lookAgain(cfg.Profile())
	if err == nil {
		m.installs.mu.Lock()
		m.installs.results[id] = path
		m.installs.mu.Unlock()
	}
	return path, err
}

// Installs one recipe after looking for what is there, by its strategy
func (m *Manager) installRecipe(ctx context.Context, cfg *config.Config, key string, explicit bool) (string, error) {
	r, ok := recipes[key]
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
	m.lacking(ctx, key, lack{say: "icebath has no way to install a server called “" + strategy + "”."})
	return "", nil
}

// What stopped servers from being installed, as an install found it
type lack struct {
	// What the servers need, in a few words such as yarn. Empty when the install failed for another reason
	what string
	// What to do about it, or what happened when nothing is to be done here
	say string
	// The sentence names the server it is about, as the way to install one by hand does
	named bool
	// Setting that gives another way and the value that does it, empty for none
	setting, value string
}

// The lack as a sentence about the servers it holds back: what they need and what to do, the way to install one by hand, or that they could
// not be installed and why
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

// Asks the context of an install to hand what stops it to the user who asked for it, rather than the log
func withLack(ctx context.Context, tell func(lack)) context.Context {
	return context.WithValue(ctx, lackKey{}, tell)
}

type lackKey struct{}

// What stopped the install of a package, handed to the user who asked for the install, otherwise logged
func (m *Manager) lacking(ctx context.Context, pkg string, l lack) {
	if tell, ok := ctx.Value(lackKey{}).(func(lack)); ok {
		tell(l)
		return
	}
	m.logf(zerolog.WarnLevel, "[install] %s", l.text([]string{pkg}))
}

// Recipe as compact JSON for the log
func describe(r recipe) string {
	fields := map[string]any{"strategy": r.strategy, "pkg": r.pkg, "bin": r.bin}
	if r.extra != nil {
		fields["extra_pkgs"] = r.extra
	}
	data, _ := json.Marshal(fields)
	return string(data)
}

// Asks the context of an install to tell its lines to the user who asked for it, rather than the log
func withSay(ctx context.Context, say func(text string)) context.Context {
	return context.WithValue(ctx, sayKey{}, say)
}

type sayKey struct{}

// Line of an install, told to the user who asked for it unless it is a detail, otherwise logged
func (m *Manager) installf(ctx context.Context, level zerolog.Level, format string, args ...any) {
	if say, ok := ctx.Value(sayKey{}).(func(text string)); ok && level >= zerolog.InfoLevel {
		say(fmt.Sprintf(format, args...))
		return
	}
	m.logf(level, "[install] "+format, args...)
}

// Runs one installer child with the runner's environment, its output captured and no input. false once what stopped it is told
func (m *Manager) run(ctx context.Context, cfg *config.Config, runner *packages.Runner, pkg string, timeout time.Duration, name string,
	args ...string) bool {
	limited, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	cmd := runner.Command(limited, name, args...)
	var output bytes.Buffer
	cmd.Stdin, cmd.Stdout, cmd.Stderr = nil, &output, &output
	cmd.WaitDelay = time.Second
	err := cmd.Run()
	tool := runner.Name
	// What the installer said is kept whole in a log of its own, which the failure names, rather than said line by line
	kept := func(said string) string {
		if log := packages.Keep(cfg, "lsp-"+tool, strings.ToValidUTF8(output.String(), "\uFFFD")); log != "" {
			return said + " Its whole output is in " + log + "."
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
		m.lacking(ctx, pkg, lack{say: kept(fmt.Sprintf("%s ended with exit code %d.", tool, exit.ExitCode()))})
		return false
	}
	return true
}

// Links or copies an installed binary into the profile's bin folder, the path to run it by
func (m *Manager) link(cfg *config.Config, target string) (string, error) {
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

// Arguments each Node package manager installs into the profile's folder with
var nodeArgs = map[string]func(dir string) []string{
	"npm": func(dir string) []string {
		return []string{"install", "--prefix", dir, "--silent", "--no-fund", "--no-audit"}
	},
	"pnpm": func(dir string) []string { return []string{"add", "--dir", dir} },
	"yarn": func(dir string) []string { return []string{"--cwd", dir, "add"} },
}

// Node package manager the settings name, empty for one that isn't known so installs fail closed, which is told by the setting as it is
// written
func (m *Manager) nodeManager(ctx context.Context, cfg *config.Config, pkg string) string {
	raw := cfg.GetString(lspconfig.PackageManager)
	pm := strings.ToLower(strings.TrimSpace(raw))
	if raw == "" {
		pm = "npm"
	}
	if _, ok := nodeArgs[pm]; !ok {
		written := strings.TrimSpace(cast.ToString(cfg.Written(lspconfig.PackageManager)))
		m.lacking(ctx, pkg, lack{what: "npm, pnpm or yarn", say: "Set Installer under Advanced in /lsp to one of them, not “" + written + "”.",
			setting: lspconfig.PackageManager, value: "npm"})
		return ""
	}
	return pm
}

// Node, npm or npx of the package manager, or another tool found on the search path of the profile's servers. Empty when it is not there
func (m *Manager) nodeTool(cfg *config.Config, command string) (string, error) {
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

// Installs a Node server with the package manager the settings name into the profile's folder and links its binary
func (m *Manager) installNode(ctx context.Context, cfg *config.Config, pkg, name string, extra []string, explicit bool) (string, error) {
	pm := m.nodeManager(ctx, cfg, pkg)
	if pm == "" {
		return "", nil
	}
	tool, err := m.nodeTool(cfg, pm)
	if err != nil {
		return "", err
	}
	if tool == "" && pm == "npm" {
		if _, err := m.packages.Ensure(ctx, cfg, packages.NPM, packages.Ensuring{Explicit: explicit}); err != nil {
			m.lacking(ctx, pkg, lack{what: "npm", say: "icebath could not set up npm. " + strs.Full(err.Error())})
			return "", nil
		}
		if tool, err = m.nodeTool(cfg, "npm"); err != nil {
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
	args := append(append(nodeArgs[pm](dir), pkg), extra...)
	m.installf(ctx, zerolog.InfoLevel, "Running %s %s", pm, strings.Join(args, " "))
	runner := &packages.Runner{Name: pm, Env: m.packages.EnvFor([]string{packages.NPM}, m.terminal.ChildEnv(cfg, nil))}
	if !m.run(ctx, cfg, runner, pkg, 300*time.Second, tool, args...) {
		return "", nil
	}
	if pm == "npm" {
		if err := m.packages.RecordTree(cfg, dir); err != nil {
			m.installf(ctx, zerolog.DebugLevel, "%s could not be recorded for Update in /programs: %s", dir, err)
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
	m.lacking(ctx, pkg, lack{say: pm + " installed " + pkg + " without the program " + name + "."})
	return "", nil
}

// Installs a Go module with GOBIN at the profile's bin folder
func (m *Manager) installGo(ctx context.Context, cfg *config.Config, pkg, name string) (string, error) {
	goBin := m.which(cfg, "go")
	if goBin == "" {
		m.lacking(ctx, pkg, lack{what: "Go", say: "Install Go, so that it is on your PATH."})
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
	m.lacking(ctx, pkg, lack{say: "Go installed " + pkg + " without the program " + name + "."})
	return "", nil
}

// Installs a Python server in an environment of its own the package manager keeps
func (m *Manager) installPython(ctx context.Context, cfg *config.Config, pkg, name string, explicit bool) (string, error) {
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

// Servers of the profile that are not started, or not with the companion tool their options name, by the rule their start follows: a
// bash-language-server that is not off needs a shellcheck it can run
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
