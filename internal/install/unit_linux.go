//go:build linux

package install

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/proc"
)

// systemdBooted is the folder systemd creates when it is the service manager of this system.
const systemdBooted = "/run/systemd/system"

// lingerFolder holds one file for each account whose systemd services keep running while the account is signed out.
const lingerFolder = "/var/lib/systemd/linger"

// managerVariables are the environment variables a service manager command needs to reach the manager of this account.
var managerVariables = []string{"XDG_RUNTIME_DIR", "DBUS_SESSION_BUS_ADDRESS", "SVDIR"}

// units lists every service that runs the icebath server for dir: systemd units of this account and of the system, then runit and
// s6 services.
func units(ctx context.Context, dir string) ([]Unit, error) {
	var found []Unit
	if fsx.IsDir(systemdBooted) {
		for _, own := range []bool{true, false} {
			scoped, err := systemdUnits(ctx, dir, own)
			if err != nil {
				return nil, err
			}
			found = append(found, scoped...)
		}
	}
	return append(found, scannedUnits(ctx, dir)...), nil
}

// unitFolders lists systemd unit and drop-in search directories for the user or system manager in
// systemd.unit(5) precedence order (highest first): control overrides, transient units, early
// generators, admin/user units, runtime units, generators, vendor units, and late generators.
// Earlier directories shadow identically named entries in later ones.
func unitFolders(own bool) []string {
	if !own {
		return []string{"/etc/systemd/system.control", "/run/systemd/system.control", "/run/systemd/transient", "/run/systemd/generator.early",
			"/etc/systemd/system", "/etc/systemd/system.attached", "/run/systemd/system", "/run/systemd/system.attached",
			"/run/systemd/generator", "/usr/local/lib/systemd/system", "/usr/lib/systemd/system", "/lib/systemd/system",
			"/run/systemd/generator.late"}
	}
	config := userUnitFolder()
	// Runtime unit directories exist only when XDG_RUNTIME_DIR is available.
	runtime := func(parts ...string) []string {
		if folder := runtimeFolder(); folder != "" {
			return []string{filepath.Join(append([]string{folder, "systemd"}, parts...)...)}
		}
		return nil
	}
	under := func(roots []string) []string {
		var out []string
		for _, root := range roots {
			out = append(out, filepath.Join(root, "systemd", "user"))
		}
		return out
	}
	data := os.Getenv("XDG_DATA_HOME")
	if !filepath.IsAbs(data) {
		account, _ := os.UserHomeDir()
		data = filepath.Join(account, ".local", "share")
	}
	return slices.Concat([]string{config + ".control"}, runtime("user.control"), runtime("transient"), runtime("generator.early"),
		[]string{config}, under(listedFolders("XDG_CONFIG_DIRS", "/etc/xdg")), []string{"/etc/systemd/user"}, runtime("user"),
		[]string{"/run/systemd/user"}, runtime("generator"), under([]string{data}),
		under(listedFolders("XDG_DATA_DIRS", "/usr/local/share:/usr/share")),
		[]string{"/usr/local/lib/systemd/user", "/usr/lib/systemd/user"}, runtime("generator.late"))
}

// listedFolders returns the absolute folders the environment variable name lists, or the ones fallback lists when it is not set.
func listedFolders(name, fallback string) []string {
	value := os.Getenv(name)
	if value == "" {
		value = fallback
	}
	var out []string
	for _, folder := range filepath.SplitList(value) {
		if filepath.IsAbs(folder) {
			out = append(out, folder)
		}
	}
	return out
}

// userUnitFolder is where this account keeps its own systemd units.
func userUnitFolder() string {
	config := os.Getenv("XDG_CONFIG_HOME")
	if !filepath.IsAbs(config) {
		account, _ := os.UserHomeDir()
		config = filepath.Join(account, ".config")
	}
	return filepath.Join(config, "systemd", "user")
}

// systemctl returns the systemctl command line for the account's manager or the system's.
func systemctl(own bool, args ...string) []string {
	argv := []string{"systemctl"}
	if own {
		argv = append(argv, "--user")
	}
	return append(argv, args...)
}

// serviceCommand builds a service manager command that reaches this account's systemd manager and runit service directory, even when
// the inherited environment lacks a session bus or points at another account's runtime folder after su or sudo -u.
func serviceCommand(ctx context.Context, argv ...string) *exec.Cmd {
	cmd := proc.Helper(ctx, managerVariables, argv...)
	inherited := os.Getenv("XDG_RUNTIME_DIR")
	if runtime := runtimeFolder(); runtime != "" {
		cmd.Env = withVariable(cmd.Env, "XDG_RUNTIME_DIR", runtime)
		bus := filepath.Join(runtime, "bus")
		switch {
		case (inherited != runtime || os.Getenv("DBUS_SESSION_BUS_ADDRESS") == "") && fsx.Exists(bus):
			cmd.Env = withVariable(cmd.Env, "DBUS_SESSION_BUS_ADDRESS", "unix:path="+bus)
		case inherited != "" && inherited != runtime:
			cmd.Env = withoutVariable(cmd.Env, "DBUS_SESSION_BUS_ADDRESS")
		}
	} else if inherited != "" {
		cmd.Env = withoutVariable(cmd.Env, "XDG_RUNTIME_DIR")
		if strings.Contains(os.Getenv("DBUS_SESSION_BUS_ADDRESS"), inherited) {
			cmd.Env = withoutVariable(cmd.Env, "DBUS_SESSION_BUS_ADDRESS")
		}
	}
	return cmd
}

// manage runs a service manager command and returns its standard output. The command reaches this account's systemd manager through
// its own runtime folder and session bus, even when the environment names another account's, as it does after su or sudo -u.
func manage(ctx context.Context, argv ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, managerWait)
	defer cancel()
	cmd := serviceCommand(ctx, argv...)
	var stderr strings.Builder
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return out, managerError(argv, []byte(stderr.String()+string(out)), err)
	}
	return out, nil
}

