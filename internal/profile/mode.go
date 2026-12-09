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

// Progress lease a walk handing folders to an owner takes from the startup watchdog before it starts, renewed every handRenew entries it
// visits, so a walk that moves on keeps its lease and one stuck on a single entry loses it
const (
	handLease = 15 * time.Minute
	handRenew = 4096
)

// Phases of the start those walks lease under, as the watchdog's dump names them: the data volume of the container image handed to its
// account, and the settings folder given to the owner ICEBATH_UID names
const (
	volumePhase = "container_volume"
	ownerPhase  = "home_owner"
)

// What this process and the system say of the home: its variables, the user's folders, the working folder, the system, the container and
// the image, the package manager that keeps the install, the user it runs as and the owner of the folder as it stands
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

// How the home stands for the settings, worked out now: the folder of icebath's settings and profiles, the mode its folders are made with
// and who they are given to, and what of the variables is not taken, in words
func Settled(cfg *config.Config) home.Home {
	h, err := home.Resolve(facts(cfg.ManagedSystem(), cfg.Dir(), imaged()))
	if err != nil {
		h.Refused = append(h.Refused, err.Error())
	}
	return h
}

// The folders of the settings folder whose mode and owner the home decides: the settings folder, the folder of the profiles, each
// profile's folder, and the folders right below each, as alpha made a home and its standard folders. Never what a link at or below the
// settings folder leads to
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

// Puts the home's mode on the folder and, for a process running as root, gives it to the home's owner: never through a link, nothing for
// what is no folder. true when it changed anything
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

// Whether a folder's mode is not the one the home makes folders with: its permission, set-user, set-group and sticky bits
func Unlike(h home.Home, mode fs.FileMode) bool {
	kept := fs.ModePerm | fs.ModeSetuid | fs.ModeSetgid | fs.ModeSticky
	return mode&kept != h.Mode&kept
}

// Folders of the settings folder whose mode is not the home's, at most the count given, for the doctor to name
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

// Puts the home in force on the folders of the settings folder: each gets the mode, and a process running as root that the home names an
// owner for gives them, and what is below them, to it, under a progress lease of the startup watchdog given, nil for none. How many
// folders changed, and what went wrong, a sentence each
func Settle(cfg *config.Config, lease *launch.Startup) (int, []string) {
	h := Settled(cfg)
	changed := 0
	var problems []string
	for _, dir := range folders(cfg.Dir()) {
		did, err := secure(h, dir)
		if err != nil {
			problems = append(problems, "The folder "+dir+" did not take the mode or the owner the home asks: "+err.Error()+".")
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
			problems = append(problems, "The files in "+cfg.Dir()+" could not be given to their configured owner ("+h.By+"): "+err.Error())
		case left != "":
			problems = append(problems, "In "+cfg.Dir()+", "+left)
		}
		changed += given
	}
	// An elevated run of Windows gives the user back the folders, so what it makes below them, which they pass on, the user unelevated
	// can still use
	if fsx.Elevated() {
		for _, dir := range folders(cfg.Dir()) {
			if err := fsx.Give(dir); err != nil {
				problems = append(problems, "The folder "+dir+" was not given back to your user from this run as administrator: "+err.Error())
			}
		}
	}
	return changed, problems
}

// Works out the home as the settings are loaded and puts it in force on the folders, what of the variables is not taken said in the log.
// The walk that gives the folder to its owner leases the startup watchdog the context carries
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
		log.Info().Int("entries", changed).Str("mode", home.Octal(h.Mode)).Msg("The icebath folders were set to the configured mode and owner")
	}
}

// Puts the home in force on the folder of a profile made, imported or installed, and on the folders right below it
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
		// The profile's own folders are icebath's to make group-shared in a home a package manager keeps, the folder of the profiles is not
		if path != paths[0] {
			if err := shareMade(h, path); err != nil {
				log.Warn().Err(err).Str("folder", path).Msg("A profile folder could not be shared with the group of the managed install")
			}
		}
		if _, err := secure(h, path); err != nil {
			log.Warn().Err(err).Str("folder", path).Msg("A profile folder could not be set to the configured mode or owner")
		}
		if err := fsx.Give(path); err != nil {
			log.Warn().Err(err).Str("folder", path).Msg("A profile folder created by an administrator run was not given back to the user")
		}
	}
	if !operatorLinked(root, dir) && h.Owned() && os.Geteuid() == 0 {
		if _, left, err := give(dir, h.UID, h.GID, nil); err != nil || left != "" {
			log.Warn().Err(err).Str("left", left).Str("folder", dir).Msg("A profile folder's files could not all be given to its owner")
		}
	}
}
