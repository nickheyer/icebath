package profile

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
)

// awayFolder holds one marker per profile that a plugin runs somewhere other than this host. It lives under the data folder and never
// inside a profile, so the backend that runs the profile elsewhere cannot remove its own marker.
const awayFolder = config.AwayFolder

// awaySuffix ends every marker file name; any other name in the folder (such as a staged dot-file) is not a marker.
const awaySuffix = ".json"

// awayRecord is the content of a marker file. The file's presence is the marker; the content only names the owner in messages.
type awayRecord struct {
	Plugin string `json:"plugin"`
	Since  string `json:"since"`
}

// Away explains why this host does not run a profile: a plugin runs the profile's whole backend somewhere else, such as a sandbox,
// and writes its folder there. While a profile is away, nothing on this host runs it, loads its keys, or starts commands its files name.
type Away struct {
	Profile string
	// Marker file path.
	Path string
	// Plugin that owns the marker, or empty when the marker could not be read.
	Plugin string
	// When the plugin first marked the profile, in RFC 3339 form, or empty.
	Since string
	// Error reading the marker folder; it refuses every profile until the folder can be read.
	Folder string
}

// Error returns the refusal sentence for running the profile on this host.
func (a *Away) Error() string {
	switch {
	case a.Folder != "":
		return fmt.Sprintf("icebath cannot read %s (%s), so it cannot tell whether a plugin runs the profile %s elsewhere. It does not "+
			"run the profile on this host until it can read that folder.", filepath.Dir(a.Path), a.Folder, a.Profile)
	case a.Plugin == "":
		return fmt.Sprintf("The profile %s runs elsewhere: a plugin runs it and its marker %s could not be read, so icebath does not run "+
			"it on this host. Turn this off in the plugin, or delete the marker, to run it here.", a.Profile, a.Path)
	}
	return fmt.Sprintf("The profile %s runs elsewhere: the %s plugin runs it, so icebath does not run it on this host. Turn this off "+
		"in the %s plugin to run it here. If that plugin is no longer installed, deleting %s lets icebath run the profile here again; "+
		"do not delete it while the plugin still runs the profile.", a.Profile, a.Plugin, a.Plugin, a.Path)
}

// Keys returns the line shown where a profile's keys are listed: keys in an away profile's .env are not read on this host.
func (a *Away) Keys() string {
	if a.Folder != "" {
		return "icebath cannot read " + filepath.Dir(a.Path) + ", so it reads no profile's .env keys on this host and they show as not set."
	}
	owner := "a plugin runs it"
	if a.Plugin != "" {
		owner = "the " + a.Plugin + " plugin runs it"
	}
	return "The profile " + a.Profile + " runs elsewhere (" + owner + "), so icebath does not read its .env keys on this host and they " +
		"show as not set."
}

// awayDir returns the marker folder under the data folder dir.
func awayDir(dir string) string {
	return filepath.Join(dir, awayFolder)
}

// awayListing is one read of the marker folder: the profiles it marks, or the error that refuses every profile.
type awayListing struct {
	names []string
	err   error
}

// listAway reads the marker folder. A missing folder marks nothing. A process denied the folder is the backend a plugin runs elsewhere
// (the plugin keeps the folder from it), so it refuses nothing and keeps running its own profile.
func listAway(folder string) awayListing {
	entries, err := os.ReadDir(folder)
	switch {
	case errors.Is(err, fs.ErrNotExist), errors.Is(err, fs.ErrPermission):
		return awayListing{}
	case err != nil:
		return awayListing{err: err}
	}
	var names []string
	for _, entry := range entries {
		name, ok := strings.CutSuffix(entry.Name(), awaySuffix)
		if ok && Shaped(name) {
			names = append(names, name)
		}
	}
	return awayListing{names: names}
}

// readAway reads the marker for name in folder; an unreadable marker still marks the profile, with no plugin named.
func readAway(folder, name string) *Away {
	path := filepath.Join(folder, name+awaySuffix)
	away := &Away{Profile: name, Path: path}
	record, err := fsx.ReadJSON[awayRecord](path)
	if err == nil {
		away.Plugin, away.Since = strings.TrimSpace(record.Plugin), strings.TrimSpace(record.Since)
	}
	return away
}

