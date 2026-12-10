package profile

import (
	"context"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/launch"
	"github.com/nickheyer/icebath/v2/internal/profile/home"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/proc"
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
			for _, entry := range entries {
				dir := filepath.Join(profilesDir, entry.Name())
				if entry.IsDir() && id.MatchString(entry.Name()) && !operatorLinked(root, dir) {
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

// Settle applies the resolved directory permissions and ownership across the home tree, returning the count changed and any errors.
func Settle(cfg *config.Config, lease *launch.Startup) (int, []string) {
	h := Settled(cfg)
	changed := 0
	var problems []string
	for _, dir := range folders(cfg.Dir()) {
		did, err := secure(h, dir)
		if err != nil {
			problems = append(problems, "Failed to update permissions or ownership on "+dir+": "+err.Error()+".")
			continue
		}
		if did {
			changed++
		}
	}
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

// settle resolves and applies directory permissions and ownership on load, logging any warnings or changes.
func (p *Profiles) settle(ctx context.Context) {
	h := Settled(p.config)
	for _, refused := range h.Refused {
		log.Warn().Msg(refused)
	}
	changed, problems := Settle(p.config, launch.StartupOf(ctx))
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