// systemdUnits finds the units of one scope whose definition runs the icebath server for dir and asks systemd for their state. Every
// unit file is read, since a unit of any name may run the icebath server, but each folder is listed once and each drop-in folder and
// drop-in is read once, so a unit that has no drop-in folder costs no look for one.
func systemdUnits(ctx context.Context, dir string, own bool) ([]Unit, error) {
	tree := listUnitTree(unitFolders(own))
	seen, masked := map[string]bool{}, map[string]bool{}
	var out []Unit
	var inherited map[string]string
	for i, folder := range tree.folders {
		for _, entry := range tree.entries[i] {
			name := entry.Name()
			if !strings.HasSuffix(name, ".service") || seen[name] {
				continue
			}
			file := filepath.Join(folder, name)
			// A link to /dev/null or an empty file masks the unit, and the definition it hides sits in a less preferred folder.
			if entry.Type()&os.ModeSymlink != 0 {
				if target, err := os.Readlink(file); err == nil && target == "/dev/null" {
					masked[name] = true
					continue
				}
			}
			info, err := os.Stat(file)
			if err == nil && info.Mode().IsRegular() && info.Size() == 0 {
				masked[name] = true
				continue
			}
			seen[name] = true
			if err != nil {
				continue
			}
			data, ok := readStated(file, info)
			if !ok {
				continue
			}
			definition, ok := tree.parseUnit(data, tree.dropIns(name))
			if !ok || definition.opaque() || !serves(definition.exec) {
				continue
			}
			// When systemd is reachable, use the effective unit file and drop-in order it reports.
			made, ok := unitMade(ctx, own, name)
			if ok {
				if made.masked {
					masked[name] = true
				} else if effective, ok := tree.readUnit(made.fragment, made.dropIns); ok {
					if effective.opaque() || !serves(effective.exec) {
						continue
					}
					definition, file = effective, made.fragment
				}
			}
			unit, ok := definition.unit(ctx, name, file, own, &inherited)
			if !ok || folded(unit.Folder) != folded(dir) {
				continue
			}
			if masked[name] {
				return nil, refused(ServiceMasked, capital(unit.Said())+" runs the icebath server for this settings folder and is masked, so nothing "+
					"may start it. Unmask it with "+strings.Join(systemctl(own, "unmask", name), " ")+".")
			}
			// systemd printed the state of the unit along with what the unit is made of, and is asked again only when it did not answer
			// then.
			if made.answered {
				err = unit.shownState(made.shown)
			} else {
				err = unit.systemdState(ctx)
			}
			if err != nil {
				return nil, err
			}
			// A unit icebath wrote and nothing turns on starts only when asked.
			unit.Manual = unit.Owned && !unit.Enabled
			if unit.Kind != "" {
				out = append(out, unit)
			}
		}
	}
	return out, nil
}

// unitTree is the unit search folders of one systemd manager, highest precedence first, and what has been read of them. A tree that
// listed its folders answers which drop-in folders exist from those listings, and every tree reads each drop-in folder and each drop-in
// once, however many units apply it.
type unitTree struct {
	folders []string
	// entries holds what each folder listed, in name order. whole marks each folder whose drop-in folders the tree knows: a folder
	// listed whole holds those its listing names, and a folder that does not exist or is another path to a folder listed earlier adds
	// none. Every drop-in folder under a folder that is not whole is looked for by its path.
	entries [][]os.DirEntry
	whole   []bool
	// holders lists, for the name of each folder entry that ends in .d, the folders whose listing holds it.
	holders map[string][]int
	// read holds the drop-ins of each drop-in folder read, and texts each drop-in read.
	read  map[string][]string
	texts map[string]definitionText
}

// definitionText is a definition file as readDefinition read it.
type definitionText struct {
	data []byte
	ok   bool
}

// newUnitTree returns a tree of folders that has listed none of them, so it looks for every drop-in folder by its path.
func newUnitTree(folders []string) *unitTree {
	return &unitTree{folders: folders, entries: make([][]os.DirEntry, len(folders)), whole: make([]bool, len(folders)),
		holders: map[string][]int{}, read: map[string][]string{}, texts: map[string]definitionText{}}
}

// listUnitTree returns a tree of folders that has listed each of them once.
func listUnitTree(folders []string) *unitTree {
	t := newUnitTree(folders)
	// listed holds the folders listed whole so far.
	var listed []os.FileInfo
	for i, folder := range folders {
		info, err := os.Stat(folder)
		// A folder that does not exist holds nothing. A folder that is another path to one listed whole earlier, as /lib/systemd/system
		// is to /usr/lib/systemd/system where /lib links to /usr/lib, holds the same units and drop-in folders, and the earlier path
		// shadows every one of them.
		if errors.Is(err, os.ErrNotExist) ||
			err == nil && slices.ContainsFunc(listed, func(earlier os.FileInfo) bool { return os.SameFile(earlier, info) }) {
			t.whole[i] = true
			continue
		}
		entries, read := os.ReadDir(folder)
		// A listing that failed, as for a folder this account may enter but not list, can miss entries, so the drop-in folders under
		// that folder are looked for one by one.
		t.entries[i], t.whole[i] = entries, read == nil || errors.Is(read, os.ErrNotExist)
		if err == nil && read == nil {
			listed = append(listed, info)
		}
		for _, entry := range entries {
			if name := entry.Name(); strings.HasSuffix(name, ".d") {
				t.holders[name] = append(t.holders[name], i)
			}
		}
	}
	return t
}

// unitMake is what the manager says a unit is made of: its unit file and the drop-ins it applies, in the order it applies them, or
// that the unit is masked. answered reports that systemctl answered, and shown is all it printed, the state shownState reads among it.
type unitMake struct {
	fragment string
	dropIns  []string
	masked   bool
	answered bool
	shown    string
}

// unitMade queries the user or system systemd manager for FragmentPath, DropInPaths, and masked state for name, along with the state
// shownState reads, in one systemctl show. It returns false if systemd is unreachable or did not load the unit from disk.
func unitMade(ctx context.Context, own bool, name string) (unitMake, bool) {
	out, err := manage(ctx, systemctl(own, "show", name, "--no-pager",
		"--property=LoadState,FragmentPath,DropInPaths,ActiveState,UnitFileState,NeedDaemonReload")...)
	if err != nil {
		return unitMake{}, false
	}
	made := unitMake{answered: true, shown: string(out)}
	state := ""
	for line := range strings.Lines(made.shown) {
		key, value, _ := strings.Cut(strings.TrimRight(line, "\r\n"), "=")
		switch key {
		case "LoadState":
			state = value
		case "FragmentPath":
			made.fragment = value
		case "DropInPaths":
			// The paths are printed in one line, quoted where they hold a space.
			paths, ok := unitWords(value)
			if !ok {
				return unitMake{answered: true, shown: made.shown}, false
			}
			made.dropIns = paths
		}
	}
	made.masked = state == "masked"
	return made, made.masked || state == "loaded" && filepath.IsAbs(made.fragment)
}

