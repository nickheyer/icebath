package install

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"errors"
	"html"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"unicode/utf16"

	"github.com/rs/zerolog/log"
	"go.yaml.in/yaml/v3"

	"github.com/lotekrelay/icebath/v2/internal/profile/home"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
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

// Patterns extracting ICEBATH_HOME and referenced launcher scripts from service definitions across launchd, Windows VBS/CMD, and shell.
var (
	plistHome       = lazyRegexp(`<key>\s*` + home.Variable + `\s*</key>\s*<string>([\s\S]*?)</string>`)
	vbsHome         = lazyRegexp(`(?im)(?:env|Item)\(\s*"` + home.Variable + `"\s*\)\s*=\s*"((?:[^"\r\n]|"")+)"`)
	cmdHome         = lazyRegexp(`(?im)^\s*set\s+(?:"` + home.Variable + `=([^"\r\n]+)"|` + home.Variable + `=([^\r\n]+))`)
	quotedLaunchers = lazyRegexp(`(?i)"((?:[A-Za-z]:[\\/]|\\\\|/)[^"\r\n]*\.(?:vbs|cmd))"`)
)

// unitUser finds the account a systemd unit runs as.
var unitUser = lazyRegexp(`(?m)^\s*User=\s*(\S+)\s*$`)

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
	addConfigDir := func(dir string) {
		if dir == "" {
			return
		}
		named = append(named, filepath.Join(dir, home.Name))
		if matches, err := filepath.Glob(filepath.Join(dir, home.Name+"-*")); err == nil {
			named = append(named, matches...)
		}
		if suffix, problem := home.Suffix(os.Getenv(home.SuffixVariable)); problem == "" && suffix != "" {
			named = append(named, filepath.Join(dir, home.Name+suffix))
		}
	}
	if dir, err := os.UserConfigDir(); err == nil {
		addConfigDir(dir)
	}
	if runtime.GOOS == "linux" {
		if user, err := os.UserHomeDir(); err == nil {
			addConfigDir(filepath.Join(user, ".config"))
		}
	}
	if pinned := strings.TrimSpace(os.Getenv(home.Variable)); pinned != "" {
		named = append(named, pinned)
	}
	named = append(named, serviceHomes(protected)...)
	var out []string
	for _, raw := range named {
		raw = strings.TrimSpace(raw)
		if raw == "" {
			continue
		}
		path, err := filepath.Abs(fsx.ExpandHome(raw))
		if err != nil {
			continue
		}
		// A pinned profile folder belongs to the data folder above it.
		if filepath.Base(filepath.Dir(path)) == "profiles" {
			path = filepath.Dir(filepath.Dir(path))
		}
		if !inside(path, protected) {
			resolved, err := fsx.Real(path)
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

// serviceHomes returns the data folders configured in service definitions that run under this OS account: user systemd units (including
// $XDG_CONFIG_HOME/systemd/user), launchd agents, runit user services, system systemd units with User= matching this account, and
// Windows tasks, Startup launchers, user services, and user registry entries.
func serviceHomes(protected []string) []string {
	user, _ := os.UserHomeDir()
	type place struct {
		pattern     string
		machineWide bool
	}
	var places []place
	if xdg := strings.TrimSpace(os.Getenv("XDG_CONFIG_HOME")); xdg != "" {
		if expanded := fsx.ExpandHome(xdg); filepath.IsAbs(expanded) {
			places = append(places,
				place{pattern: filepath.Join(expanded, "systemd", "user", "*.service")},
				place{pattern: filepath.Join(expanded, "systemd", "user", "*.service.d", "*.conf")})
		}
	}
	if user != "" {
		places = append(places,
			place{pattern: filepath.Join(user, ".config", "systemd", "user", "*.service")},
			place{pattern: filepath.Join(user, ".config", "systemd", "user", "*.service.d", "*.conf")},
			place{pattern: filepath.Join(user, ".local", "share", "systemd", "user", "*.service")},
			place{pattern: filepath.Join(user, "Library", "LaunchAgents", "*.plist")})
	}
	if runtime.GOOS == "linux" {
		places = append(places,
			place{pattern: "/etc/systemd/user/*.service"},
			place{pattern: "/etc/systemd/system/*.service", machineWide: true})
		if svdir := strings.TrimSpace(os.Getenv("SVDIR")); filepath.IsAbs(svdir) {
			places = append(places, place{pattern: filepath.Join(svdir, "*", "run")})
		}
	}
	var out []string
	seenFiles := map[string]bool{}
	for _, one := range places {
		definitions, err := filepath.Glob(one.pattern)
		if err != nil {
			continue
		}
		for _, definition := range definitions {
			if seenFiles[definition] {
				continue
			}
			seenFiles[definition] = true
			out = append(out, homesFromDefinitionFile(definition, user, protected, one.machineWide, true)...)
		}
	}
	out = append(out, platformServiceHomes(user, protected)...)
	return out
}

// homesFromDefinitionFile reads one service definition or launcher script and returns every ICEBATH_HOME path configured in it,
// following EnvironmentFile= and Windows .vbs or .cmd launcher paths one hop when follow is true.
func homesFromDefinitionFile(path, homeDir string, protected []string, machineWide, follow bool) []string {
	if inside(path, protected) {
		return nil
	}
	data, err := readSmall(path)
	if err != nil {
		return nil
	}
	text := decodeDefinitionText(data)
	if machineWide {
		merged := text
		if dropIns, err := filepath.Glob(path + ".d/*.conf"); err == nil {
			for _, dropIn := range dropIns {
				if extra, err := readSmall(dropIn); err == nil {
					merged += "\n" + decodeDefinitionText(extra)
				}
			}
		}
		if !runsAsMe(merged) {
			return nil
		}
		text = merged
	}
	homes, envFiles, launchers := definitionHomes(text, homeDir)
	if follow {
		for _, envFile := range envFiles {
			homes = append(homes, homesFromDefinitionFile(envFile, homeDir, protected, false, false)...)
		}
		for _, launcher := range launchers {
			homes = append(homes, homesFromDefinitionFile(launcher, homeDir, protected, false, false)...)
		}
	}
	return homes
}

// decodeDefinitionText decodes UTF-16LE, UTF-16BE, or UTF-8 service definition bytes into a Go string.
func decodeDefinitionText(data []byte) string {
	switch {
	case len(data) >= 2 && data[0] == 0xff && data[1] == 0xfe:
		units := make([]uint16, 0, (len(data)-2)/2)
		for i := 2; i+1 < len(data); i += 2 {
			units = append(units, binary.LittleEndian.Uint16(data[i:]))
		}
		return string(utf16.Decode(units))
	case len(data) >= 2 && data[0] == 0xfe && data[1] == 0xff:
		units := make([]uint16, 0, (len(data)-2)/2)
		for i := 2; i+1 < len(data); i += 2 {
			units = append(units, binary.BigEndian.Uint16(data[i:]))
		}
		return string(utf16.Decode(units))
	case bytes.HasPrefix(data, []byte{0xef, 0xbb, 0xbf}):
		return string(data[3:])
	}
	return string(data)
}

// definitionHomes extracts every ICEBATH_HOME value, systemd EnvironmentFile path, and referenced Windows launcher path from decoded
// service definition text, preserving spaces in launchd plist strings, quoted or escaped systemd Environment= values, shell exports,
// and Windows VBS/CMD scripts.
func definitionHomes(text, homeDir string) (homes, envFiles, launchers []string) {
	addHome := func(val string) {
		if val = strings.TrimSpace(val); val != "" {
			homes = append(homes, val)
		}
	}
	for _, match := range plistHome().FindAllStringSubmatch(text, -1) {
		addHome(html.UnescapeString(match[1]))
	}
	for _, match := range vbsHome().FindAllStringSubmatch(text, -1) {
		addHome(strings.ReplaceAll(match[1], `""`, `"`))
	}
	for _, match := range cmdHome().FindAllStringSubmatch(text, -1) {
		if match[1] != "" {
			addHome(match[1])
		} else {
			addHome(strings.Trim(strings.TrimSpace(match[2]), `"`))
		}
	}
	pending := ""
	for rawLine := range strings.Lines(text) {
		trimmed := strings.TrimSpace(rawLine)
		if rest, more := strings.CutSuffix(trimmed, `\`); more && !strings.Contains(trimmed, `:\`) {
			pending += rest + " "
			continue
		}
		line := pending + trimmed
		pending = ""
		if line == "" || line[0] == '#' || line[0] == ';' || line[0] == '[' || line[0] == '<' {
			continue
		}
		key, value, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		key = strings.TrimSpace(key)
		value = strings.TrimSpace(value)
		switch key {
		case "Environment":
			if words, ok := definitionWords(value); ok {
				for _, word := range words {
					if raw, ok := strings.CutPrefix(word, home.Variable+"="); ok {
						if expanded, ok := expandDefinitionSpecifiers(raw, homeDir); ok {
							addHome(expanded)
						}
					}
				}
			}
		case "EnvironmentFile":
			path := strings.TrimSpace(strings.TrimPrefix(value, "-"))
			if words, ok := definitionWords(path); ok && len(words) == 1 {
				path = words[0]
			}
			if expanded, ok := expandDefinitionSpecifiers(path, homeDir); ok && filepath.IsAbs(expanded) {
				envFiles = append(envFiles, expanded)
			}
		case home.Variable, "export " + home.Variable:
			addHome(unquoteShellValue(value))
		}
	}
	launchers = definitionLaunchers(text)
	return homes, envFiles, launchers
}

// definitionLaunchers extracts deduplicated quoted absolute paths to .vbs and .cmd scripts started by a definition.
func definitionLaunchers(text string) []string {
	var out []string
	for _, match := range quotedLaunchers().FindAllStringSubmatch(text, -1) {
		path := strings.TrimSpace(match[1])
		if path != "" && !slices.Contains(out, path) {
			out = append(out, path)
		}
	}
	return out
}

// unquoteShellValue removes surrounding single or double quotes from a shell or EnvironmentFile variable assignment, preserving spaces.
func unquoteShellValue(value string) string {
	value = strings.TrimSpace(value)
	if len(value) >= 2 && value[0] == '\'' && value[len(value)-1] == '\'' {
		return strings.ReplaceAll(value[1:len(value)-1], `'\''`, `'`)
	}
	if len(value) >= 2 && value[0] == '"' && value[len(value)-1] == '"' {
		if words, ok := definitionWords(value); ok && len(words) == 1 {
			return words[0]
		}
		return value[1 : len(value)-1]
	}
	return value
}

// definitionWords splits a systemd Environment= value into words, honoring single quotes, double quotes, and C backslash escapes.
func definitionWords(value string) ([]string, bool) {
	var words []string
	var word strings.Builder
	quote, open := byte(0), false
	for i := 0; i < len(value); i++ {
		c := value[i]
		switch {
		case c == '\\' && i+1 < len(value) && quote != '\'':
			i++
			switch next := value[i]; next {
			case 'n':
				word.WriteByte('\n')
			case 't':
				word.WriteByte('\t')
			case 's':
				word.WriteByte(' ')
			case 'x':
				if code, err := strconv.ParseUint(value[min(i+1, len(value)):min(i+3, len(value))], 16, 8); err == nil {
					word.WriteByte(byte(code))
					i += 2
				} else {
					word.WriteByte(next)
				}
			default:
				word.WriteByte(next)
			}
			open = true
		case quote != 0 && c == quote:
			quote = 0
		case quote == 0 && (c == '"' || c == '\''):
			quote, open = c, true
		case quote == 0 && (c == ' ' || c == '\t'):
			if open {
				words = append(words, word.String())
				word.Reset()
				open = false
			}
		default:
			word.WriteByte(c)
			open = true
		}
	}
	if quote != 0 {
		return nil, false
	}
	if open {
		words = append(words, word.String())
	}
	return words, true
}

// expandDefinitionSpecifiers expands systemd %% and %h specifiers in a unit value.
func expandDefinitionSpecifiers(value, homeDir string) (string, bool) {
	if !strings.Contains(value, "%") {
		return value, true
	}
	var b strings.Builder
	for i := 0; i < len(value); i++ {
		if value[i] != '%' {
			b.WriteByte(value[i])
			continue
		}
		if i++; i == len(value) {
			return "", false
		}
		switch value[i] {
		case '%':
			b.WriteByte('%')
		case 'h':
			if homeDir == "" {
				return "", false
			}
			b.WriteString(homeDir)
		default:
			return "", false
		}
	}
	return b.String(), true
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
	shaped := shapedProfile()
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		folders = append(folders, filepath.Join(root, "profiles", entry.Name()))
		if entry.Name() != "default" && shaped.MatchString(entry.Name()) {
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
var shapedProfile = lazyRegexp(`^[a-z0-9][a-z0-9_-]{0,63}$`)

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

// readSmall reads a regular file of at most usedMost bytes. Anything else is an error, so doubt counts as used: a larger file, and a
// FIFO, device or folder in its place, which is refused before it is opened so a FIFO cannot stall the reader.
func readSmall(path string) ([]byte, error) {
	info, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, errors.New(path + " is not a regular file")
	}
	if info.Size() > usedMost {
		return nil, errors.New(path + " is larger than 1 MiB")
	}
	return os.ReadFile(path)
}
