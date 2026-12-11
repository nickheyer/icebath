package install

import (
	"bytes"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"

	"github.com/rs/zerolog/log"
	"go.yaml.in/yaml/v3"

	"github.com/nickheyer/icebath/v2/internal/profile/home"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
)

// Evidence names why this computer counts as used by the current OS user. It is for logs and doctor output.
type Evidence string

// Kinds of evidence that the current OS user has used icebath on this computer.
const (
	// UsedMarker is the machine marker an earlier probe or first run wrote.
	UsedMarker Evidence = "machine-marker"
	// UsedOnboarding is setup progress saved by first-run onboarding in some profile.
	UsedOnboarding Evidence = "onboarding"
	// UsedProfile is a profile someone created besides the default one.
	UsedProfile Evidence = "named-profile"
	// UsedProvider is a provider configured in some profile's settings.
	UsedProvider Evidence = "provider-config"
	// UsedKey is a key saved in some profile's .env file.
	UsedKey Evidence = "provider-key"
	// UsedLogin is a sign-in saved in some profile's account ledger.
	UsedLogin Evidence = "provider-login"
	// UsedUnreadable is a data folder that could not, or must not, be read; doubt counts as used.
	UsedUnreadable Evidence = "unreadable"
)

// Finding is one piece of evidence and the data folder or file it was found in.
type Finding struct {
	Evidence Evidence
	Where    string
}

// usedFile is the machine marker, kept beside the default data folders where no icebath setting can move it.
const usedFile = "icebath-used.json"

// usedMost is the largest file the probe reads; anything larger counts as unreadable.
const usedMost = 1 << 20

// serviceHome finds the data folder a service definition names: systemd Environment= lines and launchd environment dictionaries.
var serviceHome = regexp.MustCompile(home.Variable + `(?:=|</key>\s*<string>)"?([^"\s<]+)`)

// unitUser finds the account a systemd unit runs as.
var unitUser = regexp.MustCompile(`(?m)^\s*User=\s*(\S+)\s*$`)

// usedMarker returns the machine marker path, or empty when the user config folder is unknown.
func usedMarker() string {
	dir, err := os.UserConfigDir()
	if err != nil {
		return ""
	}
	return filepath.Join(dir, usedFile)
}

// Used reports whether the current OS user has already used icebath on this computer, and the first evidence found. It answers for the
// OS user rather than one profile: it looks at every data folder the machine names (the default folders and their suffixed variants,
// ICEBATH_HOME, and the folders this user's service definitions name) and at a marker no setting can move. It reads only small known
// files, never writes into a data folder, and treats doubt as used. First-run onboarding opens on its own only on a fresh install.
func Used() (Finding, bool) {
	marker := usedMarker()
	if marker != "" && fsx.IsFile(marker) {
		return Finding{Evidence: UsedMarker, Where: marker}, true
	}
	protected := protectedFolders()
	for _, root := range usedRoots(protected) {
		finding, found := rootEvidence(root, protected)
		if !found {
			continue
		}
		if finding.Evidence != UsedUnreadable {
			// This answer settles it: later probes read the marker alone.
			if err := MarkUsed(); err != nil {
				log.Warn().Err(err).Msg("Failed to record that this computer has a used icebath install")
			}
		}
		return finding, true
	}
	return Finding{}, false
}

// MarkUsed records that the current OS user has a used install, so later probes answer used at once.
func MarkUsed() error {
	marker := usedMarker()
	if marker == "" {
		return errors.New("the user config folder is unknown, so the used-install marker cannot be written")
	}
	if err := os.MkdirAll(filepath.Dir(marker), 0o700); err != nil {
		return err
	}
	return fsx.Write(marker, []byte("{}\n"), 0o600)
}

// protectedFolders lists folders macOS guards with a permission prompt; a data folder inside one is reported unreadable untouched.
func protectedFolders() []string {
	if runtime.GOOS != "darwin" {
		return nil
	}
	user, err := os.UserHomeDir()
	if err != nil {
		return nil
	}
	var out []string
	for _, name := range []string{"Desktop", "Documents", "Downloads", "Library/Mobile Documents"} {
		out = append(out, filepath.Join(user, name))
	}
	return out
}

// inside reports whether path is one of dirs or below one.
func inside(path string, dirs []string) bool {
	return slices.ContainsFunc(dirs, func(dir string) bool { return path == dir || fsx.Below(path, dir) })
}

// usedRoots returns each data folder the machine names once, existing directories only; one inside a protected folder is kept
// unresolved so rootEvidence reports it without touching it.
func usedRoots(protected []string) []string {
	var named []string
	if dir, err := os.UserConfigDir(); err == nil {
		named = append(named, filepath.Join(dir, home.Name))
		if matches, err := filepath.Glob(filepath.Join(dir, home.Name+"-*")); err == nil {
			named = append(named, matches...)
		}
		if suffix, problem := home.Suffix(os.Getenv(home.SuffixVariable)); problem == "" && suffix != "" {
			named = append(named, filepath.Join(dir, home.Name+suffix))
		}
	}
	if pinned := strings.TrimSpace(os.Getenv(home.Variable)); pinned != "" {
		named = append(named, pinned)
	}
	named = append(named, serviceHomes()...)
	var out []string
	for _, raw := range named {
		path, err := filepath.Abs(fsx.ExpandHome(raw))
		if err != nil {
			continue
		}
		// A pinned profile folder belongs to the data folder above it.
		if filepath.Base(filepath.Dir(path)) == "profiles" {
			path = filepath.Dir(filepath.Dir(path))
		}
		if !inside(path, protected) {
			resolved, err := filepath.EvalSymlinks(path)
			if err != nil || !fsx.IsDir(resolved) {
				continue
			}
			path = resolved
		}
		if !slices.Contains(out, path) {
			out = append(out, path)
		}
	}
	return out
}