// unitDropIns returns the drop-ins systemd applies to name: the first file for each base name in folder order, checking <name>.d,
// each dash-delimited prefix longest first (for example, icebath-.service.d for icebath-HASH.service), and service.d, including
// /dev/null masks, sorted by base name.
func unitDropIns(folders []string, name string) []string {
	return newUnitTree(folders).dropIns(name)
}

// dropIns is unitDropIns over the folders of the tree. It reads only the drop-in folders the tree's listings hold, and each of them
// once.
func (t *unitTree) dropIns(name string) []string {
	stem, kind := name, ""
	if dot := strings.LastIndexByte(name, '.'); dot >= 0 {
		stem, kind = name[:dot], name[dot:]
	}
	levels := []string{name + ".d"}
	for dash := strings.LastIndexByte(stem, '-'); dash >= 0; dash = strings.LastIndexByte(stem[:dash], '-') {
		// A name that ends at the dash is its own prefix, which <name>.d covers.
		if prefix := stem[:dash+1] + kind + ".d"; prefix != levels[0] {
			levels = append(levels, prefix)
		}
	}
	var dirs []string
	// look adds each drop-in folder called one of names that a folder may hold, in folder order and in the order of names within a
	// folder.
	look := func(names ...string) {
		held := make([][]int, len(names))
		for j, level := range names {
			held[j] = t.holders[level]
		}
		for i, folder := range t.folders {
			for j, level := range names {
				if !t.whole[i] || slices.Contains(held[j], i) {
					dirs = append(dirs, filepath.Join(folder, level))
				}
			}
		}
	}
	look(levels...)
	if kind != "" {
		look(kind[1:] + ".d")
	}
	if len(dirs) == 0 {
		return nil
	}
	seen := make(map[string]bool)
	var paths []string
	for _, dir := range dirs {
		for _, base := range t.confs(dir) {
			if !seen[base] {
				seen[base] = true
				paths = append(paths, filepath.Join(dir, base))
			}
		}
	}
	slices.SortFunc(paths, func(a, b string) int { return strings.Compare(filepath.Base(a), filepath.Base(b)) })
	return paths
}

// confs returns the names of the drop-ins in the drop-in folder dir, the entries that end in .conf and are neither folders nor hidden,
// in name order. The folder is read once for the whole tree.
func (t *unitTree) confs(dir string) []string {
	if names, ok := t.read[dir]; ok {
		return names
	}
	entries, _ := os.ReadDir(dir)
	var names []string
	for _, entry := range entries {
		if base := entry.Name(); !entry.IsDir() && !strings.HasPrefix(base, ".") && strings.HasSuffix(base, ".conf") {
			names = append(names, base)
		}
	}
	t.read[dir] = names
	return names
}

// definition reads the drop-in at path the way readDefinition does, once for the whole tree.
func (t *unitTree) definition(path string) ([]byte, bool) {
	if text, ok := t.texts[path]; ok {
		return text.data, text.ok
	}
	data, ok := readDefinition(path)
	t.texts[path] = definitionText{data: data, ok: ok}
	return data, ok
}

// unit resolves the account and settings folder for a parsed definition. inherited caches the manager environment for this scope and is
// queried only when the definition does not set ICEBATH_HOME.
func (d unitFile) unit(ctx context.Context, name, file string, own bool, inherited *map[string]string) (Unit, bool) {
	unit := Unit{Supervisor: Supervisor{Kind: Systemd, Name: name, Scope: "system"}, File: file, Owned: d.owned, Lingers: true,
		grace: d.stop}
	account, err := user.Current()
	if own {
		unit.Scope = "user"
		unit.Lingers = err == nil && fsx.Exists(filepath.Join(lingerFolder, account.Username))
	} else {
		who := d.user
		if who == "" {
			who = "0"
		}
		if _, numeric := strconv.Atoi(who); numeric == nil {
			account, err = user.LookupId(who)
		} else {
			account, err = user.Lookup(who)
		}
	}
	if err != nil || account.HomeDir == "" {
		return unit, false
	}
	if account.Uid != strconv.Itoa(os.Getuid()) {
		unit.Account = account.Username
	}
	inline := map[string]string{}
	for _, pair := range d.env {
		if key, value, ok := strings.Cut(pair, "="); ok {
			inline[key] = value
		}
	}
	files := map[string]string{}
	for _, path := range d.envFiles {
		optional := strings.HasPrefix(path, "-")
		path, ok := specified(strings.TrimPrefix(path, "-"), account.HomeDir)
		if !ok {
			return unit, false
		}
		matches, err := filepath.Glob(path)
		if err != nil || len(matches) == 0 {
			if optional {
				continue
			}
			return unit, false
		}
		for _, match := range matches {
			if !fileEnvironment(match, files) && !optional {
				return unit, false
			}
		}
	}
	_, pinned := inline["ICEBATH_HOME"]
	if _, named := files["ICEBATH_HOME"]; !named && !pinned && *inherited == nil {
		*inherited = map[string]string{}
		if out, err := manage(ctx, systemctl(own, "show-environment")...); err == nil {
			*inherited = shellEnvironment(string(out))
		}
	}
	unknown := false
	getenv := func(key string) string {
		// EnvironmentFile overrides Environment, and the manager environment sits beneath both. Only inline values contain unit specifiers.
		if value, ok := files[key]; ok {
			return value
		}
		value, ok := inline[key]
		if !ok {
			return (*inherited)[key]
		}
		expanded, ok := specified(value, account.HomeDir)
		unknown = unknown || !ok
		return expanded
	}
	unit.search = getenv("PATH")
	folder, ok := folderOf(getenv, account.HomeDir)
	if unit.Program, _ = specified(d.exec[0], account.HomeDir); !ok || unknown {
		return unit, false
	}
	unit.Folder, unit.Arguments = folder, arguments(d.exec)
	return unit, true
}

// systemdState asks systemd for the unit's state and reads it as shownState does. It returns a Refusal when systemd does not answer.
func (u *Unit) systemdState(ctx context.Context) error {
	out, err := manage(ctx, systemctl(u.Scope == "user", "show", u.Name, "--no-pager",
		"--property=LoadState,ActiveState,UnitFileState,NeedDaemonReload")...)
	if err != nil {
		return refused(ManagerUnavailable, "systemd did not answer about "+u.Said()+", which runs the icebath server for this settings folder. "+
			err.Error())
	}
	return u.shownState(string(out))
}

