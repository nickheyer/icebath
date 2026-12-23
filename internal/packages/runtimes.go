package packages

import (
	"bytes"
	"cmp"
	"context"
	_ "embed"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/proc"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Embedded default pins for core runtimes.
//
//go:embed runtimes.json
var runtimesLock []byte

// Node.js distribution platform names keyed by icebath target.
var nodePlatform = sync.OnceValue(func() map[string]string {
	return map[string]string{
		"win32-x64":        "win-x64",
		"win32-arm64":      "win-arm64",
		"linux-x64":        "linux-x64",
		"linux-arm64":      "linux-arm64",
		"linux-x64-musl":   "linux-x64-musl",
		"linux-arm64-musl": "linux-arm64-musl",
		"darwin-x64":       "darwin-x64",
		"darwin-arm64":     "darwin-arm64",
	}
})

// runtimes registers the core shared runtimes: Python, uv, Node, npm, Git for Windows, and gh.
func runtimes() Registrant {
	pins := Pins(runtimesLock)
	return Declared{Tools: []Package{
		python(pins[Python]), uv(pins[UV]), node(pins[Node]), npm(pins[NPM]), git(pins[Git]), gh(pins[GH]), pnpm(pins[PNPM]), just(pins[Just]),
	}}
}

// pnpm defines the pnpm package manager: its native executable (@pnpm/exe.<platform>) plus the launcher package's dist folder, which
// holds the node-gyp the executable looks for beside itself to build dependencies that ship a binding.gyp. Its store, metadata cache,
// and state stay inside icebath's program store rather than the user's XDG folders.
func pnpm(pin Pin) Package {
	return Package{
		Name: PNPM, About: "Installs Node packages with pnpm for features set to use it", Feature: "Code", Optional: true, Pin: pin,
		Ecosystem: "npm", Project: "pnpm", Deps: []string{Node}, Linked: []string{"pnpm"}, Nested: true,
		Binary: map[string]string{"win32": "pnpm.exe", "posix": "pnpm"},
		URLs: func(version, target string) ([]string, error) {
			platform := strings.Replace(target, "linux-arm64-bionic", "android-arm64", 1)
			return []string{fmt.Sprintf("https://registry.npmjs.org/@pnpm/exe.%s/-/exe.%s-%s.tgz", platform, platform, version),
				fmt.Sprintf("https://registry.npmjs.org/pnpm/-/pnpm-%s.tgz", version)}, nil
		},
		Unpack: func(b *Build, archive string) error {
			if err := Extract(archive, b.Dir); err != nil {
				return err
			}
			inner := filepath.Join(b.Dir, "package")
			if dist := filepath.Join(inner, "dist"); fsx.IsDir(dist) {
				// The launcher package contributes only its dist folder.
				if err := fsx.Retry(func() error { return os.Rename(dist, filepath.Join(b.Dir, "dist")) }); err != nil {
					return err
				}
			} else {
				items, err := os.ReadDir(inner)
				if err != nil {
					return err
				}
				for _, item := range items {
					if err := fsx.Retry(func() error { return os.Rename(filepath.Join(inner, item.Name()), filepath.Join(b.Dir, item.Name())) }); err != nil {
						return err
					}
				}
			}
			return removeTree(inner)
		},
		Env: func(entry, target string) Env {
			cache := filepath.Join(filepath.Dir(entry), ".pnpm")
			return Env{Path: []string{entry}, Vars: map[string]string{"pnpm_config_store_dir": filepath.Join(cache, "store"),
				"pnpm_config_cache_dir": filepath.Join(cache, "cache"), "pnpm_config_state_dir": filepath.Join(cache, "state")}}
		},
		Latest: func(cfg *config.Config, target, locked string) ([]string, error) {
			latest, err := NpmLatest(cfg, "pnpm")
			if err != nil || latest == "" {
				return nil, err
			}
			return []string{latest}, nil
		},
	}
}

// just defines the just command runner from its GitHub releases. The Linux builds are static musl executables, which Termux runs too.
func just(pin Pin) Package {
	return Package{
		Name: Just, About: "Runs project tasks from a justfile", Feature: "Code", Optional: true, Pin: pin, Linked: []string{"just"},
		Ecosystem: "crates.io", Project: "just",
		Binary: map[string]string{"win32": "just.exe", "posix": "just"},
		URLs: func(version, target string) ([]string, error) {
			if target == Bionic {
				target = "linux-arm64"
			}
			triple, ok := RustTriple()[target]
			if !ok {
				return nil, fmt.Errorf("no download available for %s", target)
			}
			triple = strings.Replace(triple, "-unknown-linux-gnu", "-unknown-linux-musl", 1)
			ext := "tar.gz"
			if strings.HasPrefix(target, "win32") {
				ext = "zip"
			}
			return []string{fmt.Sprintf("https://github.com/casey/just/releases/download/%s/just-%s-%s.%s", version, version, triple, ext)}, nil
		},
		Digest: func(cfg *config.Config, version, url string) (string, error) {
			digests, err := GitHubDigests(cfg, "casey/just", version)
			if err != nil {
				return "", err
			}
			return digests[url[strings.LastIndex(url, "/")+1:]], nil
		},
		Latest: func(cfg *config.Config, target, locked string) ([]string, error) {
			return GitHubTags(cfg, "casey/just", "")
		},
	}
}

// python defines the managed Python runtime (python-build-standalone, or Termux on Android).
func python(pin Pin) Package {
	return Package{
		Name: Python, About: "Runs Python code for the agent and for features that need it", Feature: "Code", Optional: true, Pin: pin, NoProbe: true,
		Linked: []string{"python3", "python", "pip3", "pip"},
		Binary: map[string]string{"win32": "python.exe", "posix": "bin/python3"},
		Termux: &Termux{Package: "python", Main: "bin/python3"},
		URLs: func(version, target string) ([]string, error) {
			release, tag, _ := strings.Cut(version, "+")
			if tag == "" {
				return nil, Failure(Python, fmt.Sprintf("Version %s requires a +RELEASE tag (for example, 3.14.0+20251010).", version), "")
			}
			triple, ok := RustTriple()[target]
			if !ok {
				return nil, fmt.Errorf("no download available for %s", target)
			}
			return []string{fmt.Sprintf("https://github.com/astral-sh/python-build-standalone/releases/download/%s/cpython-%s+%s-%s-install_only.tar.gz",
				tag, release, tag, triple)}, nil
		},
		Latest: func(cfg *config.Config, target, locked string) ([]string, error) {
			if !strings.Contains(locked, "+") {
				return nil, nil
			}
			release, _, _ := strings.Cut(locked, "+")
			minor, ok := strs.MinorVersion(release)
			if !ok {
				return nil, nil
			}
			triple, ok := RustTriple()[target]
			if !ok {
				return nil, fmt.Errorf("no download available for %s", target)
			}
			return standaloneVersions(cfg, minor, triple)
		},
		Stage: func(b *Build) error {
			if err := Flatten(b.Dir); err != nil {
				return err
			}
			if runtime.GOOS == "darwin" {
				signPython(filepath.Join(b.Dir, "bin", "python3"))
			}
			if b.Target == "win32-arm64" {
				if err := os.Remove(filepath.Join(b.Dir, "vcruntime140_1.dll")); err != nil && !os.IsNotExist(err) {
					return err
				}
			}
			if strings.HasPrefix(b.Target, "win32") {
				return fsx.Copy(filepath.Join(b.Dir, "python.exe"), filepath.Join(b.Dir, "python3.exe"))
			}
			return nil
		},
		Verify: func(entry, target string, standard func() string) string {
			if reason := standard(); reason != "" || !strings.HasPrefix(target, "win32") {
				return reason
			}
			alias, err := os.ReadFile(filepath.Join(entry, "python3.exe"))
			if err != nil {
				return "python3.exe is missing beside python.exe"
			}
			if original, err := os.ReadFile(filepath.Join(entry, "python.exe")); err != nil || !bytes.Equal(alias, original) {
				return "python3.exe differs from python.exe"
			}
			return ""
		},
	}
}

// Code-signing identifier preserving macOS privacy permissions across managed Python updates.
const pythonIdentifier = "ai.icebath.managed-python"

// signPython ad-hoc signs the managed macOS Python binary with a stable identifier.
func signPython(bin string) {
	machine := proc.Machine()
	codesign := Which("codesign", machine[pathKey(machine)])
	if codesign == "" {
		log.Info().Msg("macOS codesign is unavailable, using the downloaded Python signature")
		return
	}
	text := func(r result, fallback string) string { return strings.TrimSpace(cmp.Or(r.stderr, r.stdout, fallback)) }
	signed, err := run(context.Background(), command{argv: []string{codesign, "--force", "--deep", "--sign", "-", "--timestamp=none", "--identifier", pythonIdentifier,
		"--requirements", fmt.Sprintf(`=designated => identifier "%s"`, pythonIdentifier), bin}, env: machine})
	switch {
	case err != nil:
		log.Warn().Msgf("could not sign managed Python %s: %s", bin, err)
		return
	case signed.code != 0:
		log.Warn().Msgf("could not stably sign managed Python %s: %s", bin, text(signed, "codesign failed"))
		return
	}
	verified, err := run(context.Background(), command{argv: []string{codesign, "--verify", "--deep", "--strict", bin}, env: machine})
	switch {
	case err != nil:
		log.Warn().Msgf("could not sign managed Python %s: %s", bin, err)
	case verified.code != 0:
		log.Warn().Msgf("macOS signature verification failed for managed Python %s: %s", bin, text(verified, "verification failed"))
	}
}

// uv defines the managed uv Python package manager.
func uv(pin Pin) Package {
	return Package{
		Name: UV, Ecosystem: "PyPI", Deps: []string{Python}, Internal: true, OffPath: true, Pin: pin, Linked: []string{"uv", "uvx"},
		Binary: map[string]string{"win32": "uv.exe", "posix": "uv"},
		Termux: &Termux{Package: "uv", Main: "bin/uv"},
		URLs: func(version, target string) ([]string, error) {
			triple, ok := RustTriple()[target]
			if !ok {
				return nil, fmt.Errorf("no download available for %s", target)
			}
			ext := "tar.gz"
			if strings.HasPrefix(target, "win32") {
				ext = "zip"
			}
			return []string{fmt.Sprintf("https://github.com/astral-sh/uv/releases/download/%s/uv-%s.%s", version, triple, ext)}, nil
		},
		Latest: func(cfg *config.Config, target, locked string) ([]string, error) {
			return GitHubTags(cfg, "astral-sh/uv", "")
		},
	}
}

// node defines the managed Node.js runtime.
func node(pin Pin) Package {
	return Package{
		Name: Node, About: "Runs JavaScript tools and language servers", Feature: "Code", Pin: pin, Linked: []string{"node"},
		Binary: map[string]string{"win32": "node.exe", "posix": "bin/node"},
		Termux: &Termux{Package: "nodejs", Main: "bin/node"},
		URLs: func(version, target string) ([]string, error) {
			platform, ok := nodePlatform()[target]
			if !ok {
				return nil, fmt.Errorf("no download available for %s", target)
			}
			ext, base := "tar.xz", "https://nodejs.org/dist"
			if strings.HasPrefix(target, "win32") {
				ext = "zip"
			}
			if Musl()[target] {
				base = "https://unofficial-builds.nodejs.org/download/release"
			}
			return []string{fmt.Sprintf("%s/v%s/node-v%s-%s.%s", base, version, version, platform, ext)}, nil
		},
		Latest: func(cfg *config.Config, target, locked string) ([]string, error) { return nodeVersions(cfg) },
		Repair: repairLibatomic,
	}
}

// npmEnv clears inherited Node and npm variables and sets npm_config_cache.
func npmEnv(cache, home string, base map[string]string) map[string]string {
	env := map[string]string{}
	for k, v := range base {
		upper := strings.ToUpper(k)
		if strings.HasPrefix(upper, "NPM_CONFIG_") || upper == "NODE_OPTIONS" || upper == "NODE_PATH" || upper == "NODE_ENV" {
			continue
		}
		env[k] = v
	}
	env["npm_config_cache"] = cache
	// The user's npmrc (registry, auth) still applies. icebath's own npmrc replaces ~/.npmrc when it exists.
	if npmrc := userNpmrc(func(name string) string { return getenvFold(base, name) }, home); npmrc != "" && fsx.IsFile(npmrc) {
		env["npm_config_userconfig"] = npmrc
	}
	return env
}

// getenvFold returns base's value for name, matching names case-insensitively on Windows.
func getenvFold(base map[string]string, name string) string {
	if v, ok := base[name]; ok || runtime.GOOS != "windows" {
		return v
	}
	for k, v := range base {
		if strings.EqualFold(k, name) {
			return v
		}
	}
	return ""
}

// npmCLI returns the path to npm-cli.js inside a global Node or npm prefix.
func npmCLI(root, target string) string {
	if strings.HasPrefix(target, "win32") {
		return filepath.Join(root, "node_modules", "npm", "bin", "npm-cli.js")
	}
	return filepath.Join(root, "lib", "node_modules", "npm", "bin", "npm-cli.js")
}

// npmGlobal installs an npm tarball into b.Dir as an isolated global prefix.
func (b *Build) npmGlobal(node, cli, archive string, flags ...string) (int, string, error) {
	if err := os.MkdirAll(b.Dir, 0o777); err != nil {
		return 0, "", err
	}
	cache, err := os.MkdirTemp("", "icebath-npm-cache-")
	if err != nil {
		return 0, "", err
	}
	defer os.RemoveAll(cache)
	env := npmEnv(cache, b.host.dir(), b.env)
	key := pathKey(env)
	env[key] = strings.Trim(filepath.Dir(node)+string(os.PathListSeparator)+env[key], string(os.PathListSeparator))
	argv := append([]string{node, cli, "install", "--global", "--prefix", b.Dir, "--no-audit", "--no-fund"}, flags...)
	r, err := run(b.Ctx, command{argv: append(argv, archive), env: env, timeout: 900 * time.Second})
	if err != nil || r.code == 0 {
		return r.code, "", err
	}
	return r.code, keepLog(b.logs, "npm-install", r.stderr+r.stdout), nil
}

// NpmInstall installs an npm tarball globally into b.Dir using managed Node and npm.
func (b *Build) NpmInstall(name, archive string) error {
	node, err := b.Binary(Node)
	if err != nil || node == "" || !fsx.IsFile(node) {
		return Failure(name, name+" requires Node, which is not installed.", "Install it first with /programs install "+Node+".")
	}
	entry, err := b.Entry(NPM)
	if err != nil {
		return err
	}
	cli := npmCLI(entry, b.Target)
	if !fsx.IsFile(cli) {
		return Failure(name, "Installed npm is missing npm-cli.js.", "/programs check "+NPM+" reinstalls it.")
	}
	code, output, err := b.npmGlobal(node, cli, archive, "--omit=dev")
	if err != nil || code == 0 {
		return err
	}
	failure := Failure(name, fmt.Sprintf("npm failed to install %s (exit code %d).", name, code),
		"Check network access to the npm registry, then reinstall it with /programs install "+name+".")
	failure.Log = output
	return failure
}

// npm defines the managed npm CLI package.
func npm(pin Pin) Package {
	return Package{
		Name: NPM, About: "Installs the JavaScript packages tools need", Feature: "Code", Ecosystem: "npm", Deps: []string{Node}, Pin: pin, Nested: true,
		NoProbe: true, Linked: []string{"npm", "npx"},
		Binary: map[string]string{"win32": "npm.cmd", "posix": "bin/npm"},
		URLs: func(version, target string) ([]string, error) {
			return []string{fmt.Sprintf("%snpm/-/npm-%s.tgz", npmPublic, version)}, nil
		},
		Latest: func(cfg *config.Config, target, locked string) ([]string, error) {
			latest, err := NpmLatest(cfg, NPM)
			if err != nil {
				return nil, err
			}
			return []string{latest}, nil
		},
		Unpack: func(b *Build, archive string) error {
			if OnAndroid(b.Target) {
				return npmBionic(b, archive)
			}
			nodeBin, err := b.Binary(Node)
			if err != nil || nodeBin == "" || !fsx.IsFile(nodeBin) {
				return Failure(NPM, "npm requires Node, which is not installed.", "Install it first with /programs install "+Node+".")
			}
			entry, err := b.Entry(Node)
			if err != nil {
				return err
			}
			cli := npmCLI(entry, b.Target)
			if !fsx.IsFile(cli) {
				return Failure(NPM, "Installed Node is missing its bundled npm-cli.js.",
					"/programs check "+Node+" reinstalls it.")
			}
			code, output, err := b.npmGlobal(nodeBin, cli, archive, "--offline", "--ignore-scripts")
			if err != nil || code == 0 {
				return err
			}
			failure := Failure(NPM, fmt.Sprintf("npm failed to install itself (exit code %d).", code), "")
			failure.Log = output
			return failure
		},
	}
}

// npmBionic unpacks npm on Termux and creates shell wrappers for npm and npx.
func npmBionic(b *Build, archive string) error {
	unpacked := filepath.Join(b.Dir, ".unpacked")
	if err := Extract(archive, unpacked); err != nil {
		return err
	}
	lib := filepath.Join(b.Dir, "lib", "node_modules", "npm")
	if err := os.MkdirAll(filepath.Dir(lib), 0o777); err != nil {
		return err
	}
	if err := os.Rename(filepath.Join(unpacked, "package"), lib); err != nil {
		return err
	}
	if err := os.Remove(unpacked); err != nil {
		return err
	}
	bin := filepath.Join(b.Dir, "bin")
	if err := os.Mkdir(bin, 0o777); err != nil {
		return err
	}
	for _, name := range []string{"npm", "npx"} {
		script := "#!/data/data/com.termux/files/usr/bin/sh\nhere=\"$(cd \"$(dirname \"$0\")\" && pwd)\"\n" +
			fmt.Sprintf("exec node \"$here/../lib/node_modules/npm/bin/%s-cli.js\" \"$@\"\n", name)
		if err := os.WriteFile(filepath.Join(bin, name), []byte(script), 0o755); err != nil {
			return err
		}
	}
	return nil
}

// git defines PortableGit for Windows (POSIX platforms use system git).
func git(pin Pin) Package {
	gaps := map[string]string{}
	for _, target := range Targets {
		if !strings.HasPrefix(target, "win32") {
			gaps[target] = "icebath uses system git"
		}
	}
	return Package{
		Name: Git, About: "Tracks changes for checkpoints and worktrees", Feature: "Code", Optional: true, Gaps: gaps, Pin: pin, Nested: true,
		Binary: map[string]string{"win32": "cmd/git.exe"},
		URLs: func(version, target string) ([]string, error) {
			tag, build, ok := strings.Cut(version, "+")
			if !ok {
				return nil, fmt.Errorf("git version %s must use + separator (for example, 2.47.1+1)", version)
			}
			arch := "64-bit"
			if strings.HasSuffix(target, "arm64") {
				arch = "arm64"
			}
			return []string{fmt.Sprintf("https://github.com/git-for-windows/git/releases/download/v%s.windows.%s/PortableGit-%s.%s-%s.7z.exe",
				tag, build, tag, build, arch)}, nil
		},
		Latest: func(cfg *config.Config, target, locked string) ([]string, error) {
			tags, err := GitHubTags(cfg, "git-for-windows/git", "v")
			if err != nil {
				return nil, err
			}
			var out []string
			for _, tag := range tags {
				if base, build, ok := strings.Cut(tag, ".windows."); ok {
					out = append(out, base+"+"+build)
				}
			}
			return out, nil
		},
		Unpack: func(b *Build, archive string) error {
			if runtime.GOOS != "windows" {
				return Failure(Git, "The pinned archive is a PortableGit installer, which only runs on Windows.",
					"Build git for Windows on a Windows system. Other systems use their own git.")
			}
			removeQuiet(b.Dir)
			if err := os.MkdirAll(b.Dir, 0o777); err != nil {
				return err
			}
			work, err := os.MkdirTemp(filepath.Dir(b.Dir), ".sfx-")
			if err != nil {
				return err
			}
			defer os.RemoveAll(work)
			exe := filepath.Join(work, filepath.Base(archive))
			if err := fsx.Copy(archive, exe); err != nil {
				return err
			}
			r, err := run(b.Ctx, command{argv: []string{exe, "-o" + b.Dir, "-y"}, env: proc.Machine(), timeout: 600 * time.Second})
			if err == errTimedOut {
				return Failure(Git, "PortableGit installer timed out after 10 minutes.", "")
			}
			if err != nil {
				return err
			}
			if r.code != 0 {
				return Failure(Git, fmt.Sprintf("PortableGit installer exited with code %d without output (common causes: full disk, "+
					"path length limit, or antivirus lock).", r.code), "")
			}
			return nil
		},
		Env: func(entry, target string) Env {
			return Env{Path: []string{filepath.Join(entry, "cmd"), filepath.Join(entry, "usr", "bin")}}
		},
	}
}

// gh defines the managed GitHub CLI package.
func gh(pin Pin) Package {
	return Package{
		Name: GH, About: "Signs in to GitHub and reads pull requests", Feature: "Code", Ecosystem: "Go", Project: "github.com/cli/cli/v2",
		Optional: true, Pin: pin, Linked: []string{"gh"},
		Binary: map[string]string{"win32": "bin/gh.exe", "posix": "bin/gh"},
		Termux: &Termux{Package: "gh", Main: "bin/gh"},
		URLs: func(version, target string) ([]string, error) {
			osName, arch, _ := strings.Cut(strings.TrimSuffix(target, "-musl"), "-")
			platform, ok := map[string]string{"win32": "windows", "linux": "linux", "darwin": "macOS"}[osName]
			if !ok {
				return nil, fmt.Errorf("no download available for OS %s", osName)
			}
			archName, ok := map[string]string{"x64": "amd64", "arm64": "arm64"}[arch]
			if !ok {
				return nil, fmt.Errorf("no download available for architecture %s", arch)
			}
			ext := "tar.gz"
			if osName == "win32" || osName == "darwin" {
				ext = "zip"
			}
			return []string{fmt.Sprintf("https://github.com/cli/cli/releases/download/v%s/gh_%s_%s_%s.%s", version, version, platform, archName, ext)}, nil
		},
		Latest: func(cfg *config.Config, target, locked string) ([]string, error) {
			return GitHubTags(cfg, "cli/cli", "v")
		},
	}
}
