package tools

import (
	"bytes"
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog/log"
	"github.com/spf13/cast"
	"modernc.org/sqlite"

	"github.com/nickheyer/icebath/v2/internal/browser"
	browserconfig "github.com/nickheyer/icebath/v2/internal/browser/config"
	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/packages"
	"github.com/nickheyer/icebath/v2/internal/terminal"
	"github.com/nickheyer/icebath/v2/internal/tools"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/proc"
	"github.com/nickheyer/icebath/v2/pkg/sqlitex"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/term"
)

// product defines installation and profile directory locations for a Chromium browser.
type product struct {
	key         string
	macApp      string
	macSupport  []string
	winBins     []string
	winInstall  [][]string
	winProfile  []string
	linuxBins   []string
	linuxPaths  []string
	linuxConfig string
	linuxExec   []string
}

var products = []product{
	{key: "chrome", macApp: "/Applications/Google Chrome.app/Contents/MacOS/Google Chrome", macSupport: []string{"Google", "Chrome"},
		winBins: []string{"chrome.exe", "chrome"}, winInstall: [][]string{{"Google", "Chrome", "Application", "chrome.exe"}},
		winProfile: []string{"Google", "Chrome", "User Data"}, linuxBins: []string{"google-chrome", "google-chrome-stable"},
		linuxPaths: []string{"/opt/google/chrome/chrome", "/usr/bin/google-chrome", "/usr/bin/google-chrome-stable"}, linuxConfig: "google-chrome"},
	{key: "chromium", macApp: "/Applications/Chromium.app/Contents/MacOS/Chromium", macSupport: []string{"Chromium"},
		winBins: []string{"chromium.exe", "chromium"}, winInstall: [][]string{{"Chromium", "Application", "chrome.exe"}, {"Chromium", "Application", "chromium.exe"}},
		winProfile: []string{"Chromium", "User Data"}, linuxBins: []string{"chromium-browser", "chromium"},
		linuxPaths: []string{"/usr/bin/chromium-browser", "/usr/bin/chromium"}, linuxConfig: "chromium"},
	{key: "brave", macApp: "/Applications/Brave Browser.app/Contents/MacOS/Brave Browser", macSupport: []string{"BraveSoftware", "Brave-Browser"},
		winBins: []string{"brave.exe", "brave"}, winInstall: [][]string{{"BraveSoftware", "Brave-Browser", "Application", "brave.exe"}},
		winProfile: []string{"BraveSoftware", "Brave-Browser", "User Data"}, linuxBins: []string{"brave-browser", "brave-browser-stable", "brave"},
		linuxPaths: []string{"/usr/bin/brave-browser", "/usr/bin/brave-browser-stable", "/usr/bin/brave", "/snap/bin/brave",
			"/opt/brave.com/brave/brave-browser", "/opt/brave.com/brave/brave", "/opt/brave-bin/brave"},
		linuxConfig: "BraveSoftware/Brave-Browser"},
	{key: "brave-origin", macApp: "/Applications/Brave Origin.app/Contents/MacOS/Brave Origin", macSupport: []string{"BraveSoftware", "Brave-Origin"},
		winBins: []string{"brave-origin.exe", "brave-origin"}, winInstall: [][]string{{"BraveSoftware", "Brave-Origin", "Application", "brave.exe"},
			{"BraveSoftware", "Brave-Origin", "Application", "brave-origin.exe"}},
		winProfile: []string{"BraveSoftware", "Brave-Origin", "User Data"}, linuxBins: []string{"brave-origin", "brave-origin-nightly"},
		linuxPaths:  []string{"/usr/bin/brave-origin", "/opt/brave.com/brave-origin/brave-origin", "/opt/brave.com/brave-origin-nightly/brave-origin"},
		linuxConfig: "BraveSoftware/Brave-Origin", linuxExec: []string{"brave-origin"}},
	{key: "edge", macApp: "/Applications/Microsoft Edge.app/Contents/MacOS/Microsoft Edge", macSupport: []string{"Microsoft Edge"},
		winBins: []string{"msedge.exe", "msedge"}, winInstall: [][]string{{"Microsoft", "Edge", "Application", "msedge.exe"}},
		winProfile: []string{"Microsoft", "Edge", "User Data"}, linuxBins: []string{"microsoft-edge", "microsoft-edge-stable", "msedge"},
		linuxPaths: []string{"/usr/bin/microsoft-edge", "/usr/bin/microsoft-edge-stable", "/opt/microsoft/msedge/microsoft-edge",
			"/opt/microsoft/msedge/msedge"},
		linuxConfig: "microsoft-edge", linuxExec: []string{"microsoft-edge", "microsoft-edge-stable"}},
}

// Browsers returns supported browser product keys for --close-profile.
func Browsers() []string {
	out := make([]string, len(products))
	for i, p := range products {
		out[i] = p.key
	}
	return out
}

func productOf(key string) *product {
	for i := range products {
		if products[i].key == key {
			return &products[i]
		}
	}
	return nil
}

type defaultEntry struct{ fragment, browser string }

var (
	windowsProgIDs = []defaultEntry{{"chromehtml", "chrome"}, {"msedgehtm", "edge"}, {"braveohtml", "brave-origin"}, {"bravehtml", "brave"},
		{"chromiumhtm", "chromium"}}
	windowsChannels = []string{"chromebhtml", "chromedhtml", "chromesshtml", "chromecanaryhtml", "msedgebhtml", "msedgedhtml", "msedgechtml",
		"bravebetahtml", "bravenightlyhtml", "braveobhtml", "braveodhtml", "braveoshtm"}
	linuxDesktops = []defaultEntry{{"google-chrome", "chrome"}, {"com.google.chrome", "chrome"}, {"chromium", "chromium"},
		{"brave-origin", "brave-origin"}, {"brave", "brave"}, {"microsoft-edge", "edge"}, {"com.microsoft.edge", "edge"}, {"msedge", "edge"}}
	linuxChannels = []string{"google-chrome-beta", "google-chrome-unstable", "google-chrome-canary", "com.google.chrome.beta",
		"com.google.chrome.dev", "com.google.chrome.canary", "microsoft-edge-beta", "microsoft-edge-dev", "microsoft-edge-canary",
		"brave-browser-beta", "brave-browser-nightly", "brave-browser-dev", "brave-origin-beta", "brave-origin-nightly", "brave-origin-dev"}
	darwinBundles = []defaultEntry{{"com.google.chrome", "chrome"}, {"com.microsoft.edgemac", "edge"}, {"com.brave.browser", "brave"},
		{"com.brave.browser.origin", "brave-origin"}, {"org.chromium.chromium", "chromium"}}
	darwinChannels = []string{"com.google.chrome.beta", "com.google.chrome.dev", "com.google.chrome.canary", "com.microsoft.edgemac.beta",
		"com.microsoft.edgemac.dev", "com.microsoft.edgemac.canary", "com.brave.browser.beta", "com.brave.browser.nightly",
		"com.brave.browser.origin.beta", "com.brave.browser.origin.dev", "com.brave.browser.origin.nightly"}
)