// shownState reads the unit's state from what systemctl show printed about it. It clears the unit's kind when systemd does not know
// the unit, and returns a Refusal when systemd masks the unit, runs another definition than the one on disk, or reports an unknown
// state.
func (u *Unit) shownState(out string) error {
	own := u.Scope == "user"
	shown := map[string]string{}
	for line := range strings.Lines(out) {
		if key, value, ok := strings.Cut(strings.TrimSpace(line), "="); ok {
			shown[key] = value
		}
	}
	unmask := "Unmask it with " + strings.Join(systemctl(own, "unmask", u.Name), " ") + "."
	switch {
	case shown["LoadState"] == "not-found":
		u.Kind = ""
		return nil
	case shown["LoadState"] == "masked", strings.HasPrefix(shown["UnitFileState"], "masked"):
		return refused(ServiceMasked, capital(u.Said())+" is masked, so nothing may start it. "+unmask)
	case shown["LoadState"] != "loaded":
		return refused(ServiceStateUnknown, "systemd could not load "+u.Said()+" (it reports "+shown["LoadState"]+"). Check it with "+
			strings.Join(systemctl(own, "status", u.Name), " ")+".")
	case shown["NeedDaemonReload"] == "yes":
		return refused(ServiceUnverified, capital(u.Said())+" changed on disk since systemd loaded it, so the service systemd would start is "+
			"not the one on disk. Run "+strings.Join(systemctl(own, "daemon-reload"), " ")+".")
	}
	switch shown["ActiveState"] {
	case "inactive":
		u.State = UnitStopped
	case "active":
		u.State = UnitRunning
	case "activating", "reloading", "refreshing":
		u.State = UnitStarting
	case "deactivating":
		u.State = UnitStopping
	case "failed":
		u.State = UnitFailed
	default:
		return refused(ServiceStateUnknown, "systemd reports the state "+strconv.Quote(shown["ActiveState"])+" for "+u.Said()+
			", which icebath does not know. Check it with "+strings.Join(systemctl(own, "status", u.Name), " ")+".")
	}
	u.Enabled = slices.Contains([]string{"enabled", "enabled-runtime", "static", "generated", "linked", "linked-runtime", "alias",
		"indirect"}, shown["UnitFileState"])
	u.loaded = true
	return nil
}

// scanFolders lists the folders a runit or s6 supervisor scans for services, with the supervisor kind of each.
func scanFolders() [][2]string {
	var folders [][2]string
	if dir := os.Getenv("SVDIR"); filepath.IsAbs(dir) {
		folders = append(folders, [2]string{dir, Runit})
	}
	if prefix := proc.TermuxPrefix(); prefix != "" {
		folders = append(folders, [2]string{filepath.Join(prefix, "var", "service"), Runit})
	}
	return append(folders, [2]string{"/etc/service", Runit}, [2]string{"/var/service", Runit}, [2]string{"/service", Runit},
		[2]string{"/run/service", S6}, [2]string{"/run/s6/services", S6}, [2]string{"/var/run/s6/services", S6})
}

// scannedUnits finds the runit and s6 services whose run script runs the icebath server for dir.
func scannedUnits(ctx context.Context, dir string) []Unit {
	var out []Unit
	seen := map[string]bool{}
	// container is the environment of an s6-overlay container, read once when a run script asks for it.
	var container map[string]string
	for _, scan := range scanFolders() {
		folder, kind := fsx.Resolved(scan[0]), scan[1]
		if seen[folder] {
			continue
		}
		seen[folder] = true
		// The folder is listed by its own path, so a character in it that a file name pattern reads as a wildcard is taken as it is.
		services, _ := os.ReadDir(folder)
		for _, entry := range services {
			run := filepath.Join(folder, entry.Name(), "run")
			script, ok := readRun(run)
			if !ok {
				continue
			}
			service := filepath.Dir(run)
			serviceKind := kind
			// A runsv service keeps supervise/stat, an s6 one supervise/status, whatever folder holds it.
			if fsx.Exists(filepath.Join(service, "supervise", "stat")) {
				serviceKind = Runit
			} else if fsx.Exists(filepath.Join(service, "supervise", "status")) {
				serviceKind = S6
			}
			unit := Unit{Supervisor: Supervisor{Kind: serviceKind, Name: filepath.Base(service), Scope: folder}, File: run, Program: script.exec[0],
				Arguments: arguments(script.exec), Owned: script.owned, Enabled: !fsx.Lexists(filepath.Join(service, "down")),
				Manual: script.owned && script.manual, Lingers: true, loaded: true, search: script.env["PATH"]}
			// A service in a system folder runs as root unless its script switches account, and one in SVDIR or Termux runs as this
			// account.
			account, err := user.Current()
			if own := scan[0] == os.Getenv("SVDIR") || proc.TermuxPrefix() != "" && strings.HasPrefix(scan[0], proc.TermuxPrefix()); !own {
				account, err = user.LookupId("0")
			}
			if script.user != "" {
				if _, numeric := strconv.Atoi(script.user); numeric == nil {
					account, err = user.LookupId(script.user)
				} else {
					account, err = user.Lookup(script.user)
				}
			}
			if err != nil || account.HomeDir == "" {
				continue
			}
			if account.Uid != strconv.Itoa(os.Getuid()) {
				unit.Account = account.Username
			}
			// A script under with-contenv takes the container's environment, and its own assignments win over it.
			getenv := func(key string) string { return script.env[key] }
			if script.contained {
				if container == nil {
					container = containerEnvironment()
				}
				getenv = func(key string) string {
					if value, ok := script.env[key]; ok {
						return value
					}
					return container[key]
				}
			}
			folder, ok := folderOf(getenv, account.HomeDir)
			if !ok || folded(folder) != folded(dir) {
				continue
			}
			unit.Folder = folder
			unit.State = scannedState(ctx, serviceKind, service)
			out = append(out, unit)
		}
	}
	return out
}

// scannedState reads the state of a runit service from the file runsv keeps, or asks s6-svstat for an s6 one.
func scannedState(ctx context.Context, kind, service string) string {
	if kind == Runit {
		stat, _ := os.ReadFile(filepath.Join(service, "supervise", "stat"))
		switch strings.TrimSpace(string(stat)) {
		case "run":
			return UnitRunning
		case "finish":
			return UnitStopping
		}
		return UnitStopped
	}
	out, err := manage(ctx, S6Program("s6-svstat"), "-o", "up,ready", service)
	fields := strings.Fields(string(out))
	switch {
	case err != nil || len(fields) != 2 || fields[0] != "true":
		return UnitStopped
	// s6 reports ready=false until a readiness byte arrives on notification-fd, so up=true without a notification-fd file means the
	// service is already running.
	case fields[1] == "true" || !fsx.Exists(filepath.Join(service, "notification-fd")):
		return UnitRunning
	}
	return UnitStarting
}

