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
	"time"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/proc"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Pins of the runtimes the host declares itself
//
//go:embed runtimes.json
var runtimesLock []byte

// Node release platform of each target
var nodePlatform = map[string]string{
	"win32-x64":        "win-x64",
	"win32-arm64":      "win-arm64",
	"linux-x64":        "linux-x64",
	"linux-arm64":      "linux-arm64",
	"linux-x64-musl":   "linux-x64-musl",
	"linux-arm64-musl": "linux-arm64-musl",
	"darwin-x64":       "darwin-x64",
	"darwin-arm64":     "darwin-arm64",
}

// The runtimes features share and the host's Python environments run on: Python with uv, Node with npm, Git for Windows and the GitHub CLI
func runtimes() Registrant {
	pins := Pins(runtimesLock)
	return Declared{Tools: []Package{
		python(pins[Python]), uv(pins[UV]), node(pins[Node]), npm(pins[NPM]), git(pins[Git]), gh(pins[GH]),
	}}
}

// Interpreter every Python environment of the package manager is built on: Astral's standalone builds, Termux's own Python with its whole
// closure on Android
func python(pin Pin) Package {
	return Package{
		Name: Python, About: "Runs the Python code of the agent and of the features that need it", Feature: "Code", Optional: true, Pin: pin, NoProbe: true,
		Linked: []string{"python3", "python", "pip3", "pip"},
		Binary: map[string]string{"win32": "python.exe", "posix": "bin/python3"},
		Termux: &Termux{Package: "python", Main: "bin/python3"},
		URLs: func(version, target string) ([]string, error) {
			release, tag, _ := strings.Cut(version, "+")
			if tag == "" {
				return nil, Failure(Python, fmt.Sprintf("The version %s needs its +RELEASE tag, such as 3.14.0+20251010.", version), "")
			}
			triple, ok := RustTriple[target]
			if !ok {
				return nil, fmt.Errorf("There is no download for %s.", target)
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
			triple, ok := RustTriple[target]
			if !ok {
				return nil, fmt.Errorf("There is no download for %s.", target)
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

// Identifier that keeps macOS privacy grants stable across managed Python generations
const pythonIdentifier = "ai.icebath.managed-python"

// Signs the managed Python ad hoc with a stable identifier on macOS, keeping the download's signature when signing fails. codesign is a
// program of this machine run for no profile, found on its search path and given its variables alone
func signPython(bin string) {
	machine := proc.Machine()
	codesign := Which("codesign", machine[pathKey(machine)])
	if codesign == "" {
		log.Info().Msg("macOS codesign is unavailable; using the downloaded Python signature")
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

// Astral's uv everywhere it builds, Termux's own uv with its closure on Android
func uv(pin Pin) Package {
	return Package{
		Name: UV, Ecosystem: "PyPI", Deps: []string{Python}, Internal: true, OffPath: true, Pin: pin, Linked: []string{"uv", "uvx"},
		Binary: map[string]string{"win32": "uv.exe", "posix": "uv"},
		Termux: &Termux{Package: "uv", Main: "bin/uv"},
		URLs: func(version, target string) ([]string, error) {
			triple, ok := RustTriple[target]
			if !ok {
				return nil, fmt.Errorf("There is no download for %s.", target)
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

// Node from nodejs.org, its unofficial builds for musl, and Termux's own Node with its closure on Android
func node(pin Pin) Package {
	return Package{
		Name: Node, About: "Runs JavaScript tools and language servers", Feature: "Code", Pin: pin, Linked: []string{"node"},
		Binary: map[string]string{"win32": "node.exe", "posix": "bin/node"},
		Termux: &Termux{Package: "nodejs", Main: "bin/node"},
		URLs: func(version, target string) ([]string, error) {
			platform, ok := nodePlatform[target]
			if !ok {
				return nil, fmt.Errorf("There is no download for %s.", target)
			}
			ext, base := "tar.xz", "https://nodejs.org/dist"
			if strings.HasPrefix(target, "win32") {
				ext = "zip"
			}
			if Musl[target] {
				base = "https://unofficial-builds.nodejs.org/download/release"
			}
			return []string{fmt.Sprintf("%s/v%s/node-v%s-%s.%s", base, version, version, platform, ext)}, nil
		},
		Latest: func(cfg *config.Config, target, locked string) ([]string, error) { return nodeVersions(cfg) },
		Repair: repairLibatomic,
	}
}

// Environment of the package manager's npm child from base: the Node and npm options of base left out, its cache pinned
func npmEnv(cache string, base map[string]string) map[string]string {
	env := map[string]string{}
	for k, v := range base {
		upper := strings.ToUpper(k)
		if strings.HasPrefix(upper, "NPM_CONFIG_") || upper == "NODE_OPTIONS" || upper == "NODE_PATH" || upper == "NODE_ENV" {
			continue
		}
		env[k] = v
	}
	env["npm_config_cache"] = cache
	return env
}

// npm-cli.js of an npm tree laid out as a global prefix, the way Node ships npm and the way npm installs itself
func npmCLI(root, target string) string {
	if strings.HasPrefix(target, "win32") {
		return filepath.Join(root, "node_modules", "npm", "bin", "npm-cli.js")
	}
	return filepath.Join(root, "lib", "node_modules", "npm", "bin", "npm-cli.js")
}

// Installs an npm tarball into the build's entry as a global package of its own prefix, Node running the npm-cli.js given in the environment
// of the profile installing with its folder first on PATH and a cache of its own: the code npm ended with, and the file keeping all it said
// when it failed
func (b *Build) npmGlobal(node, cli, archive string, flags ...string) (int, string, error) {
	if err := os.MkdirAll(b.Dir, 0o777); err != nil {
		return 0, "", err
	}
	cache, err := os.MkdirTemp("", "icebath-npm-cache-")
	if err != nil {
		return 0, "", err
	}
	defer os.RemoveAll(cache)
	env := npmEnv(cache, b.env)
	key := pathKey(env)
	env[key] = strings.Trim(filepath.Dir(node)+string(os.PathListSeparator)+env[key], string(os.PathListSeparator))
	argv := append([]string{node, cli, "install", "--global", "--prefix", b.Dir, "--no-audit", "--no-fund"}, flags...)
	r, err := run(b.Ctx, command{argv: append(argv, archive), env: env, timeout: 900 * time.Second})
	if err != nil || r.code == 0 {
		return r.code, "", err
	}
	return r.code, keepLog(b.logs, "npm-install", r.stderr+r.stdout), nil
}

// Installs the npm package of the checked tarball into the build's entry as a global package of its own prefix, with the Node and npm the
// package manager keeps; what the package needs comes from the npm registry. A failure keeps all npm said in a log
func (b *Build) NpmInstall(name, archive string) error {
	node, err := b.Binary(Node)
	if err != nil || node == "" || !fsx.IsFile(node) {
		return Failure(name, name+" runs on Node, which is not installed.", "Install node in /programs first.")
	}
	entry, err := b.Entry(NPM)
	if err != nil {
		return err
	}
	cli := npmCLI(entry, b.Target)
	if !fsx.IsFile(cli) {
		return Failure(name, "The installed npm is missing its npm-cli.js.", "Choose Check in /programs, which installs it again.")
	}
	code, output, err := b.npmGlobal(node, cli, archive, "--omit=dev")
	if err != nil || code == 0 {
		return err
	}
	failure := Failure(name, fmt.Sprintf("npm could not install %s. It ended with exit code %d.", name, code),
		"Check the connection to the npm registry, then install "+name+" again in /programs.")
	failure.Log = output
	return failure
}

// npm installed by the Node it extends, offline from the checked tarball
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
				return Failure(NPM, "npm runs on Node, which is not installed.", "Install node in /programs first.")
			}
			entry, err := b.Entry(Node)
			if err != nil {
				return err
			}
			cli := npmCLI(entry, b.Target)
			if !fsx.IsFile(cli) {
				return Failure(NPM, "The installed Node is missing the npm-cli.js that comes with it.",
					"Choose Check in /programs, which installs it again.")
			}
			code, output, err := b.npmGlobal(nodeBin, cli, archive, "--offline", "--ignore-scripts")
			if err != nil || code == 0 {
				return err
			}
			failure := Failure(NPM, fmt.Sprintf("npm could not install itself. It ended with exit code %d.", code), "")
			failure.Log = output
			return failure
		},
	}
}

// npm's package tree under node_modules with Termux shell wrappers for npm and npx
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

// Git for Windows carrying the bash commands run with there, POSIX systems using their own git by choice
func git(pin Pin) Package {
	gaps := map[string]string{}
	for _, target := range Targets {
		if !strings.HasPrefix(target, "win32") {
			gaps[target] = "icebath uses the git of this system there"
		}
	}
	return Package{
		Name: Git, About: "Tracks changes for checkpoints and worktrees", Feature: "Code", Optional: true, Gaps: gaps, Pin: pin, Nested: true,
		Binary: map[string]string{"win32": "cmd/git.exe"},
		URLs: func(version, target string) ([]string, error) {
			tag, build, ok := strings.Cut(version, "+")
			if !ok {
				return nil, fmt.Errorf("The git version %s must be two parts joined by +, such as 2.47.1+1.", version)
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
				return Failure(Git, "The pinned archive is a PortableGit installer, which runs only on Windows.",
					"Prepare git for Windows on a Windows computer. Other systems use their own git.")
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
				return Failure(Git, "The PortableGit installer did not finish within 10 minutes.", "")
			}
			if err != nil {
				return err
			}
			if r.code != 0 {
				return Failure(Git, fmt.Sprintf("The PortableGit installer ended with exit code %d and said nothing. The usual causes are a full disk, "+
					"a path too long for Windows or an antivirus program holding a file.", r.code), "")
			}
			return nil
		},
		Env: func(entry, target string) Env {
			return Env{Path: []string{filepath.Join(entry, "cmd"), filepath.Join(entry, "usr", "bin")}}
		},
	}
}

// The GitHub CLI, whose libc independent Linux build serves musl too, Termux's own build with its closure on Android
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
				return nil, fmt.Errorf("There is no download for the operating system %s.", osName)
			}
			archName, ok := map[string]string{"x64": "amd64", "arm64": "arm64"}[arch]
			if !ok {
				return nil, fmt.Errorf("There is no download for the processor type %s.", arch)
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