// flatpakID returns the Flatpak application ID browser installs under, or "" when browser has no Flatpak build.
func flatpakID(browser string) string {
	switch browser {
	case "chrome":
		return "com.google.Chrome"
	case "chromium":
		return "org.chromium.Chromium"
	case "brave":
		return "com.brave.Browser"
	case "edge":
		return "com.microsoft.Edge"
	}
	return ""
}

// snapProfile returns where browser keeps its user data as a Snap, as path segments below the home folder, or nil when browser has no
// Snap build.
func snapProfile(browser string) []string {
	switch browser {
	case "chromium":
		return []string{"snap", "chromium", "common", "chromium"}
	case "brave":
		return []string{"snap", "brave", "current", ".config", "BraveSoftware", "Brave-Browser"}
	}
	return nil
}

// preRelease marks a recognized pre-release Chromium channel as unsupported.
const preRelease = "__unsupported_channel__"

// realDataDir returns the default user data directory for browser, or "" if unknown.
func realDataDir(browser string) string {
	b := productOf(browser)
	if b == nil {
		return ""
	}
	h := fsx.ExpandHome("~")
	switch runtime.GOOS {
	case "darwin":
		return filepath.Join(append([]string{h, "Library", "Application Support"}, b.macSupport...)...)
	case "windows":
		local := cmp.Or(os.Getenv("LOCALAPPDATA"), filepath.Join(h, "AppData", "Local"))
		return filepath.Join(append([]string{local}, b.winProfile...)...)
	}
	configDir := cmp.Or(os.Getenv("XDG_CONFIG_HOME"), filepath.Join(h, ".config"))
	parts := strings.Split(b.linuxConfig, "/")
	candidates := []string{filepath.Join(append([]string{configDir}, parts...)...)}
	if snap := snapProfile(browser); snap != nil {
		candidates = append(candidates, filepath.Join(append([]string{h}, snap...)...))
	}
	if id := flatpakID(browser); id != "" {
		candidates = append(candidates, filepath.Join(append([]string{h, ".var", "app", id, "config"}, parts...)...))
	}
	for _, c := range candidates {
		if fsx.IsDir(c) {
			return c
		}
	}
	return candidates[0]
}

func firstFile(paths []string) string {
	for _, p := range paths {
		if p != "" && fsx.IsFile(p) {
			return p
		}
	}
	return ""
}

func envOr(name, def string) string {
	if v, ok := os.LookupEnv(name); ok {
		return v
	}
	return def
}

// realExecutable returns the first installed binary path for browser, or "".
func realExecutable(browser, path string) string {
	b := productOf(browser)
	if b == nil {
		return ""
	}
	switch runtime.GOOS {
	case "darwin":
		return firstFile([]string{b.macApp})
	case "windows":
		var candidates []string
		for _, base := range []string{envOr("PROGRAMFILES", `C:\Program Files`), envOr("PROGRAMFILES(X86)", `C:\Program Files (x86)`),
			envOr("LOCALAPPDATA", filepath.Join(fsx.ExpandHome("~"), "AppData", "Local"))} {
			for _, parts := range b.winInstall {
				candidates = append(candidates, filepath.Join(append([]string{base}, parts...)...))
			}
		}
		return firstFile(candidates)
	}
	names := b.linuxExec
	if len(names) == 0 {
		names = b.linuxBins
	}
	for _, name := range names {
		if found := packages.Which(name, path); found != "" {
			return found
		}
	}
	return firstFile(b.linuxPaths)
}

// classifyDefault maps a browser identifier to a product key, rejecting pre-release channels.
func classifyDefault(value string, channels []string, table []defaultEntry, match func(value, fragment string) bool) string {
	for _, channel := range channels {
		if match(value, channel) {
			return preRelease
		}
	}
	for _, entry := range table {
		if match(value, entry.fragment) {
			return entry.browser
		}
	}
	return ""
}

// desktopSession lists desktop environment variables needed by browser-detection commands.
var desktopSession = []string{"DISPLAY", "WAYLAND_DISPLAY", "XAUTHORITY", "DBUS_SESSION_BUS_ADDRESS", "XDG_RUNTIME_DIR", "XDG_CONFIG_HOME",
	"XDG_CONFIG_DIRS", "XDG_DATA_HOME", "XDG_DATA_DIRS", "XDG_CURRENT_DESKTOP", "XDG_SESSION_DESKTOP", "DESKTOP_SESSION", "KDE_FULL_SESSION",
	"KDE_SESSION_VERSION", "GNOME_DESKTOP_SESSION_ID"}

// output runs a short desktop-settings command with a five-second timeout.
func output(argv ...string) (string, bool) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	cmd := proc.Helper(ctx, desktopSession, argv...)
	var stdout bytes.Buffer
	cmd.Stdout = &stdout
	err := cmd.Run()
	if ctx.Err() != nil {
		return "", false
	}
	var exit *exec.ExitError
	if err != nil && !errors.As(err, &exit) {
		return "", false
	}
	return strings.ToValidUTF8(stdout.String(), "\uFFFD"), true
}