// output returns what the journal kept of a systemd unit's last output. A runit or s6 service prints into whatever its supervisor
// logs to, which icebath does not know.
func (u Unit) output(ctx context.Context) string {
	if u.Kind != Systemd {
		return ""
	}
	argv := []string{"journalctl"}
	if u.Scope == "user" {
		argv = append(argv, "--user")
	}
	out, _ := manage(ctx, append(argv, "-u", u.Name, "-n", "40", "--no-pager", "-o", "cat")...)
	return string(out)
}

// command returns the service manager command that brings the unit to a state: start, stop or restart.
func (u Unit) command(verb string) []string {
	path := filepath.Join(u.Scope, u.Name)
	switch u.Kind {
	case Runit:
		word := "up"
		switch verb {
		case "stop":
			word = "down"
		case "restart":
			word = "restart"
		}
		return []string{"sv", word, path}
	case S6:
		word := "-u"
		switch verb {
		case "stop":
			word = "-d"
		case "restart":
			word = "-r"
		}
		return []string{S6Program("s6-svc"), word, path}
	}
	return systemctl(u.Scope == "user", "--no-ask-password", verb, "--no-block", u.Name)
}

func (u Unit) start(ctx context.Context) error {
	switch u.Kind {
	case Systemd:
		if u.State == UnitFailed {
			manage(ctx, systemctl(u.Scope == "user", "reset-failed", u.Name)...)
		}
	case Runit, S6:
		// The down file keeps a supervisor from starting the service at boot, so a started service loses it unless it is manual.
		if u.Owned && !u.Manual {
			os.Remove(filepath.Join(u.Scope, u.Name, "down"))
		}
	}
	_, err := manage(ctx, u.command("start")...)
	return u.asRoot("start", err)
}

func (u Unit) stop(ctx context.Context) error {
	_, err := manage(ctx, u.command("stop")...)
	return u.asRoot("stop", err)
}

func (u Unit) restart(ctx context.Context) error {
	switch u.Kind {
	case Systemd:
		if u.State == UnitFailed {
			manage(ctx, systemctl(u.Scope == "user", "reset-failed", u.Name)...)
		}
	case Runit:
		if u.Owned && !u.Manual {
			os.Remove(filepath.Join(u.Scope, u.Name, "down"))
		}
	case S6:
		service := filepath.Join(u.Scope, u.Name)
		if u.Owned && !u.Manual {
			os.Remove(filepath.Join(service, "down"))
		}
		// s6-svc -r does nothing when the service is down, so a stopped service is brought up with -u instead.
		if scannedState(ctx, S6, service) == UnitStopped {
			_, err := manage(ctx, u.command("start")...)
			return err
		}
	}
	_, err := manage(ctx, u.command("restart")...)
	return u.asRoot("restart", err)
}

// withoutVariable returns a copy of env with every NAME=value entry matching name removed.
func withoutVariable(env []string, name string) []string {
	return slices.DeleteFunc(env, func(entry string) bool { return strings.HasPrefix(entry, name+"=") })
}

// withVariable returns env, a list of NAME=value entries, with name set to value.
func withVariable(env []string, name, value string) []string {
	return append(withoutVariable(env, name), name+"="+value)
}

// runtimeFolder returns the runtime folder of this account's systemd manager: XDG_RUNTIME_DIR when this account owns it, else
// /run/user/<uid> when this account owns that, so a folder another account's environment left behind, as after su or sudo -u, is never
// used. It returns empty when this account has neither.
func runtimeFolder() string {
	own := func(path string) bool {
		info, err := os.Stat(path)
		if err != nil || !info.IsDir() {
			return false
		}
		stat, ok := info.Sys().(*syscall.Stat_t)
		return ok && int(stat.Uid) == os.Getuid()
	}
	if path := os.Getenv("XDG_RUNTIME_DIR"); filepath.IsAbs(path) && own(path) {
		return path
	}
	if path := filepath.Join("/run/user", strconv.Itoa(os.Getuid())); own(path) {
		return path
	}
	return ""
}

// managerSockets are the sockets, inside the runtime folder, either of which lets systemctl --user reach this account's manager.
var managerSockets = []string{"systemd/private", "bus"}

// userManager reports whether a systemd manager for this account answers in this session.
func userManager() bool {
	runtime := runtimeFolder()
	if runtime == "" {
		return false
	}
	for _, socket := range managerSockets {
		if fsx.Exists(filepath.Join(runtime, socket)) {
			return true
		}
	}
	return false
}

// managerRise bounds how long awaken waits for this account's systemd manager to come up once systemd keeps it running.
const managerRise = 5 * time.Second

// awaken brings up this account's systemd manager where systemd runs the system but no manager runs for this account, as in a session
// reached over SSH or through su: it asks logind to keep the account's manager running, which polkit lets an ordinary account do on
// most systems, and waits for the manager's sockets. It returns what it did, or empty when nothing was needed or it did not help, in
// which case backend says why no service can be installed.
func awaken(ctx context.Context) string {
	if !fsx.IsDir(systemdBooted) || os.Geteuid() == 0 || userManager() || proc.Contained() {
		return ""
	}
	if _, err := exec.LookPath("loginctl"); err != nil {
		return ""
	}
	account, err := user.Current()
	if err != nil {
		return ""
	}
	if _, err := manage(ctx, "loginctl", "enable-linger", account.Username); err != nil {
		return ""
	}
	runtime := filepath.Join("/run/user", strconv.Itoa(os.Getuid()))
	var paths []string
	for _, socket := range managerSockets {
		paths = append(paths, filepath.Join(runtime, socket))
	}
	ctx, cancel := context.WithTimeout(ctx, managerRise)
	defer cancel()
	watch := fsx.NewWatch(paths...)
	defer watch.Close()
	for !userManager() {
		// A watch the file system does not report reliably is backed by a look each askPoll.
		var timer *time.Timer
		var tick <-chan time.Time
		if !watch.Trusted() {
			timer = time.NewTimer(askPoll)
			tick = timer.C
		}
		select {
		case <-ctx.Done():
		case <-watch.Changed():
		case <-tick:
		}
		if timer != nil {
			timer.Stop()
		}
		if ctx.Err() != nil {
			return ""
		}
	}
	return "Asked logind to keep the systemd manager of " + account.Username + " running, so the service can be installed and keeps " +
		"running while you are signed out."
}

