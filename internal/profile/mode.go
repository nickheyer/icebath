package profile

import (
	"context"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/launch"
	"github.com/lotekrelay/icebath/v2/internal/profile/home"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/proc"
)

// Startup watchdog lease duration and renewal interval for directory ownership walks.
const (
	handLease = 15 * time.Minute
	handRenew = 4096
)

// Startup watchdog phase names for container volume and home directory ownership transfers.
const (
	volumePhase = "container_volume"
	ownerPhase  = "home_owner"
)

// facts collects environment and filesystem metadata needed to resolve the icebath home policy.
func facts(managed, folder string, imaged bool) home.Facts {
	user, _ := os.UserHomeDir()
	configured, _ := os.UserConfigDir()
	cwd, _ := os.Getwd()
	f := home.Facts{Getenv: os.Getenv, User: user, Config: configured, Cwd: cwd, Windows: runtime.GOOS == "windows", Contained: proc.Contained(),
		Managed: managed, Imaged: imaged, UID: os.Geteuid(), OwnerUID: -1, OwnerGID: -1}
	if folder != "" {
		if uid, gid, ok := ownerIDs(folder); ok {
			f.OwnerUID, f.OwnerGID = uid, gid
		}
	}
	return f
}

// Settled resolves the active home directory, permissions, and ownership policy for cfg.
func Settled(cfg *config.Config) home.Home {
	h, err := home.Resolve(facts(cfg.ManagedSystem(), cfg.Dir(), imaged()))
	if err != nil {
		h.Refused = append(h.Refused, err.Error())
	}
	return h
}

// Kept returns the Kept that Settled reports for cfg: who keeps file and directory modes, or "" when icebath sets them itself. It reads
// only what decides that answer, so it never checks the owner of the data folder or the container image, and it asks for the working
// directory, the package manager and the container only when the answer depends on them.
func Kept(cfg *config.Config) string {
	user, _ := os.UserHomeDir()
	configured, _ := os.UserConfigDir()
	cwd := func() string {
		dir, _ := os.Getwd()
		return dir
	}
	return home.Kept(home.Facts{Getenv: os.Getenv, User: user, Config: configured, Windows: runtime.GOOS == "windows"}, cwd,
		cfg.ManagedSystem, proc.Contained)
}

// folders lists the icebath root, profiles directory, profile directories, and their immediate subdirectories, excluding symlinks below root.
func folders(root string) []string {
	if operatorLinked(root, root) {
		return nil
	}
	out := []string{root}
	var profiles []string
	profilesDir := filepath.Join(root, "profiles")
	if !operatorLinked(root, profilesDir) {
		if entries, err := os.ReadDir(profilesDir); err == nil {
			out = append(out, profilesDir)
			shaped := id()
			for _, entry := range entries {
				dir := filepath.Join(profilesDir, entry.Name())
				if entry.IsDir() && shaped.MatchString(entry.Name()) && !operatorLinked(root, dir) {
					profiles = append(profiles, dir)
				}
			}
		}
	}
	for _, dir := range append([]string{root}, profiles...) {
		entries, err := os.ReadDir(dir)
		if err != nil {
			continue
		}
		for _, entry := range entries {
			sub := filepath.Join(dir, entry.Name())
			if entry.IsDir() && entry.Name() != "profiles" && !operatorLinked(root, sub) {
				out = append(out, sub)
			}
		}
	}
	return append(out, profiles...)
}

// secure applies the resolved mode and (when running as root) ownership to dir without following symlinks.
func secure(h home.Home, dir string) (bool, error) {
	info, err := os.Lstat(dir)
	if err != nil || !info.IsDir() {
		return false, err
	}
	changed := false
	if h.Kept == "" && Unlike(h, info.Mode()) {
		if err := os.Chmod(dir, h.Mode); err != nil {
			return false, err
		}
		changed = true
	}
	if h.Owned() && os.Geteuid() == 0 {
		uid, gid, ok := ownerIDs(dir)
		if ok && (h.UID >= 0 && uid != h.UID || h.GID >= 0 && gid != h.GID) {
			if err := os.Lchown(dir, h.UID, h.GID); err != nil {
				return changed, err
			}
			changed = true
		}
	}
	return changed, nil
}

// Unlike reports whether mode differs from h.Mode in permission, setuid, setgid, or sticky bits.
func Unlike(h home.Home, mode fs.FileMode) bool {
	kept := fs.ModePerm | fs.ModeSetuid | fs.ModeSetgid | fs.ModeSticky
	return mode&kept != h.Mode&kept
}

// Unsettled returns up to most directories under cfg with permissions differing from the resolved home mode.
func Unsettled(cfg *config.Config, most int) []string {
	h := Settled(cfg)
	if h.Kept != "" {
		return nil
	}
	var out []string
	for _, dir := range folders(cfg.Dir()) {
		if info, err := os.Lstat(dir); err == nil && info.IsDir() && Unlike(h, info.Mode()) {
			out = append(out, dir)
			if len(out) >= most {
				break
			}
		}
	}
	return out
}

// opened lists the icebath folder root and its profiles folder the way folders lists them, without listing either folder.
func opened(root string) []string {
	if operatorLinked(root, root) {
		return nil
	}
	out := []string{root}
	if profilesDir := filepath.Join(root, "profiles"); !operatorLinked(root, profilesDir) && readable(profilesDir) {
		out = append(out, profilesDir)
	}
	return out
}

// readable reports whether dir opens for reading, as listing it needs.
func readable(dir string) bool {
	f, err := os.Open(dir)
	if err != nil {
		return false
	}
	f.Close()
	return true
}