// Patterns over a lowered LaunchServices handler entry: the HTTPS scheme, the preferred versions to drop, and each role's bundle ID.
var (
	lsHTTPS     = lazyRegexp(`lshandlerurlscheme\s*=\s*"?https"?\s*;`)
	lsPreferred = lazyRegexp(`lshandlerpreferredversions\s*=\s*\{[^}]*\}\s*;`)
	lsRole      = lazyRegexp(`lshandlerrole(?:all|viewer)\s*=\s*"?([a-z0-9.\-]+)"?\s*;`)
)

// httpsHandler extracts the LaunchServices bundle ID registered for HTTPS.
func httpsHandler(dump string) string {
	var entries []string
	depth := 0
	var buf []rune
	for _, ch := range dump {
		switch ch {
		case '{':
			depth++
		case '}':
			depth--
		}
		switch {
		case ch == '{' && depth == 1:
			buf = buf[:0]
		case ch == '}' && depth == 0:
			entries = append(entries, string(buf))
		case depth >= 1:
			buf = append(buf, ch)
		}
	}
	scheme, preferred, roles := lsHTTPS(), lsPreferred(), lsRole()
	for _, entry := range entries {
		low := strings.ToLower(entry)
		if !scheme.MatchString(low) {
			continue
		}
		low = preferred.ReplaceAllString(low, "")
		for _, role := range roles.FindAllStringSubmatch(low, -1) {
			if role[1] != "-" {
				return role[1]
			}
		}
		return ""
	}
	return ""
}

// defaultChromium returns the default Chromium product key, preRelease for pre-release channels, or "" otherwise.
func defaultChromium() string {
	switch runtime.GOOS {
	case "windows":
		progID := cmp.Or(shellProgID("https"), registryProgID())
		if progID == "" {
			return ""
		}
		return classifyDefault(strings.ToLower(progID), windowsChannels, windowsProgIDs, strings.HasPrefix)
	case "darwin":
		out, ok := output("defaults", "read", "com.apple.LaunchServices/com.apple.launchservices.secure", "LSHandlers")
		if !ok {
			return ""
		}
		bundle := httpsHandler(out)
		if bundle == "" {
			return ""
		}
		return classifyDefault(strings.ToLower(bundle), darwinChannels, darwinBundles, func(v, f string) bool { return v == f })
	}
	out, _ := output("xdg-settings", "get", "default-web-browser")
	return classifyDefault(strings.ToLower(strings.TrimSpace(out)), linuxChannels, linuxDesktops, strings.Contains)
}

var (
	snapshotIgnores = []string{"*Cache*", "Extensions", "Extension*", "Local Extension Settings", "Service Worker", "IndexedDB", "Crash Reports",
		"Crashpad", "BrowserMetrics*", "Snapshots", "OptimizationGuide*", "optimization_guide_model_store", "Safe Browsing", "SafetyTips",
		"OnDeviceHeadSuggestModel", "segmentation_platform", "Sync Data", "Shared Dictionary", "History*", "Favicons*", "Singleton*",
		"RunningChromeVersion", "SingletonSocket", "*.tmp", "*-journal", "*-wal", "*-shm", "BrowserMetrics-spare.pma"}
	authFiles = []string{"Cookies", "Network/Cookies", "Login Data", "Login Data For Account", "Web Data", "Preferences"}
	authDBs   = []string{"Cookies", "Login Data", "Login Data For Account", "Web Data"}
	// realFlags disables hang monitors, popups, and macOS keychain user-data-dir checks on copied profiles.
	realFlags = []string{"--disable-hang-monitor", "--disable-popup-blocking", "--disable-prompt-on-repost",
		"--disable-features=KeychainKeyProviderUserDataDirProtection"}
)

const (
	authLocked = "SQLite backup made no progress within five seconds because a running browser has a write lock on it"
	doneMarker = ".icebath-snapshot-complete"
	// lockedPrefix prefixes errors resolved by closing the running browser.
	lockedPrefix = "[profile-locked] "
	realPrefix   = "Profile is on in /browser, but "
	// Backup timeouts for session cookie and optional auth databases.
	sessionBackup  = 5 * time.Second
	optionalBackup = 500 * time.Millisecond
	// Maximum wait for concurrent real-profile browser preparation.
	realLockWait = 30 * time.Second
)

// realProfileKey returns the launcher key for the real-profile browser.
func realProfileKey(cfg *config.Config) string { return "icebath-real-profile@" + cfg.Profile() }

// copyDir returns the profile snapshot directory for browser.
func copyDir(cfg *config.Config, browser string) string {
	return filepath.Join(profileDir(cfg), "browser-profile", browser)
}

// fallbackNote explains that real-profile access failed and a fresh browser is used instead.
func fallbackNote(failure string) string {
	return failure + " Using a fresh browser without the user's logins for this session instead. Tell the user if the task needs their accounts."
}

// localState stores parsed profile metadata from Chromium's Local State file.
type localState struct {
	// File version key from fsx.Settled.
	version string
	// Last-used profile folder name, or "" if missing.
	last string
	// Display names keyed by profile folder.
	names map[string]string
}

// localStates caches parsed Local State files by path. The map is made by the first write.
var localStates struct {
	mu   sync.Mutex
	read map[string]localState
}

// localStatesKept caps the number of cached Local State entries.
const localStatesKept = 16

// readLocalState reads and caches Local State metadata when the file version has settled.
func readLocalState(src string) localState {
	path := filepath.Join(src, "Local State")
	version, settled := fsx.Settled(path)
	if version == "" {
		return localState{}
	}
	localStates.mu.Lock()
	kept, ok := localStates.read[path]
	localStates.mu.Unlock()
	if ok && settled && kept.version == version {
		return kept
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return localState{}
	}
	raw = bytes.TrimPrefix(raw, []byte("\xef\xbb\xbf"))
	state := localState{version: version, names: map[string]string{}}
	var used struct {
		Profile struct {
			LastUsed any `json:"last_used"`
		} `json:"profile"`
	}
	if json.Unmarshal(raw, &used) == nil {
		state.last, _ = used.Profile.LastUsed.(string)
	}
	var listed struct {
		Profile struct {
			Cache map[string]struct {
				Name string `json:"name"`
			} `json:"info_cache"`
		} `json:"profile"`
	}
	json.Unmarshal(raw, &listed)
	for folder, entry := range listed.Profile.Cache {
		state.names[folder] = entry.Name
	}
	if !settled {
		return state
	}
	localStates.mu.Lock()
	if _, known := localStates.read[path]; !known && len(localStates.read) >= localStatesKept {
		clear(localStates.read)
	}
	if localStates.read == nil {
		localStates.read = map[string]localState{}
	}
	localStates.read[path] = state
	localStates.mu.Unlock()
	return state
}

