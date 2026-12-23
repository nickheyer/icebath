package approvals

import (
	"archive/tar"
	"archive/zip"
	"bufio"
	"bytes"
	"compress/bzip2"
	"compress/gzip"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"github.com/klauspost/compress/zstd"
	"github.com/pelletier/go-toml/v2"
	"github.com/ulikunitz/xz"

	installer "github.com/lotekrelay/icebath/v2/internal/install"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Package specifier suffixes across pip/uv/pipx (PEP 508), npm/cargo/brew/scoop (@), apt/dnf/pacman/apk (=/-/:), globs, fragments, and archive extensions.

var (
	// Valid suffix delimiter immediately after a package name.
	specRest = lazyRegexp(`^(?:\s*(?:===?|[<>!~]=|[<>=@\[;,:^#/+*?])|[-_.]v?[0-9]|-$|-(?:bin|git)(?:$|[^a-z0-9])|\.(?:` +
		`deb|udeb|ipk|rpm|apk|whl|egg|tar|tgz|tbz2?|txz|tzst|zip|gem|crate|nupkg|msi|msix|appx|appxbundle|pkg|dmg|snap|flatpak|flatpakref|` +
		`xbps|git|json|ya?ml|toml|rb|x86_64|i[3-6]86|noarch|aarch64|armv7hl|armhfp|ppc64le|s390x|src|amd64|arm64)(?:$|[^a-z0-9]))`)
	// GitHub owner/repository shorthand supported by npm, pnpm, yarn, and bun.
	repoShorthand = lazyRegexp(`^[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+(?:#.*)?$`)
	// Package archive filename extensions.
	packageFile = lazyRegexp(`\.(?:deb|udeb|ipk|opk|rpm|apk|whl|egg|tar(?:\.[a-z0-9]+)?|tgz|tbz2?|txz|tzst|zip|gem|crate|nupkg|msi|msix|` +
		`appx|appxbundle|pkg|snap|flatpak|xbps)$`)
	// Gem metadata name field.
	gemName = lazyRegexp(`(?m)^name:\s*(\S+)`)
	// MSIX or AppX Identity Name attribute.
	appxName = lazyRegexp(`<Identity[^>]*\sName="([^"]+)"`)
	// URL/VCS scheme prefixes fetched by package managers.
	remotePrefixes = []string{"git+", "git@", "git:", "github:", "gitlab:", "bitbucket:", "gist:", "hg+", "svn+", "bzr+", "http:", "https:",
		"ftp:", "ssh:", "s3:", "gs:"}
	// Name assignments in setup.py or gemspec files.
	assignedName = lazyRegexp(`(?m)\bname\s*=\s*["']([^"']+)["']`)
	// Metadata Name/Package/pkgname fields in wheel, sdist, deb, Alpine, and Arch manifests.
	metadataName = lazyRegexp(`(?mi)^(?:name|package|pkgname)\s*[:=]\s*(\S+)`)
	// Package ID element in NuGet or Chocolatey nuspec XML.
	nuspecID = lazyRegexp(`(?i)<id>\s*([^<\s]+)\s*</id>`)
)

// Interpreters capable of running a package manager module (such as `python -m pip`).
var pythons = lazyRegexp(`^(?:python[0-9.]*|py|pypy[0-9.]*)$`)

// Cached package names and origin flags derived from the current program path.
var published struct {
	sync.Mutex
	of     string
	names  []string
	method installer.Method
}

// runtimePackages resolves lowercase package aliases for icebath (binary name, PyPI/WinGet names, installer stamp, system package DB) and how it was installed.
func packageNames() ([]string, installer.Method) {
	published.Lock()
	defer published.Unlock()
	if published.names != nil && published.of == program {
		return published.names, published.method
	}
	names := []string{}
	add := func(name string) {
		if name = strings.ToLower(strings.TrimSpace(name)); name != "" && name != "." && !slices.Contains(names, name) {
			names = append(names, name)
		}
	}
	method := installer.Loose
	if program != "" {
		add(strings.TrimSuffix(filepath.Base(program), ".exe"))
		add(installer.PyPIName)
		add(installer.WinGetID)
		in := installer.Of(context.Background(), program)
		add(in.Package)
		add(in.Stamp.Package)
		// Include system package database owner in addition to any local installer stamp. A binary without a stamp, or with the install
		// script's stamp, already had its owner looked up and adopted as in.Package, so the package managers are asked once.
		if in.Stamp.Method != installer.Loose && in.Stamp.Method != installer.Script {
			if _, pkg := installer.Owner(program); pkg != "" {
				add(pkg)
			}
		}
		method = in.Method
	}
	published.of, published.names, published.method = program, names, method
	return names, method
}

// isPkgNameChar reports whether byte b can be part of a normalized package name.
func nameByte(c byte) bool {
	return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '_' || c == '-' || c == '.'
}

// specRemainder returns the suffix after name (case-insensitive, PEP 503 separator normalized), or false if spec does not start with name.
func cutPackage(spec, name string) (string, bool) {
	separator := func(c byte) bool { return c == '-' || c == '_' || c == '.' }
	i, j := 0, 0
	for j < len(name) {
		if i >= len(spec) {
			return "", false
		}
		if separator(name[j]) {
			if !separator(spec[i]) {
				return "", false
			}
			for j < len(name) && separator(name[j]) {
				j++
			}
			for i < len(spec) && separator(spec[i]) {
				i++
			}
			continue
		}
		a, b := spec[i], name[j]
		if a >= 'A' && a <= 'Z' {
			a += 'a' - 'A'
		}
		if a != b {
			return "", false
		}
		i++
		j++
	}
	return spec[i:], true
}

// isRemoteSpec reports whether text is a remote URL/VCS specifier rather than a local path or bare package name.
func remoteSpec(text string) bool {
	lower := strings.ToLower(text)
	return strings.Contains(lower, "://") || slices.ContainsFunc(remotePrefixes, func(p string) bool { return strings.HasPrefix(lower, p) })
}

// specTargets extracts candidate `<name>[suffix]` components from a package spec, URI path segments, fragments, or local paths.
func specParts(spec string) []string {
	parts := []string{spec}
	add := func(part string) {
		if part != "" && !slices.Contains(parts, part) {
			parts = append(parts, part)
		}
	}
	for at := strings.IndexByte(spec, ':'); at >= 0; {
		add(spec[at+1:])
		next := strings.IndexByte(spec[at+1:], ':')
		if next < 0 {
			break
		}
		at += next + 1
	}
	pieces := strings.FieldsFunc(spec, func(r rune) bool { return r == '/' || r == '\\' })
	if len(pieces) == 0 {
		return parts
	}
	if !remoteSpec(spec) && !repoShorthand().MatchString(spec) {
		pieces = pieces[len(pieces)-1:]
	}
	for _, piece := range pieces {
		add(piece)
		base, fragment, _ := strings.Cut(piece, "#")
		base, _, _ = strings.Cut(base, "?")
		add(base)
		for _, field := range strings.FieldsFunc(fragment, func(r rune) bool { return r == '&' }) {
			if value, ok := strings.CutPrefix(field, "egg="); ok {
				add(value)
			}
		}
	}
	return parts
}

// specNamesRuntime reports whether a package specifier matches any known icebath package name, glob pattern, or package archive name.
func specNames(spec string) bool {
	spec = strings.TrimSpace(spec)
	if spec == "" {
		return false
	}
	names, _ := packageNames()
	for _, part := range specParts(spec) {
		for _, name := range names {
			if rest, ok := cutPackage(part, name); ok && (rest == "" || specRest().MatchString(strings.ToLower(rest))) {
				return true
			}
			if strings.ContainsAny(part, "*?[") {
				head := strings.ToLower(part)
				if at := strings.IndexAny(head, "=<>!~@;, "); at > 0 {
					head = head[:at]
				}
				if ok, err := path.Match(head, name); err == nil && ok {
					return true
				}
			}
		}
	}
	return false
}

// textNamesPackage reports whether text (such as a lockfile or Brewfile) contains any icebath package name as a standalone identifier.
func mentionsPackage(text string) bool {
	names, _ := packageNames()
	for i := 0; i < len(text); i++ {
		if i > 0 && nameByte(text[i-1]) {
			continue
		}
		for _, name := range names {
			rest, ok := cutPackage(text[i:], name)
			if !ok {
				continue
			}
			if rest == "" || !nameByte(rest[0]) || rest[0] == '.' && (len(rest) == 1 || !nameByte(rest[1])) || specRest().MatchString(strings.ToLower(rest)) {
				return true
			}
		}
	}
	return false
}

// pkgManager defines package-removal/upgrade/install subcommands, option behaviors, and install-location checks for one package manager.
type manager struct {
	named, all, options []string
	installs, locked    []string
	owns                func(path string) bool
}

// programUnder reports whether the running binary lies under a path containing sub (case-folded).
func placedIn(markers ...string) func(string) bool {
	return func(path string) bool {
		path = strings.ToLower(filepath.ToSlash(path))
		return slices.ContainsFunc(markers, func(marker string) bool { return strings.Contains(path, marker) })
	}
}

// inSystemTree reports whether the running binary sits under system directories (/usr or /opt outside /usr/local).
func systemOwned(path string) bool {
	path = filepath.ToSlash(path)
	if strings.HasPrefix(path, "/usr/local/") {
		return false
	}
	return strings.HasPrefix(path, "/usr/") || strings.HasPrefix(path, "/bin/") || strings.HasPrefix(path, "/sbin/") || strings.HasPrefix(path, "/opt/")
}

// inPythonTree reports whether the running binary lives in a pip/uv-managed environment or matches pip installer metadata.
func pythonOwned(path string) bool {
	if placedIn("/site-packages/", "/dist-packages/", "/venv/", "/.venv/", "/virtualenvs/", "/envs/", "/conda", "/pyenv/", "/python")(path) {
		return true
	}
	_, method := packageNames()
	return method == installer.Pip
}

// Subcommands for JS package managers that install the current directory project when given no explicit package arguments.
var (
	npmLocked  = []string{"install", "i", "ci", "install-clean", "isntall", "add", "update", "up", "upgrade"}
	nodeOwned  = placedIn("/node_modules/", "/pnpm/", "/yarn/", "/.bun/")
	npmInstall = []string{"install", "i", "add", "ci", "update", "upgrade", "up", "link", "install-test", "it"}
)

var managers = map[string]manager{
	"brew":     {named: []string{"uninstall", "remove", "rm", "reinstall", "upgrade", "unlink", "install"}, all: []string{"upgrade"}, installs: []string{"install", "reinstall", "upgrade"}, locked: []string{"bundle"}, owns: placedIn("/cellar/", "/caskroom/", "/homebrew/", "/linuxbrew/")},
	"apt":      {named: []string{"remove", "purge", "reinstall", "upgrade", "install", "autoremove"}, all: []string{"upgrade", "full-upgrade", "dist-upgrade"}, installs: []string{"install", "reinstall", "upgrade"}, owns: systemOwned},
	"apt-get":  {named: []string{"remove", "purge", "reinstall", "upgrade", "install", "autoremove"}, all: []string{"upgrade", "dist-upgrade"}, installs: []string{"install", "reinstall", "upgrade"}, owns: systemOwned},
	"aptitude": {named: []string{"remove", "purge", "reinstall", "upgrade", "safe-upgrade", "full-upgrade", "install"}, all: []string{"upgrade", "safe-upgrade", "full-upgrade"}, installs: []string{"install", "reinstall"}, owns: systemOwned},
	"dpkg":     {options: []string{"-r", "--remove", "-P", "--purge", "-i", "--install"}, owns: systemOwned},
	"dnf":      {named: []string{"remove", "erase", "reinstall", "upgrade", "update", "downgrade", "swap", "install"}, all: []string{"upgrade", "update", "distro-sync", "upgrade-minimal"}, installs: []string{"install", "reinstall", "upgrade", "update", "downgrade", "swap"}, owns: systemOwned},
	"yum":      {named: []string{"remove", "erase", "reinstall", "upgrade", "update", "downgrade", "swap", "install", "localinstall"}, all: []string{"upgrade", "update", "distro-sync"}, installs: []string{"install", "localinstall", "reinstall", "upgrade", "update", "downgrade", "swap"}, owns: systemOwned},
	"microdnf": {named: []string{"remove", "reinstall", "upgrade", "update", "install"}, all: []string{"upgrade", "update"}, installs: []string{"install", "reinstall", "upgrade", "update"}, owns: systemOwned},
	"rpm":      {options: []string{"-e", "--erase", "-U", "--upgrade", "-F", "--freshen", "--reinstall", "-i", "--install"}, owns: systemOwned},
	"zypper":   {named: []string{"remove", "rm", "update", "up", "install", "in"}, all: []string{"update", "up", "dup", "dist-upgrade"}, installs: []string{"install", "in", "update", "up"}, owns: systemOwned},
	"pacman":   {options: []string{"-R", "--remove", "-S", "--sync", "-U", "--upgrade"}, owns: systemOwned},
	"yay":      {options: []string{"-R", "--remove", "-S", "--sync", "-U", "--upgrade"}, owns: systemOwned},
	"paru":     {options: []string{"-R", "--remove", "-S", "--sync", "-U", "--upgrade"}, owns: systemOwned},
	"apk":      {named: []string{"del", "add", "fix"}, all: []string{"upgrade"}, installs: []string{"add", "fix"}, owns: systemOwned},
	"snap":     {named: []string{"remove", "refresh", "revert", "disable", "install"}, all: []string{"refresh"}, installs: []string{"install", "refresh"}, owns: placedIn("/snap/")},
	"flatpak":  {named: []string{"uninstall", "remove", "update", "install"}, all: []string{"update"}, installs: []string{"install", "update"}, owns: placedIn("/flatpak/")},
	"nix-env":  {options: []string{"-e", "--uninstall", "-u", "--upgrade", "-i", "--install"}, owns: placedIn("/nix/store/")},
	"nix":      {named: []string{"remove", "upgrade", "install"}, all: []string{"upgrade"}, installs: []string{"install", "upgrade"}, owns: placedIn("/nix/store/")},
	"port":     {named: []string{"uninstall", "upgrade", "deactivate", "install"}, all: []string{"upgrade"}, installs: []string{"install", "upgrade"}, owns: placedIn("/opt/local/")},
	"pkg":      {named: []string{"delete", "remove", "uninstall", "upgrade", "install", "add"}, all: []string{"upgrade"}, installs: []string{"install", "add", "upgrade"}, owns: placedIn("/usr/local/", "com.termux")},
	"scoop":    {named: []string{"uninstall", "update", "reset", "install"}, all: []string{"update"}, installs: []string{"install", "update"}, locked: []string{"import"}, owns: placedIn("/scoop/apps/", "/scoop/shims/")},
	"winget":   {named: []string{"uninstall", "remove", "rm", "upgrade", "update", "install", "add"}, all: []string{"upgrade", "update"}, installs: []string{"install", "add", "upgrade", "update"}, locked: []string{"import"}, owns: placedIn("/winget/")},
	"choco":    {named: []string{"uninstall", "upgrade", "install"}, all: []string{"upgrade"}, installs: []string{"install", "upgrade"}, owns: placedIn("/chocolatey/")},
	"npm":      {named: []string{"uninstall", "remove", "rm", "un", "r", "unlink", "update", "upgrade", "up", "install", "i", "add", "ci", "link"}, all: []string{"update", "upgrade", "up"}, installs: npmInstall, locked: npmLocked, owns: nodeOwned},
	"pnpm":     {named: []string{"uninstall", "remove", "rm", "un", "update", "upgrade", "up", "add", "install", "i", "link"}, all: []string{"update", "upgrade", "up"}, installs: npmInstall, locked: npmLocked, owns: nodeOwned},
	"yarn":     {named: []string{"remove", "upgrade", "add", "install", "up", "link"}, all: []string{"upgrade", "up"}, installs: npmInstall, locked: append(slices.Clone(npmLocked), ""), owns: nodeOwned},
	"bun":      {named: []string{"remove", "rm", "update", "add", "install", "i", "link"}, all: []string{"update"}, installs: npmInstall, locked: npmLocked, owns: nodeOwned},
	"pip":      {named: []string{"uninstall", "install", "download"}, installs: []string{"install"}, owns: pythonOwned},
	"pip3":     {named: []string{"uninstall", "install"}, installs: []string{"install"}, owns: pythonOwned},
	"pipx":     {named: []string{"uninstall", "reinstall", "upgrade", "install", "inject", "uninject", "runpip"}, all: []string{"upgrade-all", "reinstall-all", "uninstall-all"}, installs: []string{"install", "reinstall", "upgrade", "inject"}, locked: []string{"install-all"}, owns: placedIn("/pipx/")},
	"uv":       {named: []string{"uninstall", "install", "upgrade", "add", "remove", "sync"}, all: []string{"upgrade"}, installs: []string{"install", "upgrade", "add", "sync"}, locked: []string{"sync"}, owns: func(path string) bool { return placedIn("/uv/tools/")(path) || pythonOwned(path) }},
	"cargo":    {named: []string{"uninstall", "install", "binstall"}, installs: []string{"install", "binstall"}, owns: placedIn("/.cargo/bin/")},
	"gem":      {named: []string{"uninstall", "install", "update"}, all: []string{"update"}, installs: []string{"install", "update"}, owns: placedIn("/gems/")},
	"mas":      {named: []string{"uninstall", "upgrade"}, all: []string{"upgrade"}, owns: placedIn("/applications/")},
	"pkgin":    {named: []string{"remove", "rm", "upgrade", "install"}, all: []string{"upgrade", "full-upgrade"}, installs: []string{"install"}, owns: systemOwned},
	"opkg":     {named: []string{"remove", "upgrade", "install"}, all: []string{"upgrade"}, installs: []string{"install", "upgrade"}, owns: systemOwned},
	"emerge":   {options: []string{"-C", "--unmerge", "-c", "--depclean", "-u", "--update"}, owns: systemOwned},
	// Option-driven package managers with operands directly naming target packages without a subcommand.
	"xbps-remove": {named: []string{""}, owns: systemOwned},
	"pkg_delete":  {named: []string{""}, owns: systemOwned},
	"pkgrm":       {named: []string{""}, owns: systemOwned},
}

// Two-word subcommand prefixes where the second word determines the operation.
var subcommandGroups = map[string][]string{"uv": {"pip", "tool"}, "nix": {"profile"}, "brew": {"cask"}}

// Semantic role of a package manager flag's value.
const (
	// Path to a requirements file (each line is a spec).
	requirementsValue = iota + 1
	// Path or URI to a package archive, project directory, or package specifier.
	sourceValue
	// Path to an imported package list (such as a Brewfile or winget import file).
	listValue
)

// Per-manager flags with values inspected for package references.
var valueOptions = map[string]map[string]int{
	"pip":    {"-r": requirementsValue, "--requirement": requirementsValue, "-e": sourceValue, "--editable": sourceValue},
	"pip3":   {"-r": requirementsValue, "--requirement": requirementsValue, "-e": sourceValue, "--editable": sourceValue},
	"uv":     {"-r": requirementsValue, "--requirement": requirementsValue, "--requirements": requirementsValue, "-e": sourceValue, "--editable": sourceValue, "--from": sourceValue, "--with": sourceValue, "--with-editable": sourceValue, "--with-requirements": requirementsValue},
	"pipx":   {"--spec": sourceValue, "--editable": sourceValue, "-e": sourceValue},
	"cargo":  {"--path": sourceValue, "--git": sourceValue},
	"winget": {"--id": sourceValue, "--name": sourceValue, "--manifest": sourceValue, "-m": sourceValue, "-i": listValue, "--import-file": listValue},
	"brew":   {"--file": listValue},
	"gem":    {"--file": listValue, "-g": listValue},
}

// Managers expecting local package file operands rather than registry names under install options.
var fileOperands = strs.Set("dpkg", "rpm", "pacman", "yay", "paru")

// pkgArg pairs an argument's primary text with all expanded spellings to evaluate.
type managerWord struct {
	first string
	all   []string
}

// packageManagerRemovesRuntime reports whether a package manager command uninstalls, upgrades, or installs a package/project targeting icebath, returning (matched, unread).
func (rd *reading) uninstalls(w *walk, name string, args []string, depth int) bool {
	if program == "" {
		return false
	}
	if pythons().MatchString(name) {
		return rd.module(w, args, depth)
	}
	m, ok := managers[name]
	if !ok {
		return false
	}
	words := make([]managerWord, 0, len(args))
	for _, arg := range args {
		var all []string
		for _, s := range rd.spell(arg, depth) {
			all = append(all, s.text)
		}
		first := ""
		if len(all) > 0 {
			first = all[0]
		}
		words = append(words, managerWord{first: first, all: all})
	}
	names := func(list []managerWord) bool {
		return slices.ContainsFunc(list, func(word managerWord) bool { return slices.ContainsFunc(word.all, specNames) })
	}
	owned := m.owns != nil && m.owns(program)
	// Unreadable local sources/locks only trigger unread when the manager installs into icebath's prefix; remote installs trigger unread on any name match.
	unread := func(cut int) {
		if owned && cut != readable {
			rd.unread = true
			rd.naming = rd.naming || cut == unreadableHere
		}
	}
	var positional []managerWord
	var options, lists []string
	for i := 0; i < len(words); i++ {
		word := words[i]
		if !strings.HasPrefix(word.first, "-") || len(word.first) < 2 {
			positional = append(positional, word)
			continue
		}
		options = append(options, word.first)
		option, value, inline := strings.Cut(word.first, "=")
		kind := valueOptions[name][option]
		if kind == 0 && !inline && len(option) > 2 && option[1] != '-' && valueOptions[name][option[:2]] != 0 {
			// Handle attached short option values such as -rreqs.txt.
			option, value, inline = option[:2], option[2:], true
			kind = valueOptions[name][option]
		}
		if kind == 0 {
			continue
		}
		values := []string{value}
		if !inline {
			if i+1 >= len(words) {
				continue
			}
			i++
			values = words[i].all
		}
		for _, value := range values {
			switch kind {
			case requirementsValue:
				named, cut := rd.requirements(w, value, 0)
				if named {
					return true
				}
				unread(cut)
			case sourceValue:
				named, cut := rd.source(w, name, value, false)
				if named {
					return true
				}
				unread(cut)
			case listValue:
				lists = append(lists, value)
			}
		}
	}
	if len(m.options) > 0 {
		for _, option := range options {
			selected := slices.ContainsFunc(m.options, func(o string) bool {
				return option == o || !strings.HasPrefix(o, "--") && !strings.HasPrefix(option, "--") && strings.HasPrefix(option, o)
			})
			if !selected {
				continue
			}
			if names(positional) {
				return true
			}
			// Package files passed to dpkg -i, rpm -U, or pacman -U declare their package name internally.
			if installing := option == "--install" || option == "--upgrade" || option == "--freshen" || option == "--reinstall" ||
				strings.HasPrefix(option, "-U") || strings.HasPrefix(option, "-F") || strings.HasPrefix(option, "-i"); installing && fileOperands[name] {
				if rd.sources(w, name, positional, true, unread) {
					return true
				}
			}
			// pacman -Su/-Syu and nix-env -u without explicit packages upgrade all installed packages.
			upgradesAll := (name == "pacman" || name == "yay" || name == "paru") && strings.HasPrefix(option, "-S") && strings.ContainsRune(option[2:], 'u') ||
				name == "nix-env" && (option == "-u" || option == "--upgrade") || name == "emerge" && (option == "-u" || option == "--update")
			if upgradesAll && owned && (len(positional) == 0 || slices.ContainsFunc(positional, func(word managerWord) bool {
				return word.first == "@world" || word.first == "world"
			})) {
				return true
			}
		}
		return false
	}
	if slices.Contains(m.named, "") {
		return names(positional)
	}
	verb := ""
	var rest []managerWord
	if len(positional) > 0 {
		verb, rest = strings.ToLower(positional[0].first), positional[1:]
	}
	if slices.Contains(subcommandGroups[name], verb) && len(rest) > 0 {
		verb, rest = strings.ToLower(rest[0].first), rest[1:]
	}
	if slices.Contains(m.named, verb) && names(rest) {
		return true
	}
	if slices.Contains(m.installs, verb) && rd.sources(w, name, rest, false, unread) {
		return true
	}
	// uv pip sync and uv pip compile accept requirements files as operands.
	if name == "uv" && (verb == "sync" || verb == "install") {
		for _, word := range rest {
			if lower := strings.ToLower(word.first); !strings.HasSuffix(lower, ".txt") && !strings.HasSuffix(lower, ".in") {
				continue
			}
			named, cut := rd.requirements(w, word.first, 0)
			if named {
				return true
			}
			unread(cut)
		}
	}
	listed := verb == "import" || verb == "install-all" || verb == "bundle"
	if slices.Contains(m.locked, verb) && (len(rest) == 0 || listed) {
		if listed {
			for _, word := range rest {
				lists = append(lists, word.first)
			}
		}
		global := listed || slices.Contains(options, "-g") || slices.Contains(options, "--global")
		if rd.locked(w, name, verb, lists, slices.Contains(options, "--global"), owned, global) {
			return true
		}
	}
	if !owned || !slices.Contains(m.all, verb) {
		return false
	}
	everything := len(rest) == 0 || slices.ContainsFunc(rest, func(word managerWord) bool {
		return word.first == "*" || word.first == "all" || word.first == "outdated" || word.first == ".*" || word.first == "installed"
	}) || slices.ContainsFunc(options, func(option string) bool { return option == "--all" || option == "-a" || option == "--greedy" })
	return everything
}

// pythonModuleAct resolves `<interpreter> -m <module> ...` into a package manager invocation.
func (rd *reading) module(w *walk, args []string, depth int) bool {
	for i := 0; i < len(args); i++ {
		text := rd.first(args[i], depth)
		module := ""
		switch {
		case text == "-m" && i+1 < len(args):
			module = rd.first(args[i+1], depth)
			i++
		case strings.HasPrefix(text, "-m") && len(text) > 2:
			module = text[2:]
		case text == "-c" || !strings.HasPrefix(text, "-"):
			return false
		case text == "-W" || text == "-X" || text == "--check-hash-based-pycs":
			// Skip interpreter options that consume the next argument.
			i++
			continue
		default:
			continue
		}
		if _, ok := managers[module]; ok {
			return rd.uninstalls(w, module, args[i+1:], depth)
		}
		return false
	}
	return false
}

// installsRuntimeFromSources checks package manager install arguments (or local files when filesOnly is true) for matches or unreadable sources.
func (rd *reading) sources(w *walk, name string, words []managerWord, files bool, unread func(int)) bool {
	for _, word := range words {
		for _, text := range word.all {
			named, cut := rd.source(w, name, text, files)
			if named {
				return true
			}
			unread(cut)
		}
	}
	return false
}

// Outcome of inspecting a package installation source.
const (
	// Matches icebath package directly.
	readable = iota
	// Remote source with contents that cannot be statically inspected.
	unreadableThere
	// Local file or directory that exceeded inspection limits or could not be read.
	unreadableHere
)

// inspectInstallSource inspects one install operand (local path, archive, project dir, spec, or remote URI) for icebath references.
func (rd *reading) source(w *walk, manager, text string, files bool) (named bool, cut int) {
	if text == "" {
		return false, readable
	}
	if specNames(text) {
		return true, readable
	}
	if file, ok := strings.CutPrefix(text, "file:"); ok && !strings.HasPrefix(file, "//") {
		text, files = file, true
	} else if remoteSpec(text) {
		return false, unreadableThere
	}
	isNode := manager == "npm" || manager == "pnpm" || manager == "yarn" || manager == "bun"
	local := files || strings.HasPrefix(text, ".") || strings.HasPrefix(text, "~") || !relative(native(text)) || strings.ContainsAny(text, `/\`) ||
		packageFile().MatchString(strings.ToLower(text))
	if !local {
		return false, readable
	}
	for _, base := range w.bases() {
		full := native(text)
		if strings.HasPrefix(full, "~") {
			if home, ok := rd.tilde(""); ok {
				full = filepath.Join(home, strings.TrimLeft(full[1:], `/\`))
			}
		}
		if relative(full) || rooted(full) {
			full = under(base, full)
		}
		info, err := os.Stat(full)
		switch {
		case err != nil:
			continue
		case info.IsDir():
			found, ok := projectNames(full)
			if slices.ContainsFunc(found, specNames) {
				return true, readable
			}
			if !ok {
				cut = unreadableHere
			}
		case info.Mode().IsRegular():
			found, ok := packageFileNames(full)
			if slices.ContainsFunc(found, specNames) {
				return true, readable
			}
			if !ok {
				cut = unreadableHere
			}
		default:
			cut = unreadableHere
		}
		return false, cut
	}
	// GitHub owner/repository shorthand fetches a remote repository with uninspectable package contents.
	if isNode && !strings.HasPrefix(text, ".") && !strings.HasPrefix(text, "@") && repoShorthand().MatchString(text) {
		return false, unreadableThere
	}
	return false, readable
}

// Maximum nested -r requirements file includes per pip invocation.
const maxRequirements = 16

// requirementsHasRuntime checks a requirements file and its recursive -r/-c includes for icebath package specs or unreadable entries.
func (rd *reading) requirements(w *walk, name string, level int) (named bool, cut int) {
	if level >= maxRequirements {
		return false, unreadableHere
	}
	if remoteSpec(name) {
		return false, unreadableThere
	}
	for _, base := range w.bases() {
		full := native(name)
		if relative(full) || rooted(full) {
			full = under(base, full)
		}
		text, ok, big := readText(full)
		if big {
			cut = max(cut, unreadableHere)
		}
		if !ok {
			continue
		}
		dir := filepath.Dir(full)
		inner := &walk{cwds: []string{dir}, seen: []string{dir}, unknown: []string{dir}, certain: true, trusted: true}
		for _, line := range strings.Split(strings.ReplaceAll(text, "\\\n", ""), "\n") {
			if at := strings.Index(line, " #"); at >= 0 {
				line = line[:at]
			}
			line = strings.TrimSpace(line)
			if line == "" || strings.HasPrefix(line, "#") {
				continue
			}
			fields := strings.Fields(line)
			option, value, inline := strings.Cut(fields[0], "=")
			if !inline && len(fields) > 1 {
				value = fields[1]
			}
			if !inline && len(fields) == 1 && len(option) > 2 && (strings.HasPrefix(option, "-r") || strings.HasPrefix(option, "-e")) &&
				!strings.HasPrefix(option, "--") {
				option, value = option[:2], option[2:]
			}
			switch {
			case option == "-r" || option == "--requirement":
				n, c := rd.requirements(inner, value, level+1)
				if n {
					return true, readable
				}
				cut = max(cut, c)
			case option == "-e" || option == "--editable":
				n, c := rd.source(inner, "pip", value, false)
				if n {
					return true, readable
				}
				cut = max(cut, c)
			case strings.HasPrefix(option, "-"):
			default:
				if specNames(line) {
					return true, readable
				}
				n, c := rd.source(inner, "pip", fields[0], false)
				if n {
					return true, readable
				}
				cut = max(cut, c)
			}
		}
	}
	return false, cut
}

// Project manifest and lockfile filenames checked per package manager.
var lockFiles = map[string][]string{
	"npm":   {"package.json", "package-lock.json", "npm-shrinkwrap.json"},
	"pnpm":  {"package.json", "pnpm-lock.yaml"},
	"yarn":  {"package.json", "yarn.lock"},
	"bun":   {"package.json", "bun.lock", "bun.lockb"},
	"uv":    {"pyproject.toml", "uv.lock"},
	"brew":  {"Brewfile"},
	"pipx":  {},
	"scoop": {},
}

// installListAction inspects explicit lists, Brewfiles, or directory manifests/locks for icebath references; unreadable local lists/locks only fail when installing into icebath's tree.
func (rd *reading) locked(w *walk, name, verb string, lists []string, globalBrewfile, owned, global bool) bool {
	if name == "brew" && verb == "bundle" && len(lists) == 0 {
		lists = append(lists, "Brewfile")
		if globalBrewfile {
			if home, ok := rd.tilde(""); ok {
				lists = append(lists, filepath.Join(home, ".Brewfile"))
			}
		}
	}
	listed := len(lists) > 0
	if !listed {
		lists = lockFiles[name]
	}
	read := false
	for _, list := range lists {
		if remoteSpec(list) {
			if owned {
				rd.unread = true
			}
			continue
		}
		for _, base := range w.bases() {
			full := native(list)
			if relative(full) || rooted(full) {
				full = under(base, full)
			}
			text, ok, big := readText(full)
			if !ok && !big {
				// Binary lockfiles such as bun.lockb are scanned directly as raw bytes for package names.
				data, whole, _ := readBounded(full, maxBig)
				text, ok = string(data), whole
			}
			if !ok {
				if (big || fsx.IsFile(full)) && owned {
					// Oversized lists are scanned chunk-by-chunk for package identifiers.
					rd.unread = true
					rd.bigFiles = append(rd.bigFiles, full)
				}
				continue
			}
			read = true
			if mentionsPackage(text) && (listed || global || owned) {
				return true
			}
		}
	}
	if !read && listed && owned {
		rd.unread = true
	}
	return false
}

// projectManifestsRuntime checks pyproject.toml, setup.cfg, setup.py, package.json, Cargo.toml, and gemspec files in dir (recursing into workspace members); returns false if any file is unreadable.
func projectNames(dir string) ([]string, bool) {
	var names []string
	found := false
	read := func(name string) (string, bool) {
		text, ok, _ := readText(filepath.Join(dir, name))
		return text, ok
	}
	if text, ok := read("pyproject.toml"); ok {
		found = true
		var doc struct {
			Project struct{ Name string } `toml:"project"`
			Tool    struct {
				Poetry struct{ Name string } `toml:"poetry"`
			} `toml:"tool"`
		}
		if toml.Unmarshal([]byte(text), &doc) == nil {
			names = append(names, doc.Project.Name, doc.Tool.Poetry.Name)
		} else {
			names = append(names, assignedNames(text)...)
		}
	}
	if text, ok := read("setup.cfg"); ok {
		found = true
		for _, m := range metadataName().FindAllStringSubmatch(text, -1) {
			names = append(names, m[1])
		}
	}
	if text, ok := read("setup.py"); ok {
		found = true
		names = append(names, assignedNames(text)...)
	}
	if text, ok := read("package.json"); ok {
		found = true
		var doc struct{ Name string }
		if json.Unmarshal([]byte(text), &doc) == nil {
			names = append(names, doc.Name)
		}
	}
	if text, ok := read("Cargo.toml"); ok {
		found = true
		var doc struct {
			Package struct{ Name string } `toml:"package"`
		}
		if toml.Unmarshal([]byte(text), &doc) == nil {
			names = append(names, doc.Package.Name)
		}
		if workspace := strings.Contains(text, "[workspace]"); workspace && doc.Package.Name == "" {
			// Inspect workspace member manifests when declared.
			found = false
		}
	}
	entries, whole := listing(dir)
	for _, entry := range entries {
		if strings.HasSuffix(entry, ".gemspec") {
			if text, ok := read(entry); ok {
				found = true
				names = append(names, assignedNames(text)...)
			}
		}
	}
	names = slices.DeleteFunc(names, func(name string) bool { return name == "" })
	return names, whole && found && len(names) > 0
}

// Matches package name assignments in setup.py or gemspec.
func assignedNames(text string) []string {
	var out []string
	for _, m := range assignedName().FindAllStringSubmatch(text, -1) {
		out = append(out, m[1])
	}
	return out
}

// Maximum bytes read from a single package archive metadata member.
const maxMember = 1 << 20

// packageFileRuntime extracts and scans package metadata from deb/ipk, rpm, Alpine/Arch tar, wheel/egg, source tar/zip, nupkg, gem, and manifest files; returns false if oversized or unreadable.
func packageFileNames(file string) ([]string, bool) {
	lower := strings.ToLower(filepath.Base(file))
	has := func(suffixes ...string) bool {
		return slices.ContainsFunc(suffixes, func(s string) bool { return strings.HasSuffix(lower, s) })
	}
	switch {
	case has(".deb", ".udeb", ".ipk", ".opk"):
		return debNames(file)
	case has(".rpm"):
		return rpmNames(file)
	case has(".whl", ".egg", ".nupkg", ".zip", ".msix", ".appx"):
		return zipNames(file)
	case has(".gem"):
		return gemNames(file)
	case has(".json", ".yaml", ".yml", ".rb", ".flatpakref", ".config", ".txt", ".toml", ".lock", ".nuspec", ".xml"):
		// Check plain-text manifest or list files directly for runtime package names.
		text, ok, _ := readText(file)
		if !ok {
			return nil, false
		}
		if names, _ := packageNames(); mentionsPackage(text) && len(names) > 0 {
			return names[:1], true
		}
		return nil, true
	}
	return tarNames(file)
}

// openDecompressed inspects magic bytes to wrap r in gzip, xz, zstd, or bzip2 decompression (or passes through raw streams).
func decompress(src io.ReaderAt, size int64) (io.Reader, func(), error) {
	head := make([]byte, 6)
	n, _ := src.ReadAt(head, 0)
	head = head[:n]
	r := bufio.NewReader(io.NewSectionReader(src, 0, min(size, maxArchiveBytes)))
	none := func() {}
	switch {
	case bytes.HasPrefix(head, []byte{0x1f, 0x8b}):
		g, err := gzip.NewReader(r)
		return g, none, err
	case bytes.HasPrefix(head, []byte{0xfd, '7', 'z', 'X', 'Z', 0}):
		// Reject xz streams with block headers requesting a dictionary larger than maxWindow.
		if !xzBounded(src, size) {
			return nil, none, errBig
		}
		x, err := xz.NewReader(r)
		return x, none, err
	case bytes.HasPrefix(head, []byte{0x28, 0xb5, 0x2f, 0xfd}):
		d, err := zstd.NewReader(r, zstd.WithDecoderConcurrency(1), zstd.WithDecoderLowmem(true), zstd.WithDecoderMaxWindow(maxWindow),
			zstd.WithDecoderMaxMemory(maxArchiveBytes))
		if err != nil {
			return nil, none, err
		}
		return d, d.Close, nil
	case bytes.HasPrefix(head, []byte("BZh")):
		return bzip2.NewReader(r), none, nil
	}
	return r, none, nil
}

// Maximum window or dictionary size permitted when decompressing package archives.
const maxWindow = 64 << 20

// errBigWindow indicates a compressed archive requested a dictionary larger than maxWindow.
var errBig = errors.New("the stream asks for more memory than the floor gives it")

// safeXZ verifies every block in a single xz stream requests at most maxWindow bytes using the index and LZMA2 header properties.
func xzBounded(src io.ReaderAt, size int64) bool {
	if size < 32 {
		return false
	}
	footer := make([]byte, 12)
	if _, err := src.ReadAt(footer, size-12); err != nil || string(footer[10:]) != "YZ" {
		return false
	}
	indexSize := (int64(binary.LittleEndian.Uint32(footer[4:8])) + 1) * 4
	start := size - 12 - indexSize
	if indexSize > 16<<20 || start < 12 {
		return false
	}
	index := make([]byte, indexSize)
	if _, err := src.ReadAt(index, start); err != nil || index[0] != 0 {
		return false
	}
	varint := func(data []byte, at int) (uint64, int, bool) {
		var value uint64
		for shift := 0; at < len(data) && shift < 63; shift += 7 {
			c := data[at]
			at++
			value |= uint64(c&0x7f) << shift
			if c&0x80 == 0 {
				return value, at, true
			}
		}
		return 0, at, false
	}
	count, at, ok := varint(index, 1)
	if !ok || count > maxMembers {
		return false
	}
	offsets := make([]int64, 0, count)
	offset := int64(12)
	for range count {
		unpadded, next, ok := varint(index, at)
		if !ok {
			return false
		}
		if _, at, ok = varint(index, next); !ok {
			return false
		}
		offsets = append(offsets, offset)
		offset += (int64(unpadded) + 3) &^ 3
	}
	if offset != start {
		// Reject trailing padding or concatenated xz streams.
		return false
	}
	for _, block := range offsets {
		first := make([]byte, 1)
		if _, err := src.ReadAt(first, block); err != nil || first[0] == 0 {
			return false
		}
		header := make([]byte, (int(first[0])+1)*4)
		if _, err := src.ReadAt(header, block); err != nil {
			return false
		}
		flags := header[1]
		at := 2
		for _, present := range []byte{0x40, 0x80} {
			if flags&present != 0 {
				if _, at, ok = varint(header, at); !ok {
					return false
				}
			}
		}
		for range int(flags&3) + 1 {
			id, next, ok := varint(header, at)
			if !ok {
				return false
			}
			length, next, ok := varint(header, next)
			if !ok || next+int(length) > len(header) {
				return false
			}
			if id == 0x21 {
				if length != 1 || header[next] > 40 {
					return false
				}
				code := header[next]
				if code == 40 || int64(2|code&1)<<(code/2+11) > maxWindow {
					return false
				}
			}
			at = next + int(length)
		}
	}
	return true
}

// tarPackageRuntime inspects metadata members inside a tar archive (within maxMembers, maxArchiveBytes, and nesting limits).
func tarStreamNames(src io.ReaderAt, size int64) ([]string, bool) {
	return tarStream(src, size, 0)
}

// tarPackageRuntimeDepth implements bounded nested control-archive inspection for tar streams.
func tarStream(src io.ReaderAt, size int64, level int) ([]string, bool) {
	if level > 1 {
		return nil, false
	}
	stream, done, err := decompress(src, size)
	if err != nil {
		return nil, false
	}
	defer done()
	t := tar.NewReader(io.LimitReader(stream, maxArchiveBytes))
	var names []string
	found := false
	for members := 0; ; members++ {
		if members > maxMembers {
			return nil, false
		}
		h, err := t.Next()
		if err != nil {
			return names, found && err == io.EOF
		}
		base := path.Base(h.Name)
		switch base {
		case ".PKGINFO", "PKG-INFO", "control", "METADATA", "package.json", "pyproject.toml", "Cargo.toml", "+COMPACT_MANIFEST", "+MANIFEST":
		case "metadata.gz":
			inner, err := gzip.NewReader(t)
			if err != nil {
				return nil, false
			}
			data, whole := member(inner)
			if !whole {
				return nil, false
			}
			if m := gemName().FindSubmatch(data); m != nil {
				names, found = append(names, string(m[1])), true
			}
			continue
		default:
			if strings.HasPrefix(base, "control.tar") {
				data, whole := member(t)
				if !whole {
					return nil, false
				}
				inner, ok := tarStream(bytes.NewReader(data), int64(len(data)), level+1)
				if !ok {
					return nil, false
				}
				names, found = append(names, inner...), true
			}
			continue
		}
		data, whole := member(t)
		if !whole {
			return nil, false
		}
		found = true
		names = append(names, metadataNames(base, data)...)
	}
}

// readMember reads up to maxMember bytes from a reader, returning false if the member exceeds the limit.
func member(r io.Reader) ([]byte, bool) {
	data, err := io.ReadAll(io.LimitReader(r, maxMember+1))
	return data, err == nil && len(data) <= maxMember
}

// metadataNamesRuntime checks whether a parsed metadata file names any icebath package.
func metadataNames(base string, data []byte) []string {
	switch base {
	case "package.json", "+COMPACT_MANIFEST", "+MANIFEST":
		var doc struct{ Name string }
		if json.Unmarshal(data, &doc) == nil && doc.Name != "" {
			return []string{doc.Name}
		}
	case "pyproject.toml":
		var doc struct {
			Project struct{ Name string } `toml:"project"`
		}
		if toml.Unmarshal(data, &doc) == nil && doc.Project.Name != "" {
			return []string{doc.Project.Name}
		}
	case "Cargo.toml":
		var doc struct {
			Package struct{ Name string } `toml:"package"`
		}
		if toml.Unmarshal(data, &doc) == nil && doc.Package.Name != "" {
			return []string{doc.Package.Name}
		}
	}
	var out []string
	for _, m := range metadataName().FindAllSubmatch(data, -1) {
		out = append(out, string(m[1]))
	}
	return out
}

// tarFileRuntime checks metadata inside a compressed or uncompressed tar package archive.
func tarNames(file string) ([]string, bool) {
	f, info, err := openRegular(file)
	if err != nil {
		return nil, false
	}
	defer f.Close()
	return tarStreamNames(f, info.Size())
}

// gemRuntime inspects metadata.gz inside a Ruby gem tar archive.
func gemNames(file string) ([]string, bool) {
	return tarNames(file)
}

// zipPackageRuntime checks metadata manifests inside a zip package (wheel, egg, nupkg, source zip, msix).
func zipNames(file string) ([]string, bool) {
	f, info, err := openRegular(file)
	if err != nil {
		return nil, false
	}
	defer f.Close()
	if !zipBounded(f, info.Size()) {
		return nil, false
	}
	z, err := zip.NewReader(f, info.Size())
	if err != nil {
		return nil, false
	}
	var names []string
	found := false
	for _, f := range z.File {
		base := path.Base(f.Name)
		var take func([]byte) []string
		switch {
		case base == "METADATA" || base == "PKG-INFO" || base == "package.json" || base == "pyproject.toml" || base == "Cargo.toml":
			take = func(data []byte) []string { return metadataNames(base, data) }
		case strings.HasSuffix(base, ".nuspec"):
			take = func(data []byte) []string {
				if m := nuspecID().FindSubmatch(data); m != nil {
					return []string{string(m[1])}
				}
				return nil
			}
		case base == "AppxManifest.xml":
			take = func(data []byte) []string {
				if m := appxName().FindSubmatch(data); m != nil {
					return []string{string(m[1])}
				}
				return nil
			}
		default:
			continue
		}
		r, err := f.Open()
		if err != nil {
			return nil, false
		}
		data, whole := member(r)
		r.Close()
		if !whole {
			return nil, false
		}
		found = true
		names = append(names, take(data)...)
	}
	return names, found
}

// zipWithinLimit reads the EOCD/Zip64 headers to ensure the entry count does not exceed maxMembers before reading entries.
func zipBounded(f io.ReaderAt, size int64) bool {
	tail := min(size, 22+65535)
	end := make([]byte, tail)
	if _, err := f.ReadAt(end, size-tail); err != nil {
		return false
	}
	at := bytes.LastIndex(end, []byte("PK\x05\x06"))
	if at < 0 || at+22 > len(end) {
		return false
	}
	count := uint64(binary.LittleEndian.Uint16(end[at+10:]))
	if count == 0xffff && at >= 20 && string(end[at-20:at-16]) == "PK\x06\x07" {
		record := make([]byte, 56)
		offset := int64(binary.LittleEndian.Uint64(end[at-20+8:]))
		if offset < 0 || offset > size-56 {
			return false
		}
		if _, err := f.ReadAt(record, offset); err != nil || string(record[:4]) != "PK\x06\x06" {
			return false
		}
		count = binary.LittleEndian.Uint64(record[32:])
	}
	return count <= maxMembers
}

// debPackageRuntime reads the Package field from control.tar inside a deb/ipk ar or tar archive.
func debNames(file string) ([]string, bool) {
	f, info, err := openRegular(file)
	if err != nil {
		return nil, false
	}
	defer f.Close()
	magic := make([]byte, 8)
	if _, err := f.ReadAt(magic, 0); err != nil || string(magic) != "!<arch>\n" {
		return tarStreamNames(f, info.Size())
	}
	header := make([]byte, 60)
	at := int64(8)
	for members := 0; members <= maxMembers; members++ {
		if _, err := f.ReadAt(header, at); err != nil {
			return nil, false
		}
		at += 60
		name := strings.TrimRight(strings.TrimSpace(string(header[:16])), "/")
		var size int64
		for _, c := range strings.TrimSpace(string(header[48:58])) {
			if c < '0' || c > '9' || size > info.Size() {
				return nil, false
			}
			size = size*10 + int64(c-'0')
		}
		if strings.HasPrefix(name, "control.tar") {
			return tarStreamNames(io.NewSectionReader(f, at, size), size)
		}
		at += size + size%2
	}
	return nil, false
}

// rpmPackageRuntime reads the NAME tag from an RPM header after the lead and signature headers.
func rpmNames(file string) ([]string, bool) {
	f, _, err := openRegular(file)
	if err != nil {
		return nil, false
	}
	defer f.Close()
	r := bufio.NewReader(f)
	lead := make([]byte, 96)
	if _, err := io.ReadFull(r, lead); err != nil || !bytes.HasPrefix(lead, []byte{0xed, 0xab, 0xee, 0xdb}) {
		return nil, false
	}
	header := func() (index, data []byte, ok bool) {
		intro := make([]byte, 16)
		if _, err := io.ReadFull(r, intro); err != nil || !bytes.HasPrefix(intro, []byte{0x8e, 0xad, 0xe8, 0x01}) {
			return nil, nil, false
		}
		count, size := binary.BigEndian.Uint32(intro[8:12]), binary.BigEndian.Uint32(intro[12:16])
		if count > 1<<16 || size > 64<<20 {
			return nil, nil, false
		}
		index, err := io.ReadAll(io.LimitReader(r, 16*int64(count)))
		if err != nil || len(index) != 16*int(count) {
			return nil, nil, false
		}
		data, err = io.ReadAll(io.LimitReader(r, int64(size)))
		if err != nil || len(data) != int(size) {
			return nil, nil, false
		}
		return index, data, true
	}
	_, signature, ok := header()
	if !ok {
		return nil, false
	}
	if pad := (8 - len(signature)%8) % 8; pad > 0 {
		r.Discard(pad)
	}
	index, data, ok := header()
	if !ok {
		return nil, false
	}
	for i := 0; i+16 <= len(index); i += 16 {
		tag, offset := binary.BigEndian.Uint32(index[i:i+4]), binary.BigEndian.Uint32(index[i+8:i+12])
		if tag != 1000 || int(offset) >= len(data) {
			continue
		}
		name, _, _ := bytes.Cut(data[offset:], []byte{0})
		return []string{string(name)}, true
	}
	return nil, false
}