// secureAll applies h's mode and ownership to every folder in dirs, returning the count changed and a sentence for each it could not
// update.
func secureAll(h home.Home, dirs []string) (int, []string) {
	changed := 0
	var problems []string
	for _, dir := range dirs {
		did, err := secure(h, dir)
		if err != nil {
			problems = append(problems, "Failed to update permissions or ownership on "+dir+": "+err.Error()+".")
			continue
		}
		if did {
			changed++
		}
	}
	return changed, problems
}

// Settle applies the resolved directory permissions and ownership across the home tree, returning the count changed and any errors.
func Settle(cfg *config.Config, lease *launch.Startup) (int, []string) {
	h := Settled(cfg)
	changed, problems := secureAll(h, folders(cfg.Dir()))
	if h.Owned() && os.Geteuid() == 0 {
		given, left, err := give(cfg.Dir(), h.UID, h.GID, lease)
		switch {
		case err != nil:
			problems = append(problems, "Failed to transfer file ownership in "+cfg.Dir()+" to configured owner ("+h.By+"): "+err.Error())
		case left != "":
			problems = append(problems, "In "+cfg.Dir()+", "+left)
		}
		changed += given
	}
	// When elevated on Windows, grant ownership back so unelevated runs can still access these directories.
	if fsx.Elevated() {
		for _, dir := range folders(cfg.Dir()) {
			if err := fsx.Give(dir); err != nil {
				problems = append(problems, "Failed to grant directory ownership for "+dir+" back to your user from administrator run: "+err.Error())
			}
		}
	}
	return changed, problems
}

// privileged reports whether this process runs as root, or elevated on Windows, so the folders it settles are ones an unprivileged
// process could not repair afterwards.
func privileged() bool {
	return os.Geteuid() == 0 || fsx.Elevated()
}

// settle resolves and applies directory permissions and ownership on load, logging any warnings or changes, and returns the resolved
// home. A privileged process settles every folder here. Any other settles the icebath folder and its profiles folder, leaving the opened
// profile's folder to settleOpened and every other folder to Activate (settleRest).
func (p *Profiles) settle(ctx context.Context) home.Home {
	h := Settled(p.config)
	for _, refused := range h.Refused {
		log.Warn().Msg(refused)
	}
	if privileged() {
		p.start.mu.Lock()
		p.start.whole = true
		p.start.mu.Unlock()
		changed, problems := Settle(p.config, launch.StartupOf(ctx))
		applied(h, changed, problems)
		return h
	}
	dirs := opened(p.config.Dir())
	p.start.mu.Lock()
	p.start.settled = dirs
	p.start.mu.Unlock()
	changed, problems := secureAll(h, dirs)
	applied(h, changed, problems)
	return h
}

// settleOpened settles the folder of profile name, the profile this start opens on, the way Settle does, unless settle already settled
// every folder.
func (p *Profiles) settleOpened(h home.Home, name string) {
	root, dir := p.config.Dir(), p.config.ProfileDir(name)
	p.start.mu.Lock()
	listed := slices.Contains(p.start.settled, filepath.Dir(dir))
	if p.start.whole || !listed || !id().MatchString(name) || operatorLinked(root, dir) || slices.Contains(p.start.settled, dir) {
		p.start.mu.Unlock()
		return
	}
	p.start.settled = append(p.start.settled, dir)
	p.start.mu.Unlock()
	changed, problems := secureAll(h, []string{dir})
	applied(h, changed, problems)
}

// settleRest settles every folder Settle would that settle and settleOpened left alone.
func (p *Profiles) settleRest(settled []string) {
	h := Settled(p.config)
	var rest []string
	for _, dir := range folders(p.config.Dir()) {
		if !slices.Contains(settled, dir) {
			rest = append(rest, dir)
		}
	}
	changed, problems := secureAll(h, rest)
	applied(h, changed, problems)
}

// applied logs the problems and the count of folders changed by settling them with h.
func applied(h home.Home, changed int, problems []string) {
	for _, problem := range problems {
		log.Warn().Msg(problem)
	}
	if changed > 0 {
		log.Info().Int("entries", changed).Str("mode", home.Octal(h.Mode)).Msg("Applied configured permissions and ownership to icebath directories")
	}
}

// secureProfile applies home permissions, group sharing, and ownership to a newly created, imported, or installed profile directory.
func (p *Profiles) secureProfile(name string) {
	h := Settled(p.config)
	dir := p.config.ProfileDir(name)
	paths := []string{filepath.Dir(dir), dir}
	if entries, err := os.ReadDir(dir); err == nil {
		for _, entry := range entries {
			if entry.IsDir() {
				paths = append(paths, filepath.Join(dir, entry.Name()))
			}
		}
	}
	root := p.config.Dir()
	for _, path := range paths {
		if operatorLinked(root, path) {
			continue
		}
		// Apply group-shared permissions inside managed homes to the profile's own directories, not the parent profiles directory.
		if path != paths[0] {
			if err := shareMade(h, path); err != nil {
				log.Warn().Err(err).Str("folder", path).Msg("Failed to set group-shared permissions on profile directory")
			}
		}
		if _, err := secure(h, path); err != nil {
			log.Warn().Err(err).Str("folder", path).Msg("Failed to set configured permissions or ownership on profile directory")
		}
		if err := fsx.Give(path); err != nil {
			log.Warn().Err(err).Str("folder", path).Msg("Failed to grant ownership of administrator-created profile directory to user")
		}
	}
	if !operatorLinked(root, dir) && h.Owned() && os.Geteuid() == 0 {
		if _, left, err := give(dir, h.UID, h.GID, nil); err != nil || left != "" {
			log.Warn().Err(err).Str("left", left).Str("folder", dir).Msg("Some files in profile directory could not be transferred to owner")
		}
	}
}