// advice has nothing to add on Linux: systemd, runit and s6 report every state when they are asked.
func advice(Unit) []string {
	return nil
}

// s6Folder is the folder of an s6-overlay container whose services s6-svscan, the container's first process, picks up while it runs.
const s6Folder = "/run/service"

// s6Scan returns the s6-overlay folder icebath may write a service into: this computer is an s6-overlay container, s6-svscan is its
// first process, and this process runs as root, as the container's own services do.
func s6Scan() string {
	comm, err := os.ReadFile("/proc/1/comm")
	if err != nil || strings.TrimSpace(string(comm)) != "s6-svscan" || !fsx.IsDir("/run/s6/basedir") || os.Geteuid() != 0 ||
		!fsx.IsDir(s6Folder) {
		return ""
	}
	if _, err := exec.LookPath(S6Program("s6-svc")); err != nil {
		return ""
	}
	return s6Folder
}

// runitFolder returns the folder a runit supervisor of this account scans, where icebath may write a service: SVDIR or the Termux
// service folder for an ordinary account, and the system's folder for root.
func runitFolder() string {
	if _, err := exec.LookPath("sv"); err != nil {
		return ""
	}
	for _, scan := range scanFolders() {
		if scan[1] != Runit || !fsx.IsDir(scan[0]) {
			continue
		}
		system := scan[0] == "/etc/service" || scan[0] == "/var/service" || scan[0] == "/service"
		if system == (os.Geteuid() == 0) {
			return scan[0]
		}
	}
	return ""
}

// rewritable reports whether enroll would write this very definition: a system unit as root, a unit of this account otherwise, and
// a runit service in the folder this account's supervisor scans.
func (u Unit) rewritable() bool {
	switch u.Kind {
	case Systemd:
		return (u.Scope == "user") == (os.Geteuid() != 0)
	case Runit:
		return u.Scope == fsx.Resolved(runitFolder())
	case S6:
		return s6Scan() != "" && u.Scope == fsx.Resolved(s6Scan())
	}
	return false
}

func backend() (string, string) {
	keep := " Until then, keep an icebath server running yourself by starting the program icebath, which takes no arguments."
	switch {
	case fsx.IsDir(systemdBooted) && os.Geteuid() == 0:
		return Systemd, ""
	// A service of this account inside a container lives in the home folder, which is often the host's own mounted into the container,
	// so the host's manager would start a second server for the same settings.
	case fsx.IsDir(systemdBooted) && userManager() && !proc.Contained():
		return Systemd, ""
	case runitFolder() != "":
		return Runit, ""
	case s6Scan() != "":
		return S6, ""
	case fsx.IsDir(systemdBooted) && proc.Contained():
		return "", "A service of this account would be written to the home folder, which in a container is often the host's own home " +
			"folder mounted into it, so the host would start a second icebath server for the same settings. Make icebath the command the " +
			"container runs and give the container a restart policy, or, where systemd runs this container, install the service as root."
	case fsx.IsDir(systemdBooted):
		return "", "systemd runs no service manager for this account in this session, which happens after switching accounts with su or " +
			"sudo. Sign in to the account directly and install the service there." + keep
	case proc.Termux():
		return "", "Termux has no service manager until termux-services is installed. Run pkg install termux-services, restart Termux, " +
			"and install the service again." + keep
	case proc.WSL():
		return "", "This WSL distribution runs without systemd. Add systemd=true under [boot] in /etc/wsl.conf, run wsl --shutdown in " +
			"Windows, and install the service again." + keep
	case proc.Contained():
		return "", "This container has no service manager icebath can install a service with. Make icebath the command the container " +
			"runs, or add it to the container's own supervisor."
	}
	return "", "This system has neither systemd nor a runit service folder for this account, so icebath cannot install a service " +
		"here. Start icebath from the system's own startup scripts."
}

// quoted writes a value as one double-quoted word of a unit file, escaping what systemd would change: a backslash, a quote, a percent
// sign, which starts a specifier, and a control character, which C escapes carry. command also escapes the dollar sign, which systemd
// expands in a command line and leaves alone in an environment assignment.
func quoted(value string, command bool) string {
	var b strings.Builder
	b.WriteByte('"')
	for _, r := range value {
		switch {
		case r == '\\' || r == '"':
			b.WriteByte('\\')
			b.WriteRune(r)
		case r == '%':
			b.WriteString("%%")
		case r == '$' && command:
			b.WriteString("$$")
		case r == '\n':
			b.WriteString(`\n`)
		case r == '\t':
			b.WriteString(`\t`)
		case r < 0x20 || r == 0x7f:
			fmt.Fprintf(&b, `\x%02x`, r)
		default:
			b.WriteRune(r)
		}
	}
	b.WriteByte('"')
	return b.String()
}

// commented writes a path for a comment line of a definition, where a line break would end the comment and start a directive.
func commented(path string) string {
	return strconv.Quote(path)
}

// asRoot adds to a refused systemd command on a unit of the system the way to run it, which needs root.
func (u Unit) asRoot(verb string, err error) error {
	if err == nil || u.Kind != Systemd || u.Scope != "system" || os.Geteuid() == 0 {
		return err
	}
	return refused(ServiceCommandFailed, err.Error()+" "+capital(u.Said())+" is a service of the system, so changing it needs root. Run sudo "+
		strings.Join(systemctl(false, verb, u.Name), " ")+".")
}

// pinned returns the settings folder a unit's environment assignments name, or empty when they name none.
func pinned(env []string) string {
	folder := ""
	for _, pair := range env {
		if value, ok := strings.CutPrefix(pair, "ICEBATH_HOME="); ok {
			folder = value
		}
	}
	return folder
}