// lastUsed returns the browser's last-used profile folder, defaulting to "Default".
func lastUsed(src string) string {
	return lastIn(src, readLocalState(src))
}

// lastIn returns the last-used profile folder from state if present on disk, otherwise "Default".
func lastIn(src string, state localState) string {
	last := cmp.Or(state.last, "Default")
	if profileFolder(last) && fsx.IsDir(filepath.Join(src, last)) {
		return last
	}
	return "Default"
}

// profileFolder reports whether name is a single subdirectory directly inside a user data directory.
func profileFolder(name string) bool {
	return name != "." && filepath.IsLocal(name) && !strings.ContainsAny(name, `/\`)
}

// secure restricts permissions on a snapshot directory (and optionally its contents) to the owner.
func secure(path string, contents bool) {
	if runtime.GOOS == "windows" {
		return
	}
	if !contents {
		os.Chmod(path, 0o700)
		return
	}
	filepath.WalkDir(path, func(entry string, d fs.DirEntry, err error) error {
		if err != nil || entry == path || d.Type()&fs.ModeSymlink != 0 {
			return nil
		}
		if d.IsDir() {
			os.Chmod(entry, 0o700)
		} else {
			os.Chmod(entry, 0o600)
		}
		return nil
	})
}

type backupStalled struct{ msg string }

func (e *backupStalled) Error() string { return e.msg }

type backuper interface {
	NewBackup(string) (*sqlite.Backup, error)
}

// backupDB performs an online SQLite backup of src to dst within deadline.
func backupDB(src, dst string, deadline time.Duration) error {
	srcURI, err := sqlitex.URI(src, "mode=ro&_pragma=busy_timeout(0)")
	if err != nil {
		return err
	}
	dstURI, err := sqlitex.URI(dst, "_pragma=busy_timeout(0)")
	if err != nil {
		return err
	}
	db, err := sql.Open("sqlite", srcURI)
	if err != nil {
		return err
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	conn, err := db.Conn(context.Background())
	if err != nil {
		return err
	}
	defer conn.Close()
	return conn.Raw(func(driverConn any) error {
		raw, ok := driverConn.(backuper)
		if !ok {
			return errors.New("SQLite driver does not support online backups")
		}
		b, err := raw.NewBackup(dstURI)
		if err != nil {
			return err
		}
		at := time.Now().Add(deadline)
		last, seen := 0, false
		for {
			more, err := b.Step(256)
			remaining, total := b.Remaining(), b.PageCount()
			before := total
			if seen {
				before = last
			}
			last, seen = remaining, true
			var code *sqlite.Error
			busy := errors.As(err, &code) && (code.Code()&0xff == 5 || code.Code()&0xff == 6)
			if err != nil && !busy {
				b.Finish()
				return err
			}
			if !more && err == nil {
				return b.Finish()
			}
			if !time.Now().Before(at) {
				b.Finish()
				if remaining < before {
					return &backupStalled{fmt.Sprintf("SQLite backup exceeded %gs while still making progress", deadline.Seconds())}
				}
				return &backupStalled{authLocked}
			}
			if busy {
				time.Sleep(100 * time.Millisecond)
			}
		}
	})
}

// copyAuth copies an auth file to dst using online SQLite backup for databases.
func copyAuth(src, dst string, deadline time.Duration) string {
	if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
		return err.Error()
	}
	var err error
	if slices.Contains(authDBs, filepath.Base(src)) {
		err = backupDB(src, dst, deadline)
	} else {
		err = fsx.Copy(src, dst)
	}
	if err == nil {
		return ""
	}
	log.Debug().Msgf("real-profile: could not copy %s: %s", src, err)
	return cmp.Or(err.Error(), "copy failed")
}

type authFailure struct{ rel, reason string }

// mirrorAuth copies source profile auth files into the snapshot's Default folder and returns failed Cookies copies.
func mirrorAuth(src, dst, source string) []authFailure {
	var failed []authFailure
	for _, rel := range authFiles {
		s := filepath.Join(src, source, filepath.FromSlash(rel))
		if !fsx.IsFile(s) {
			continue
		}
		base := filepath.Base(s)
		session := base == "Cookies"
		deadline := optionalBackup
		if session {
			deadline = sessionBackup
		}
		reason := copyAuth(s, filepath.Join(dst, "Default", filepath.FromSlash(rel)), deadline)
		if reason == "" || !slices.Contains(authDBs, base) {
			continue
		}
		if session {
			failed = append(failed, authFailure{rel, reason})
			continue
		}
		why := reason
		if reason == authLocked {
			why = "running browser has a write lock"
		}
		log.Info().Msgf("real-profile snapshot: skipped %s (%s), session cookies were still copied", rel, why)
	}
	return failed
}

// unavailableAuth formats an error when required session cookie databases could not be copied.
func unavailableAuth(browser string, failed []authFailure) string {
	var names, details []string
	allLocked := true
	for _, f := range failed {
		names = append(names, f.rel)
		details = append(details, f.rel+": "+f.reason)
		allLocked = allLocked && f.reason == authLocked
	}
	if allLocked {
		return browser + " is running and has a write lock on " + strings.Join(names, ", ") + ", so SQLite backup made " +
			"no progress within five seconds. icebath does not fall back to a raw file copy because that can lose committed logins. Fully quit " +
			browser + " (including any background instance) and retry, or ask the user to turn off Profile in /browser."
	}
	return "could not read the '" + browser + "' profile's login data (" + strings.Join(details, ", ") + "). Close " + browser +
		" and retry, or ask the user to turn off Profile in /browser."
}

// profileLocked reports whether the source profile's cookie database fails to open due to permissions.
func profileLocked(src, source string) bool {
	db := firstFile([]string{filepath.Join(src, source, "Network", "Cookies"), filepath.Join(src, source, "Cookies")})
	if db == "" {
		return false
	}
	f, err := os.Open(db)
	if err != nil {
		return errors.Is(err, fs.ErrPermission)
	}
	f.Close()
	return false
}

// sourceProfile returns the pinned source profile if configured and valid, otherwise the last-used profile.
func sourceProfile(cfg *config.Config, src string) (string, string) {
	pin := strings.TrimSpace(cfg.GetString(browserconfig.RealProfilePin))
	if pin == "" {
		return lastUsed(src), ""
	}
	if profileFolder(pin) && fsx.IsDir(filepath.Join(src, pin)) {
		return pin, ""
	}
	// Display the configured setting value without expanding variables.
	written := strings.TrimSpace(cast.ToString(cfg.Written(browserconfig.RealProfilePin)))
	return "", fmt.Sprintf("Source under Advanced in /browser is '%s', but that profile directory does not exist under %q. Profile directories "+
		"are named like 'Default' or 'Profile 2', and ls %q lists them. Ask the user to pick another Source there, or to clear it to use the "+
		"last-used profile.", written, src, src)
}

var profileBins = []string{"chrome", "chrome.exe", "chromium", "chromium.exe", "chrome_crashpad", "brave", "brave.exe", "msedge", "msedge.exe",
	"google chrome"}

func fold(path string) string {
	path = filepath.Clean(path)
	if runtime.GOOS == "windows" || runtime.GOOS == "darwin" {
		return strings.ToLower(path)
	}
	return path
}

// holdingProfile returns Chromium PIDs with command lines referencing src.
func holdingProfile(src string) []int {
	norm := fold(src)
	var out []int
	for _, pid := range terminal.Pids() {
		argv := terminal.Cmdline(pid)
		if len(argv) == 0 {
			continue
		}
		argv0 := strings.ToLower(argv[0])
		if !slices.ContainsFunc(profileBins, func(b string) bool { return strings.Contains(argv0, b) }) {
			continue
		}
		joined := strings.Join(argv, " ")
		if strings.Contains(fold(joined), norm) || strings.Contains(strings.ToLower(joined), strings.ToLower("--user-data-dir="+src)) {
			out = append(out, pid)
		}
	}
	return out
}

type heldProc struct {
	pid   int
	start int64
	known bool
}

func recordHeldProc(pid int) heldProc {
	start, ok := terminal.StartTime(pid)
	return heldProc{pid: pid, start: start, known: ok}
}

func (h heldProc) same() bool {
	if !terminal.Alive(h.pid) {
		return false
	}
	if !h.known {
		return true
	}
	cur, ok := terminal.StartTime(h.pid)
	return ok && terminal.SameStart(h.start, cur)
}

// waitHeldGone polls targets until all exit (or recycle PIDs) or timeout expires, returning remaining processes.
func waitHeldGone(targets []heldProc, timeout time.Duration) []heldProc {
	deadline := time.Now().Add(timeout)
	for {
		var left []heldProc
		for _, h := range targets {
			if h.same() {
				left = append(left, h)
			}
		}
		if len(left) == 0 || !time.Now().Before(deadline) {
			return left
		}
		time.Sleep(40 * time.Millisecond)
	}
}

// closeHolding terminates the browser process tree holding src and waits for its profile lock to clear.
func closeHolding(cfg *config.Config, src string, timeout time.Duration) (bool, string) {
	procs := holdingProfile(src)
	if len(procs) == 0 {
		return false, "Your browser is not running, so there was nothing to close."
	}
	seen := map[int]bool{}
	var targets []heldProc
	add := func(pid int) {
		if pid > 0 && !seen[pid] {
			seen[pid] = true
			targets = append(targets, recordHeldProc(pid))
		}
	}
	for _, pid := range procs {
		add(pid)
		for _, child := range term.Descendants(pid) {
			add(child)
		}
	}
	for _, h := range targets {
		if !h.same() {
			continue
		}
		if p, err := os.FindProcess(h.pid); err == nil {
			ask(p)
		}
	}
	alive := waitHeldGone(targets, min(timeout, 8*time.Second))
	for _, h := range alive {
		if !h.same() {
			continue
		}
		if p, err := os.FindProcess(h.pid); err == nil {
			p.Kill()
		}
	}
	waitHeldGone(alive, 3*time.Second)
	source, _ := sourceProfile(cfg, src)
	if source == "" {
		source = lastUsed(src)
	}
	for deadline := time.Now().Add(timeout); ; time.Sleep(500 * time.Millisecond) {
		if !profileLocked(src, source) {
			return true, "Closed your browser. The agent can now copy your sign-ins from it."
		}
		if !time.Now().Before(deadline) {
			return false, "Closed your browser, but its profile is still in use, perhaps because it started again in the background. Quit it from " +
				"the system tray as well, then try again."
		}
	}
}

// CloseProfile closes the browser holding the specified (or default) Chromium profile.
func CloseProfile(cfg *config.Config, browser string) (bool, string) {
	browser = cmp.Or(browser, defaultChromium())
	if browser == "" || browser == preRelease {
		return false, "Your default browser is not a stable Chrome, Edge, Brave or Chromium, so there is no browser profile to close."
	}
	src := realDataDir(browser)
	if src == "" {
		keys := make([]string, len(products))
		for i, b := range products {
			keys[i] = b.key
		}
		return false, fmt.Sprintf("Unknown browser %q. Use one of %s.", browser, strings.Join(keys, ", "))
	}
	return closeHolding(cfg, src, 15*time.Second)
}

// syncLocalState copies Local State into the snapshot and normalizes it to point to Default.
func syncLocalState(src, dst, source string) {
	from, to := filepath.Join(src, "Local State"), filepath.Join(dst, "Local State")
	if fsx.IsFile(from) {
		if err := fsx.Copy(from, to); err != nil {
			log.Debug().Msgf("real-profile snapshot: skipped Local State: %s", err)
		}
	}
	err := func() error {
		raw, err := os.ReadFile(to)
		if err != nil {
			return err
		}
		var state map[string]any
		if err := json.Unmarshal(bytes.TrimPrefix(raw, []byte("\xef\xbb\xbf")), &state); err != nil {
			return err
		}
		if state == nil {
			return errors.New("Local State is not a JSON object")
		}
		if prof, ok := state["profile"].(map[string]any); ok {
			if cache, ok := prof["info_cache"].(map[string]any); ok {
				entry := cache[source]
				if entry == nil {
					entry = cache["Default"]
				}
				if entry != nil {
					prof["info_cache"] = map[string]any{"Default": entry}
				}
			}
			prof["last_used"] = "Default"
			prof["last_active_profiles"] = []any{"Default"}
		}
		out, err := json.MarshalIndent(state, "", " ")
		if err != nil {
			return err
		}
		return fsx.Write(to, out, 0o600)
	}()
	if err != nil {
		log.Debug().Msgf("real-profile snapshot: could not normalize Local State: %s", err)
	}
}

// lockedError returns a profile-locked error, offering autoclose when browser.real_profile_autoclose is enabled.
func lockedError(cfg *config.Config, browser string) string {
	if cfg.GetBool(browserconfig.RealProfileAutoclose) {
		return lockedPrefix + browser + " is running and has its profile locked, so its login data can't be copied yet. icebath can close it " +
			"for you (this quits the browser, and unsaved tabs are lost). Ask the user to confirm, then close it and retry. If it's still locked " +
			"after that, they must fully quit it (including any background/tray instance)."
	}
	return lockedPrefix + browser + " is running and has its profile locked, so its login data can't be copied. Fully quit the browser " +
		"(including any background/tray instance) and retry, or ask the user to turn off Profile in /browser. Turning on Autoclose under " +
		"Advanced there lets icebath offer to close it."
}

// copyTree recursively copies src to dst, skipping ignored entries and symlinks, and returns the failed copy count.
func copyTree(src, dst string, ignore func(name string) bool) (int, error) {
	if err := os.MkdirAll(dst, 0o700); err != nil {
		return 0, err
	}
	entries, err := os.ReadDir(src)
	if err != nil {
		return 0, err
	}
	failed := 0
	for _, entry := range entries {
		name := entry.Name()
		from, to := filepath.Join(src, name), filepath.Join(dst, name)
		if ignore(name) {
			continue
		}
		info, err := os.Stat(from)
		if err != nil {
			continue
		}
		if info.IsDir() {
			n, err := copyTree(from, to, ignore)
			failed += n
			if err != nil {
				failed++
			}
			continue
		}
		if err := fsx.Copy(from, to); err != nil {
			failed++
		}
	}
	return failed, nil
}

// copyProfile creates a clean copy of the active source profile into the snapshot's Default folder without caches or auth DBs.
func copyProfile(src, dst, source string) error {
	target := filepath.Join(dst, "Default")
	os.RemoveAll(target)
	patterns := append(slices.Clone(snapshotIgnores), authDBs...)
	failed, err := copyTree(filepath.Join(src, source), target, func(name string) bool {
		return slices.ContainsFunc(patterns, func(p string) bool { return tools.Glob(name, p) })
	})
	if err != nil {
		return err
	}
	if failed > 0 {
		log.Info().Msgf("real-profile snapshot: skipped %s while copying %s/%s", strs.Count(failed, "file"), src, source)
	}
	return nil
}

// dropSingletons removes Chromium singleton lock files from dst.
func dropSingletons(dst string) {
	for _, leftover := range []string{"SingletonLock", "SingletonSocket", "SingletonCookie"} {
		os.Remove(filepath.Join(dst, leftover))
	}
}

// snapshot copies the browser's active profile into the snapshot folder, rebuilding completely when the source profile changed.
func (r *registrant) snapshot(ctx context.Context, cfg *config.Config, browser string) (string, string) {
	src := realDataDir(browser)
	if src == "" || !fsx.IsDir(src) {
		where := ""
		if src != "" {
			where = " at " + strconv.Quote(src)
		}
		return "", "profile directory for '" + browser + "' was not found" + where + ". Launch that browser at least once, or ask the " +
			"user to turn off Profile in /browser."
	}
	source, failure := sourceProfile(cfg, src)
	if failure != "" || source == "" {
		return "", failure
	}
	dst := copyDir(cfg, browser)
	marker := filepath.Join(dst, doneMarker)
	populated := fsx.IsFile(marker)
	sameSource := false
	if populated {
		raw, _ := os.ReadFile(marker)
		sameSource = strings.TrimSpace(string(bytes.TrimPrefix(raw, []byte("\xef\xbb\xbf")))) == source
	}
	if profileLocked(src, source) {
		if sameSource {
			dropSingletons(dst)
			log.Info().
				Msgf("real-profile: %s has its profile lock active, reusing last snapshot in %s (sign-ins as of that copy)", browser, dst)
			return dst, ""
		}
		return "", lockedError(cfg, browser)
	}
	failed, err := func() ([]authFailure, error) {
		if populated && !sameSource {
			if err := os.Remove(marker); err != nil {
				return nil, err
			}
			// Remove copied login stores belonging to the previous source identity.
			if err := os.RemoveAll(filepath.Join(dst, loginsKept)); err != nil {
				return nil, err
			}
		}
		if err := os.MkdirAll(dst, 0o700); err != nil {
			return nil, err
		}
		secure(filepath.Dir(dst), false)
		secure(dst, false)
		syncLocalState(src, dst, source)
		if !sameSource {
			if err := copyProfile(src, dst, source); err != nil {
				return nil, err
			}
		}
		if failed := mirrorAuth(src, dst, source); len(failed) > 0 {
			return failed, nil
		}
		keepLogins(ctx, dst, source)
		dropSingletons(dst)
		if err := fsx.Write(marker, []byte(source), 0o600); err != nil {
			log.Debug().Msgf("real-profile snapshot: could not write done marker: %s", err)
		}
		secure(dst, true)
		return nil, nil
	}()
	if err != nil {
		return "", "could not snapshot the '" + browser + "' profile into " + dst + ": " + err.Error()
	}
	if len(failed) > 0 {
		return "", unavailableAuth(browser, failed)
	}
	return dst, ""
}

// snapshotError formats a snapshot failure, adding /browser close-profile guidance when the profile is locked.
func snapshotError(failure string) string {
	if strings.HasPrefix(failure, lockedPrefix) {
		return failure[len(lockedPrefix):] + " Ask the user to close their browser, or to type /browser close-profile, which quits it and loses " +
			"unsaved tabs. The next browser session then uses the profile."
	}
	return realPrefix + failure
}

// unsupported returns an error if the default browser is not a supported stable Chromium release.
func unsupported(browser string) string {
	switch browser {
	case "":
		return realPrefix + "your default browser is not a supported Chromium browser (Chrome, Edge, Brave, Brave Origin, Chromium). Real-profile " +
			"browsing requires a Chromium default. Make a Chromium browser the default, or turn off Profile there."
	case preRelease:
		return realPrefix + "your default browser is a pre-release Chromium channel (Beta / Dev / Canary), which real-profile browsing does not " +
			"support. Set your default to a stable Chrome / Edge / Brave / Brave Origin / Chromium, or turn off Profile there."
	}
	return ""
}

// realLocks serializes concurrent real-profile browser launches per profile.
type realLocks struct {
	mu    sync.Mutex
	locks map[string]chan struct{}
}

func (l *realLocks) of(profile string) chan struct{} {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.locks == nil {
		l.locks = map[string]chan struct{}{}
	}
	lock, ok := l.locks[profile]
	if !ok {
		lock = make(chan struct{}, 1)
		l.locks[profile] = lock
	}
	return lock
}

// realEnv builds the browser environment using the user's real HOME and DBUS_SESSION_BUS_ADDRESS for keyring decryption.
func (r *registrant) realEnv(ctx context.Context, cfg *config.Config) map[string]string {
	own := r.terminal.ChildEnv(cfg, nil)
	env := browserEnv(r.desktop.Env(ctx, cfg, own))
	if real := own["ICEBATH_REAL_HOME"]; real != "" {
		env["HOME"] = real
	}
	if bus, ok := own["DBUS_SESSION_BUS_ADDRESS"]; ok {
		env["DBUS_SESSION_BUS_ADDRESS"] = bus
	} else {
		delete(env, "DBUS_SESSION_BUS_ADDRESS")
	}
	return env
}

func (r *registrant) launchReal(ctx context.Context, cfg *config.Config, browser string) (string, string) {
	exe := realExecutable(browser, searchPath(r.terminal.ChildEnv(cfg, nil)))
	if exe == "" {
		return "", realPrefix + "the real browser binary for '" + browser + "' could not be found. Reinstall it, or turn off Profile there."
	}
	var failure string
	copied := 0
	overlay := func() string {
		dir, err := r.snapshot(ctx, cfg, browser)
		if err != "" || dir == "" {
			failure = snapshotError(err)
			return failure
		}
		copied = snapshotCookies(ctx, dir)
		return ""
	}
	// survived runs inside the launcher's cross-process step too, so no other process attaches to a copy that lost its cookies.
	survived := func(b *launched) string {
		if copied == 0 {
			return ""
		}
		live, ok := liveCookies(ctx, cfg, b.cdp)
		if !ok || float64(live) >= float64(copied)*survivingCookies {
			return ""
		}
		log.Warn().Msgf("real-profile: %s deleted the snapshot's cookies at startup (%d of %d left)", browser, live, copied)
		failure = purgedCopy(browser, copyDir(cfg, browser), copied, live)
		return failure
	}
	if headed(cfg) {
		r.desktop.Ready(ctx, cfg)
	}
	b, err := r.launch(ctx, cfg, realProfileKey(cfg), launchOptions{exe: exe, dir: copyDir(cfg, browser), extra: realFlags, env: r.realEnv(ctx, cfg),
		timeout: 30 * time.Second, prepare: overlay, verify: survived, userProfile: true})
	if b == nil {
		if failure != "" {
			return "", failure
		}
		return "", realPrefix + "the real-profile browser failed to start: " + err
	}
	log.Info().Msgf("real-profile browser ready for %s at %s (%s)", browser, b.http, b.dir)
	return b.cdp, ""
}

// Cookie verification of a real-profile copy: the share of the snapshot's cookies the copy-browser must still hold after it starts,
// the seconds between Chromium's 1601 cookie epoch and the Unix epoch, and how long the cookie store may take to answer.
const (
	survivingCookies = 0.1
	chromeEpoch      = 11644473600
	jarWait          = 10 * time.Second
)

// snapshotCookies counts the unexpired persistent cookies in the snapshot the copy-browser opens, or 0 when there are none or the
// database is unreadable. Session cookies are left out, because a fresh start does not load them whatever the key.
func snapshotCookies(ctx context.Context, dir string) int {
	def := filepath.Join(dir, "Default")
	path := firstFile([]string{filepath.Join(def, "Network", "Cookies"), filepath.Join(def, "Cookies")})
	if path == "" {
		return 0
	}
	uri, err := sqlitex.URI(path, "mode=ro")
	if err != nil {
		return 0
	}
	db, err := sql.Open("sqlite", uri)
	if err != nil {
		return 0
	}
	defer db.Close()
	now := (time.Now().Unix() + chromeEpoch) * 1_000_000
	var n int
	if err := db.QueryRowContext(ctx, "SELECT count(*) FROM cookies WHERE expires_utc > ?", now).Scan(&n); err != nil {
		log.Debug().Msgf("real-profile: could not count the snapshot's cookies in %s: %s", path, err)
		return 0
	}
	return n
}

// liveCookies returns how many cookies the launched browser actually holds. Storage.getCookies waits for the cookie store to load, so
// rows the browser could not decrypt are already gone. ok is false when the browser cannot be asked.
func liveCookies(ctx context.Context, cfg *config.Config, cdp string) (int, bool) {
	dial, cancel := context.WithTimeout(ctx, jarWait)
	defer cancel()
	conn, err := browser.Dial(dial, cfg.Getenv, cdp, supervisorMax)
	if err != nil {
		log.Debug().Msgf("real-profile: could not read the copy-browser's cookies: %s", err)
		return 0, false
	}
	defer conn.Close()
	raw, err := conn.Call(dial, "Storage.getCookies", nil, "")
	if err != nil {
		log.Debug().Msgf("real-profile: could not read the copy-browser's cookies: %s", err)
		return 0, false
	}
	var jar struct {
		Cookies []json.RawMessage `json:"cookies"`
	}
	if err := json.Unmarshal(raw, &jar); err != nil {
		return 0, false
	}
	return len(jar.Cookies), true
}

// purgedCopy drops the done marker of a copy whose cookies the browser deleted, so a later locked-profile launch cannot reuse that
// signed-out copy as if it held the user's sign-ins, and returns the launch error. The launcher stops the browser.
func purgedCopy(name, dir string, copied, live int) string {
	os.Remove(filepath.Join(dir, doneMarker))
	return fmt.Sprintf("%s%s deleted the copied cookies when it started on the copy (%d of %d left) because it could not decrypt them: the "+
		"copy's encryption key differs from your own profile's, as Chrome's app-bound cookie encryption on Windows does. The copy would be "+
		"signed out of every site. To browse signed in, start your browser with a debugging port and attach it with /browser connect, or "+
		"turn off Profile in /browser.", realPrefix, cmp.Or(productTitle(name), name), live, copied)
}

// realProfileCDP returns the CDP endpoint for the real-profile browser, cleaning up snapshots when disabled.
func (r *registrant) realProfileCDP(ctx context.Context, cfg *config.Config) (string, string) {
	if !realProfile(cfg) {
		r.stopBrowser(cfg, realProfileKey(cfg))
		root := filepath.Join(profileDir(cfg), "browser-profile")
		if fsx.IsDir(root) {
			os.RemoveAll(root)
			log.Info().Msgf("real-profile: removed snapshot store %s (consent off)", root)
		}
		return "", ""
	}
	if lightpanda(cfg) {
		return "", realPrefix + "the Engine there is Lightpanda, which cannot load a real Chromium profile. Ask the user to set Engine to " +
			"Chromium there, or to turn off Profile."
	}
	lock := r.real.of(cfg.Profile())
	timer := time.NewTimer(realLockWait)
	defer timer.Stop()
	select {
	case lock <- struct{}{}:
	case <-timer.C:
		return "", realPrefix + "the real-profile browser is already being prepared by another call that has not finished. Retry after that " +
			"call completes, or restart Icebath if it was abandoned."
	case <-ctx.Done():
		return "", realPrefix + "the call was cancelled while another call was preparing the real-profile browser."
	}
	defer func() { <-lock }()
	if running := r.lookup(cfg, realProfileKey(cfg)); running != nil {
		return running.cdp, ""
	}
	browser := defaultChromium()
	if refused := unsupported(browser); refused != "" {
		return "", refused
	}
	return r.launchReal(ctx, cfg, browser)
}

// productTitle returns the display name of the browser with key, or "" for an unknown key.
func productTitle(key string) string {
	switch key {
	case "chrome":
		return "Google Chrome"
	case "chromium":
		return "Chromium"
	case "brave":
		return "Brave"
	case "brave-origin":
		return "Brave Origin"
	case "edge":
		return "Microsoft Edge"
	}
	return ""
}

// Installed describes a Chromium binary installed on this machine.
type Installed struct {
	Title, Path, Key string
}

// glanceFor caches installed and default browser lookups briefly across consecutive picker queries.
const glanceFor = 2 * time.Second

// glance caches a single lookup result for glanceFor while deduplicating concurrent lookups.
type glance[T any] struct {
	mu    sync.Mutex
	key   string
	value T
	at    time.Time
	held  bool
	// Closed when the active lookup completes, or nil when idle.
	finding chan struct{}
}

// get returns the cached value if fresh, otherwise computes and caches find.
func (g *glance[T]) get(key string, find func() T) T {
	for {
		g.mu.Lock()
		if g.held && g.key == key && time.Since(g.at) < glanceFor {
			value := g.value
			g.mu.Unlock()
			return value
		}
		if running := g.finding; running != nil {
			g.mu.Unlock()
			<-running
			continue
		}
		g.finding = make(chan struct{})
		g.mu.Unlock()
		return g.find(key, find)
	}
}

// find executes find, caches the result, and wakes any waiting callers.
func (g *glance[T]) find(key string, find func() T) T {
	var value T
	found := false
	defer func() {
		g.mu.Lock()
		defer g.mu.Unlock()
		if found {
			g.key, g.value, g.at, g.held = key, value, time.Now(), true
		}
		close(g.finding)
		g.finding = nil
	}()
	value = find()
	found = true
	return value
}

var (
	// Installed Chromium browsers keyed by search path.
	installedSeen glance[[]Installed]
	// Default Chromium browser product key.
	defaultSeen glance[string]
)

// Installed returns all Chromium browsers installed on this machine.
func (b *Browser) Installed(cfg *config.Config) []Installed {
	search := searchPath(b.r.terminal.ChildEnv(cfg, nil))
	return slices.Clone(installedSeen.get(search, func() []Installed {
		var out []Installed
		for _, p := range products {
			if path := realExecutable(p.key, search); path != "" {
				out = append(out, Installed{Title: productTitle(p.key), Path: path, Key: p.key})
			}
		}
		return out
	}))
}

// OwnProfile describes a profile directory inside the user's default browser.
type OwnProfile struct {
	// Folder name inside the browser data directory (e.g., Default or Profile 2) and its display name.
	Folder, Name string
	// True when this profile was used most recently.
	Last bool
}

// OwnProfiles returns the default browser's display title and its existing profiles from Local State.
func OwnProfiles() (string, []OwnProfile) {
	browser := defaultSeen.get("", defaultChromium)
	src := realDataDir(browser)
	if src == "" {
		return "", nil
	}
	state := readLocalState(src)
	last := lastIn(src, state)
	var out []OwnProfile
	for folder, name := range state.names {
		if profileFolder(folder) && fsx.IsDir(filepath.Join(src, folder)) {
			out = append(out, OwnProfile{Folder: folder, Name: cmp.Or(name, folder), Last: folder == last})
		}
	}
	slices.SortFunc(out, func(a, b OwnProfile) int { return strings.Compare(a.Folder, b.Folder) })
	return productTitle(browser), out
}