// in returns what listing says about name: the folder error, its marker, or nil.
func (l awayListing) in(folder, name string) *Away {
	if l.err != nil {
		return &Away{Profile: name, Path: filepath.Join(folder, name+awaySuffix), Folder: l.err.Error()}
	}
	if slices.Contains(l.names, name) {
		return readAway(folder, name)
	}
	return nil
}

// AwayFrom returns why this host must not run the profile name of the data folder dir, or nil when it may.
func AwayFrom(dir, name string) *Away {
	if !Shaped(name) {
		return nil
	}
	folder := awayDir(dir)
	return listAway(folder).in(folder, name)
}

// AwayAt returns why this host must not run the profile whose folder is home, or nil when it may. The path is read as written and
// resolved, so a link, a relative path or another letter case reaches the profile's marker, and a marker of any other profile of the
// same data folder whose folder is the same directory covers it too: a marked name that is a link marks the directory it leads to.
func AwayAt(home string) *Away {
	home = fsx.ExpandHome(home)
	spellings := []string{filepath.Clean(home)}
	if resolved, err := filepath.EvalSymlinks(home); err == nil {
		spellings = append(spellings, resolved)
	} else if abs, err := filepath.Abs(home); err == nil {
		spellings = append(spellings, abs)
	}
	type reading struct{ name, root string }
	var readings []reading
	for _, path := range spellings {
		name := strings.ToLower(filepath.Base(path))
		if filepath.Base(filepath.Dir(path)) != "profiles" || !Shaped(name) {
			continue
		}
		one := reading{name: name, root: filepath.Dir(filepath.Dir(path))}
		if !slices.Contains(readings, one) {
			readings = append(readings, one)
		}
	}
	listings := map[string]awayListing{}
	var roots []string
	for _, one := range readings {
		listing, seen := listings[one.root]
		if !seen {
			listing = listAway(awayDir(one.root))
			listings[one.root] = listing
			roots = append(roots, one.root)
		}
		if away := listing.in(awayDir(one.root), one.name); away != nil {
			return away
		}
	}
	target, err := os.Stat(home)
	if err != nil {
		return nil
	}
	for _, root := range roots {
		for _, name := range listings[root].names {
			other, err := os.Stat(filepath.Join(root, "profiles", name))
			if err == nil && os.SameFile(target, other) {
				return readAway(awayDir(root), name)
			}
		}
	}
	return nil
}

// RunsElsewhere returns the refusal sentence when a plugin runs cfg's profile elsewhere, or empty when it runs on this host. Features
// that start the profile's work (an agent, a browser, a command its files name) ask it first.
func RunsElsewhere(cfg *config.Config) string {
	if away := AwayAt(cfg.ProfileDir(cfg.Profile())); away != nil {
		return away.Error()
	}
	return ""
}

// Here returns names without the profiles a plugin runs elsewhere. Each is asked by its folder, so a second name linked to an away
// profile is left out with it, and an unreadable marker folder leaves none.
func (p *Profiles) Here(names []string) []string {
	return slices.DeleteFunc(slices.Clone(names), func(name string) bool { return p.Away(name) != nil })
}

// Away returns why this host does not run the profile name, or nil when it runs here.
func (p *Profiles) Away(name string) *Away {
	return AwayAt(p.Dir(name))
}

// awayStamp formats marker times in UTC to the second.
const awayStamp = "2006-01-02T15:04:05Z"