// enroll writes the definition.
func enroll(ctx context.Context, dir, exe string, s shape) (Unit, []string, error) {
	kind, _ := backend()
	switch kind {
	case Runit:
		return enrollRunit(ctx, dir, exe, runitFolder(), Runit, s)
	case S6:
		return enrollRunit(ctx, dir, exe, s6Scan(), S6, s)
	}
	search, boot, manual, off := s.search, s.boot, s.manual, s.off
	own := os.Geteuid() != 0
	name := unitName(dir) + ".service"
	unit := Unit{Supervisor: Supervisor{Kind: Systemd, Name: name, Scope: "system"}, File: filepath.Join("/etc/systemd/system", name),
		Program: exe, Folder: dir, Owned: true, State: UnitStopped, Lingers: true, grace: s.stop}
	wanted, network := "multi-user.target", "After=network-online.target\nWants=network-online.target\n"
	if own {
		unit.Scope, unit.File, unit.Lingers = "user", filepath.Join(userUnitFolder(), name), false
		wanted, network = "default.target", ""
	}
	existing, had := readUnit(unit.File, nil)
	if had && !existing.owned {
		return unit, nil, refused(ServiceForeign, "The unit file "+unit.File+" exists and was not written by icebath. Move it away, then "+
			"install the service again.")
	}
	if had {
		if err := another(unit.File, pinned(existing.env), dir); err != nil {
			return unit, nil, err
		}
	}
	// The unit names the settings folder and the search path this process runs with, so the service finds the same folder and the
	// same programs whatever environment the service manager starts it in.
	environment := "Environment=" + quoted("ICEBATH_HOME="+dir, false) + "\n"
	if search != "" {
		environment += "Environment=" + quoted("PATH="+search, false) + "\n"
	}
	text := "# " + ownedMark + " for the settings folder " + commented(dir) + ". Installing the service again rewrites this file.\n" +
		"[Unit]\nDescription=icebath server\nStartLimitIntervalSec=0\n" + network +
		"\n[Service]\nType=notify\nNotifyAccess=main\nExecStart=" + quoted(exe, true) + "\nWorkingDirectory=~\n" + environment +
		// A server that finds its settings folder served by another ends with HeldExit and stays stopped: started again every five
		// seconds it would only find the folder held again.
		"Restart=on-failure\nRestartSec=5\nRestartForceExitStatus=75\nRestartPreventExitStatus=" + strconv.Itoa(HeldExit) +
		"\nSuccessExitStatus=75\nKillMode=mixed\nTimeoutStopSec=" + seconds(s.stop) + "\n" +
		"WatchdogSec=120\nUMask=0077\nExecStopPost=" + cgroupReaper() + "\n" +
		"\n[Install]\nWantedBy=" + wanted + "\n"
	// A refresh leaves a unit file that already reads as this build writes it, so systemd reloads and enables nothing.
	if data, ok := readDefinition(unit.File); s.refresh && ok && string(data) == text {
		return unit, nil, nil
	}
	if s.check {
		return unit, differs(unit.File), nil
	}
	if err := os.MkdirAll(filepath.Dir(unit.File), 0o755); err != nil {
		return unit, nil, refused(ServiceCommandFailed, "The folder "+filepath.Dir(unit.File)+" could not be created: "+err.Error()+".")
	}
	if err := fsx.Write(unit.File, []byte(text), 0o644); err != nil {
		return unit, nil, refused(ServiceCommandFailed, "The unit file "+unit.File+" could not be written: "+err.Error()+".")
	}
	lines := []string{"Wrote " + unit.File + "."}
	if _, err := manage(ctx, systemctl(own, "daemon-reload")...); err != nil {
		return unit, lines, err
	}
	// systemd takes a unit of this name from the first folder of its search path that holds one, which may be another file than the
	// one written here, such as when this process runs with another home folder than the account's manager.
	if out, err := manage(ctx, systemctl(own, "show", name, "--property=FragmentPath", "--value")...); err == nil {
		if runs := strings.TrimSpace(string(out)); runs != "" && folded(runs) != folded(unit.File) {
			if !had {
				os.Remove(unit.File)
				manage(ctx, systemctl(own, "daemon-reload")...)
			}
			return unit, nil, refused(ServiceForeign, "systemd runs "+name+" from "+runs+", not from "+unit.File+", which icebath wrote, so the "+
				"service would not run this settings folder. Install the service from an icebath that runs with the account's own home "+
				"folder, or remove "+runs+" first.")
		}
	}
	unit.loaded = true
	if manual {
		// A unit turned on by an earlier install is turned off, so the service runs only when started.
		if _, err := manage(ctx, systemctl(own, "disable", name)...); err != nil {
			return unit, lines, err
		}
		unit.Manual = true
		return unit, append(lines, "Left "+unit.Said()+" off at sign-in and boot, so it runs only when started."), nil
	}
	if off {
		return unit, append(lines, "Left "+unit.Said()+" turned off, as it was."), nil
	}
	if _, err := manage(ctx, systemctl(own, "enable", name)...); err != nil {
		return unit, lines, err
	}
	unit.Enabled = true
	lines = append(lines, "Turned on "+unit.Said()+", so it starts when you sign in.")
	if !own {
		lines[len(lines)-1] = "Turned on " + unit.Said() + ", so it starts when this computer starts."
		return unit, lines, nil
	}
	account, err := user.Current()
	if err != nil {
		return unit, lines, nil
	}
	unit.Lingers = fsx.Exists(filepath.Join(lingerFolder, account.Username))
	switch {
	case unit.Lingers:
		lines = append(lines, "The service keeps running while you are signed out.")
	case boot:
		if _, err := manage(ctx, "loginctl", "enable-linger", account.Username); err != nil {
			lines = append(lines, "The service stops when you sign out, because systemd refused to keep it running: "+err.Error()+
				" Run sudo loginctl enable-linger "+account.Username+" to keep it running.")
		} else {
			unit.Lingers = true
			lines = append(lines, "The service keeps running while you are signed out and starts when this computer starts.")
		}
	default:
		lines = append(lines, "The service stops when you sign out. Install it again and ask for boot, or run loginctl enable-linger "+
			account.Username+", to keep it running.")
	}
	return unit, lines, nil
}

// manualMark is the comment line of a run script icebath wrote for a service that starts only when asked. Its down file stays, so the
// supervisor never starts it at boot.
const manualMark = "# Started only on request."