// serviceHomes returns the data folders named by service definitions that run as this OS user: user systemd units and launchd agents,
// and machine-wide systemd units whose User= is this account.
func serviceHomes() []string {
	user, err := os.UserHomeDir()
	if err != nil {
		return nil
	}
	type place struct {
		pattern     string
		machineWide bool
	}
	places := []place{{pattern: filepath.Join(user, ".config", "systemd", "user", "*.service")},
		{pattern: filepath.Join(user, "Library", "LaunchAgents", "*.plist")}}
	if runtime.GOOS == "linux" {
		places = append(places, place{pattern: "/etc/systemd/system/*.service", machineWide: true})
	}
	var out []string
	for _, one := range places {
		definitions, err := filepath.Glob(one.pattern)
		if err != nil {
			continue
		}
		for _, definition := range definitions {
			data, err := readSmall(definition)
			if err != nil || !bytes.Contains(data, []byte(home.Variable)) {
				continue
			}
			if one.machineWide && !runsAsMe(string(data)) {
				continue
			}
			for _, match := range serviceHome.FindAllSubmatch(data, -1) {
				out = append(out, string(match[1]))
			}
		}
	}
	return out
}

// rootEvidence returns the first evidence of use in the data folder root.
func rootEvidence(root string, protected []string) (Finding, bool) {
	if inside(root, protected) {
		return Finding{Evidence: UsedUnreadable, Where: root}, true
	}
	entries, err := os.ReadDir(filepath.Join(root, "profiles"))
	if errors.Is(err, fs.ErrNotExist) {
		return Finding{}, false
	}
	if err != nil {
		return Finding{Evidence: UsedUnreadable, Where: root}, true
	}
	var folders []string
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		folders = append(folders, filepath.Join(root, "profiles", entry.Name()))
		if entry.Name() != "default" && shapedProfile.MatchString(entry.Name()) {
			return Finding{Evidence: UsedProfile, Where: folders[len(folders)-1]}, true
		}
	}
	checks := []struct {
		evidence Evidence
		check    func(folder string) (bool, error)
	}{{UsedOnboarding, onboarded}, {UsedProvider, providerSet}, {UsedKey, keySaved}, {UsedLogin, signedIn}}
	for _, check := range checks {
		for _, folder := range folders {
			found, err := check.check(folder)
			if err != nil {
				return Finding{Evidence: UsedUnreadable, Where: folder}, true
			}
			if found {
				return Finding{Evidence: check.evidence, Where: folder}, true
			}
		}
	}
	return Finding{}, false
}

// shapedProfile matches profile folder names.
var shapedProfile = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,63}$`)

// setupFile is the first-run progress file of internal/setup (setup.File), which this package cannot import without a cycle.
const setupFile = "setup.json"

// onboarded reports whether first-run onboarding saved progress in the profile folder.
func onboarded(folder string) (bool, error) {
	_, err := os.Stat(filepath.Join(folder, setupFile))
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	return err == nil, err
}

// providerSet reports whether the profile settings configure a provider.
func providerSet(folder string) (bool, error) {
	data, err := readSmall(filepath.Join(folder, "config.yaml"))
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	var settings struct {
		Providers map[string]yaml.Node `yaml:"providers"`
	}
	if err := yaml.Unmarshal(bytes.TrimPrefix(data, []byte("\xef\xbb\xbf")), &settings); err != nil {
		return false, err
	}
	return len(settings.Providers) > 0, nil
}

// keySaved reports whether the profile .env file assigns a non-empty value.
func keySaved(folder string) (bool, error) {
	data, err := readSmall(filepath.Join(folder, ".env"))
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	for line := range strings.Lines(string(bytes.TrimPrefix(data, []byte("\xef\xbb\xbf")))) {
		line = strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(line), "export "))
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if _, value, ok := strings.Cut(line, "="); ok && strings.Trim(strings.TrimSpace(value), `"'`) != "" {
			return true, nil
		}
	}
	return false, nil
}

// signedIn reports whether the profile account ledger holds a sign-in.
func signedIn(folder string) (bool, error) {
	data, err := readSmall(filepath.Join(folder, "accounts.json"))
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	var ledger struct {
		Accounts map[string]json.RawMessage `json:"accounts"`
	}
	if err := json.Unmarshal(bytes.TrimPrefix(data, []byte("\xef\xbb\xbf")), &ledger); err != nil {
		return false, err
	}
	return len(ledger.Accounts) > 0, nil
}

// readSmall reads a file of at most usedMost bytes; a larger file is an error, so doubt counts as used.
func readSmall(path string) ([]byte, error) {
	info, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	if info.Size() > usedMost {
		return nil, errors.New(path + " is larger than 1 MiB")
	}
	return os.ReadFile(path)
}