// MarkAway records that plugin runs the profile name elsewhere, so this host stops running it. It keeps the first time when plugin
// already marked the profile, and refuses when another plugin did, including when both found no marker and the other's landed first.
// Running services drop the profile when they next ask; stop the server before marking the profile it started on.
func (p *Profiles) MarkAway(name, plugin string) (Away, error) {
	canon, plugin, err := awayNames(name, plugin)
	if err != nil {
		return Away{}, err
	}
	// The profile need not exist yet: a plugin may mark a name before the profile it runs elsewhere appears here.
	folder := awayDir(p.config.Dir())
	path := filepath.Join(folder, canon+awaySuffix)
	now := time.Now().UTC().Format(awayStamp)
	if err := os.MkdirAll(folder, 0o755); err != nil {
		return Away{}, fmt.Errorf("could not create %s: %w", folder, err)
	}
	// Services running as another local user must be able to list the folder: a permission error reads as being the backend
	// elsewhere, which refuses nothing.
	if err := os.Chmod(folder, 0o755); err != nil {
		return Away{}, fmt.Errorf("could not open %s to other local users: %w", folder, err)
	}
	current := listAway(folder).in(folder, canon)
	if current == nil {
		published, err := publishAway(path, awayRecord{Plugin: plugin, Since: now})
		if err != nil {
			return Away{}, err
		}
		if published {
			return Away{Profile: canon, Path: path, Plugin: plugin, Since: now}, nil
		}
		current = readAway(folder, canon)
	}
	if current.Plugin != "" && current.Plugin != plugin {
		return Away{}, &ValueError{fmt.Sprintf("The profile %s already runs elsewhere under the %s plugin.", canon, current.Plugin)}
	}
	since := now
	if current.Plugin == plugin && current.Since != "" {
		since = current.Since
	}
	data, err := json.Marshal(awayRecord{Plugin: plugin, Since: since})
	if err == nil {
		err = fsx.Write(path, data, 0o644)
	}
	if err != nil {
		return Away{}, fmt.Errorf("could not write %s: %w", path, err)
	}
	return Away{Profile: canon, Path: path, Plugin: plugin, Since: since}, nil
}

// ClearAway removes plugin's marker for the profile name and reports whether one was removed. It refuses a marker another plugin owns.
// Clear it only once the backend elsewhere has stopped. The profile need not exist, so a deleted profile's marker can be removed.
func (p *Profiles) ClearAway(name, plugin string) (bool, error) {
	canon, plugin, err := awayNames(name, plugin)
	if err != nil {
		return false, err
	}
	folder := awayDir(p.config.Dir())
	path := filepath.Join(folder, canon+awaySuffix)
	if _, err := os.Lstat(path); errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if current := readAway(folder, canon); current.Plugin != "" && current.Plugin != plugin {
		return false, &ValueError{fmt.Sprintf("The profile %s runs elsewhere under the %s plugin, not %s.", canon, current.Plugin, plugin)}
	}
	switch err := os.Remove(path); {
	case errors.Is(err, fs.ErrNotExist):
		return false, nil
	case err != nil:
		return false, fmt.Errorf("could not remove %s: %w", path, err)
	}
	return true, nil
}

// awayNames validates the profile and plugin names of a marker change.
func awayNames(name, plugin string) (string, string, error) {
	plugin = strings.TrimSpace(plugin)
	if plugin == "" {
		return "", "", &ValueError{"Name the plugin that runs the profile elsewhere."}
	}
	canon, err := Canon(name)
	if err != nil {
		return "", "", err
	}
	return canon, plugin, nil
}

// publishAway writes record to path only where no marker is yet, reporting false when one is. The record is written whole under a
// dot-prefixed name that readers skip and hard-linked into place, because a link never replaces an existing file where a rename would.
// A filesystem without hard links gets a rename, which cannot tell two first writers apart.
func publishAway(path string, record awayRecord) (bool, error) {
	data, err := json.Marshal(record)
	if err != nil {
		return false, err
	}
	suffix := make([]byte, 4)
	rand.Read(suffix)
	staged := filepath.Join(filepath.Dir(path), fmt.Sprintf(".%s.%d.%s.new", filepath.Base(path), os.Getpid(), hex.EncodeToString(suffix)))
	defer os.Remove(staged)
	if err := fsx.Write(staged, data, 0o644); err != nil {
		return false, fmt.Errorf("could not write %s: %w", staged, err)
	}
	switch err := os.Link(staged, path); {
	case err == nil:
		return true, nil
	case errors.Is(err, fs.ErrExist):
		return false, nil
	}
	if err := fsx.Write(path, data, 0o644); err != nil {
		return false, fmt.Errorf("could not write %s: %w", path, err)
	}
	return true, nil
}