// enrollRunit writes a runit service folder. It leaves a down file, so the supervisor does not start the service the moment the
// folder appears, and the first start removes it, unless the service is manual, which keeps it.
func enrollRunit(ctx context.Context, dir, exe, scan, kind string, s shape) (Unit, []string, error) {
	search, manual, off := s.search, s.manual, s.off
	service := filepath.Join(scan, unitName(dir))
	unit := Unit{Supervisor: Supervisor{Kind: kind, Name: filepath.Base(service), Scope: scan}, File: filepath.Join(service, "run"),
		Program: exe, Folder: dir, Owned: true, State: UnitStopped, Lingers: true, loaded: true}
	existing, ok := readRun(unit.File)
	if ok && !existing.owned || !ok && fsx.Lexists(unit.File) {
		return unit, nil, refused(ServiceForeign, "The run script "+unit.File+" exists and was not written by icebath. Move it away, then "+
			"install the service again.")
	}
	if ok {
		if err := another(unit.File, existing.env["ICEBATH_HOME"], dir); err != nil {
			return unit, nil, err
		}
	}
	single := func(value string) string { return "'" + strings.ReplaceAll(value, "'", `'\''`) + "'" }
	text := "#!" + proc.Shell() + "\n# " + ownedMark + " for the settings folder " + commented(dir) + ". Installing the service again rewrites " +
		"this file.\n"
	if manual {
		text += manualMark + "\n"
	}
	text += "export ICEBATH_HOME=" + single(dir) + "\n"
	if search != "" {
		text += "export PATH=" + single(search) + "\n"
	}
	text += "exec " + single(exe) + " 2>&1\n"
	// A server that finds its settings folder served by another ends with HeldExit, which the finish script turns into a stop that lasts
	// until the next start, as runit and s6 otherwise start the server again after any exit. s6 reads exit status 125 of the finish
	// script as such a stop, and runit hears it from sv.
	finish := "#!" + proc.Shell() + "\n# " + ownedMark + ". Installing the service again rewrites this file.\n"
	if kind == S6 {
		finish += "[ \"$1\" = " + strconv.Itoa(HeldExit) + " ] && exit 125\nexit 0\n"
	} else {
		finish += "[ \"$1\" = " + strconv.Itoa(HeldExit) + " ] && exec sv down \"$PWD\"\nexit 0\n"
	}
	// A refresh leaves a run script and finish script that already read as this build writes them, with the down file as it is.
	finished, _ := readDefinition(filepath.Join(service, "finish"))
	if data, ok := readDefinition(unit.File); s.refresh && ok && string(data) == text && string(finished) == finish &&
		fsx.Lexists(filepath.Join(service, "down")) == (manual || off) {
		unit.Enabled, unit.Manual = !manual && !off, manual
		return unit, nil, nil
	}
	if s.check {
		return unit, differs(unit.File), nil
	}
	// A new service folder is built under a name starting with a dot, which neither runsvdir nor s6-svscan picks up, and appears whole in
	// one rename, so the supervisor never sees a folder without its down file and run script.
	building := service
	if !fsx.Lexists(service) {
		building = filepath.Join(scan, "."+filepath.Base(service)+".new")
		os.RemoveAll(building)
	}
	if err := os.MkdirAll(building, 0o755); err != nil {
		return unit, nil, refused(ServiceCommandFailed, "The service folder "+service+" could not be created: "+err.Error()+".")
	}
	if building != service || manual || off {
		if err := fsx.Write(filepath.Join(building, "down"), nil, 0o644); err != nil {
			os.RemoveAll(filepath.Join(scan, "."+filepath.Base(service)+".new"))
			return unit, nil, refused(ServiceCommandFailed, "The service folder "+service+" could not be written: "+err.Error()+".")
		}
	}
	if err := fsx.Write(filepath.Join(building, "run"), []byte(text), 0o755); err != nil {
		os.RemoveAll(filepath.Join(scan, "."+filepath.Base(service)+".new"))
		return unit, nil, refused(ServiceCommandFailed, "The run script "+unit.File+" could not be written: "+err.Error()+".")
	}
	if building != service {
		if err := os.Rename(building, service); err != nil {
			os.RemoveAll(building)
			return unit, nil, refused(ServiceCommandFailed, "The service folder "+service+" could not be created: "+err.Error()+".")
		}
	}
	if err := fsx.Write(filepath.Join(service, "finish"), []byte(finish), 0o755); err != nil {
		return unit, nil, refused(ServiceCommandFailed, "The finish script of "+service+" could not be written: "+err.Error()+".")
	}
	unit.Enabled, unit.Manual = !fsx.Lexists(filepath.Join(service, "down")), manual
	lines := []string{"Wrote " + unit.File + "."}
	if kind == S6 {
		// s6 starts the server again after any other exit, as runit does, unless the service was stopped on request.
		if _, err := manage(ctx, S6Program("s6-svscanctl"), "-a", scan); err != nil {
			return unit, lines, err
		}
		lines = append(lines, "s6 runs the service until this container restarts, as it forgets the services added while it runs. Add "+
			"icebath to the container image's own services to keep it.")
	}
	switch {
	case manual:
		lines = append(lines, "The service runs only when started, never at boot.")
	case !unit.Enabled && kind == Runit:
		lines = append(lines, "The service starts with this computer once it has been started for the first time.")
	}
	return unit, lines, nil
}

func (u Unit) remove(ctx context.Context) ([]string, error) {
	switch u.Kind {
	case Systemd:
		own := u.Scope == "user"
		var lines []string
		if _, err := manage(ctx, systemctl(own, "disable", u.Name)...); err != nil {
			lines = append(lines, err.Error())
		}
		if err := os.Remove(u.File); err != nil && !errors.Is(err, os.ErrNotExist) {
			return lines, refused(ServiceCommandFailed, "The unit file "+u.File+" could not be removed: "+err.Error()+".")
		}
		lines = append(lines, "Removed "+u.File+".")
		// The stop comes last, because it ends this process when this process is the service.
		_, err := manage(ctx, systemctl(own, "--no-ask-password", "stop", "--no-block", u.Name)...)
		manage(ctx, systemctl(own, "daemon-reload")...)
		return lines, err
	case Runit, S6:
		if !u.Owned {
			break
		}
		service := filepath.Join(u.Scope, u.Name)
		// The down file keeps the supervisor from starting the service again while its folder is taken apart.
		fsx.Write(filepath.Join(service, "down"), nil, 0o644)
		manage(ctx, u.command("stop")...)
		if err := os.RemoveAll(service); err != nil {
			return nil, refused(ServiceCommandFailed, "The service folder "+service+" could not be removed: "+err.Error()+".")
		}
		if u.Kind == S6 {
			manage(ctx, S6Program("s6-svscanctl"), "-a", u.Scope)
		}
		return []string{"Removed " + service + "."}, nil
	}
	return nil, refused(ServiceForeign, capital(u.Said())+" is defined by the system that supervises it. Remove it there.")
}

// remembered has nothing to say on Linux: systemd, runit and s6 report every refusal when they are asked.
func remembered(string) []string {
	return nil
}
