package security

import (
	"cmp"
	"context"
	"fmt"
	"maps"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"

	"github.com/spf13/cast"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/profile"
	"github.com/nickheyer/icebath/v2/internal/profile/home"
	"github.com/nickheyer/icebath/v2/internal/security"
	"github.com/nickheyer/icebath/v2/internal/tools/redact"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
)

type checks struct{}

// What makes the settings unsafe: the icebath folder and the files that hold keys open to others, and keys written in settings that are no
// secret
func Register(host *security.Security) {
	host.Register(checks{})
}

func (checks) Checks(*config.Config) []security.Check {
	return []security.Check{
		{Name: "config.folder", Title: "The icebath folder", Global: true, Run: folder},
		{Name: "config.permissions", Title: "Files that hold keys", Run: files},
		{Name: "config.secrets", Title: "Keys in plain settings", Run: keys},
		{Name: "config.addresses", Title: "Services reached in clear", Run: addresses},
		{Name: "config.managed", Title: "Administrator's settings", Global: true, Run: managed},
	}
}

// addresses reports each service address in a user's settings that uses plain HTTP or WebSocket to another computer: the traffic, with
// the section's key when the section stores a key, crosses the network where other users on the network can read it
func addresses(_ context.Context, cfg *config.Config) ([]security.Finding, error) {
	var out []security.Finding
	for _, section := range cfg.Sections() {
		keyed := slices.ContainsFunc(section.Settings, func(s config.Setting) bool { return s.Secret && cfg.GetString(s.Key) != "" })
		for _, setting := range section.Settings {
			if !slices.ContainsFunc(setting.Starts, func(start string) bool { return start == "http://" || start == "ws://" }) {
				continue
			}
			if source, _ := cfg.Source(setting); source == config.FromDefault {
				continue
			}
			value := strings.TrimSpace(cfg.GetString(setting.Key))
			if value == "" || !security.Cleartext(value) {
				continue
			}
			// The title names the address as the settings write it, so a ${NAME} reference shows in place of the value its variable holds
			address := cmp.Or(strings.TrimSpace(cast.ToString(cfg.Written(setting.Key))), value)
			finding := security.Finding{Key: setting.Key, Severity: security.Medium,
				Title: section.Title + " is reached unencrypted at " + security.Shown(address),
				About: setting.Title + " of " + section.Title + " is plain HTTP or WebSocket on another computer, so what icebath sends there " +
					"and what comes back cross the network where others on it read them.",
				Fix: "Give " + setting.Title + " of " + section.Title + " an address that starts with https or wss, or reach the service " +
					"through an SSH tunnel to its own 127.0.0.1."}
			if keyed {
				finding.Severity = security.High
				finding.About = strings.Replace(finding.About, "so what icebath sends", "so its key and what icebath sends", 1)
			}
			out = append(out, finding)
		}
	}
	return out, nil
}

// Whether others can open the icebath folder, which holds the settings, keys and sessions of every profile, or put another in its place
func folder(_ context.Context, cfg *config.Config) ([]security.Finding, error) {
	dir := cfg.Dir()
	var out []security.Finding
	reach, err := security.Others(dir)
	if err != nil {
		return nil, err
	}
	settled := profile.Settled(cfg)
	switch {
	case reach.Open() && settled.ModeAsked && settled.Open():
		// The user asked for it, and icebath puts the mode back as it starts, so the finding names the variable rather than repairing it
		out = append(out, security.Finding{Key: "open", Severity: security.Medium, Title: "Others can " + reach.Said() + " the icebath folder, " +
			"as " + home.ModeVariable + " asks",
			About: fmt.Sprintf("%s is %s, so %s may %s %s and its subfolders, which contain every profile's settings, keys, sessions and memory. "+
				"profile. The files that hold keys stay yours alone.", home.ModeVariable, home.Octal(settled.Mode), strings.ToLower(reach.Subject()),
				reach.Said(), dir),
			Fix: "Unset " + home.ModeVariable + ", or set it to 0700, or to 0711 to let a web server through without listing what is there."})
	case reach.Open():
		out = append(out, security.Finding{Key: "open", Severity: security.High, Title: "Others can " + reach.Said() + " the icebath folder",
			About: fmt.Sprintf("%s may %s %s, which contains every profile's settings, keys, sessions and memory.", reach.Subject(),
				reach.Said(), dir),
			Fix: "Let only you into " + dir + ".", Repairs: "Lets only you into " + dir + " and everything in it.",
			Repair: func(context.Context) (string, error) {
				if err := security.Private(dir); err != nil {
					return "", err
				}
				return "Only you may open " + dir + " now.", nil
			}})
	}
	above, err := security.Replaceable(dir)
	if err != nil {
		return nil, err
	}
	if above != "" {
		finding := security.Finding{Key: "above", Severity: security.High, Title: "Others can put another folder in place of the icebath folder",
			About: fmt.Sprintf("Others may change the contents of %s, the parent of %s, so they can swap in a folder with their own "+
				"settings, such as commands that run as you.", above, dir),
			Fix: "Let only you change what is in " + above + ", or move the icebath folder elsewhere with ICEBATH_HOME."}
		if security.Owned(above) {
			finding.Repairs = "Takes the right to change what is in " + above + " away from everyone but you."
			finding.Repair = func(context.Context) (string, error) {
				if err := security.Unwritable(above); err != nil {
					return "", err
				}
				return "Only you may change what is in " + above + " now.", nil
			}
		}
		out = append(out, finding)
	}
	return out, nil
}

// Whether others can read or change the folder of the profile or the files that hold its keys: its settings, its .env, the variables a
// secret store fills in, the settings every profile shares and the .env beside the program. Where a folder above already shuts others
// out, as it does on Linux and macOS, an open file is told as hygiene alone
func files(_ context.Context, cfg *config.Config) ([]security.Finding, error) {
	home, err := security.Others(cfg.Dir())
	if err != nil {
		return nil, err
	}
	closed := runtime.GOOS != "windows" && !home.Open()
	shared, own := cfg.Files()
	dir := cfg.ProfileDir(cfg.Profile())
	paths := []struct{ key, path, what string }{
		{"profile", dir, "the " + cfg.Profile() + " profile folder"},
		{"settings", own, "the " + cfg.Profile() + " profile settings"},
		{"env", cfg.EnvPath(), "the " + cfg.Profile() + " profile keys"},
		{"op-env", filepath.Join(dir, ".op.env"), "the variables a secret store fills in for the profile " + cfg.Profile()},
		{"shared", shared, "the settings every profile shares"},
		{"program-env", config.ProjectEnvPath(), "the variables shared by every profile in this install"},
	}
	var out []security.Finding
	for _, p := range paths {
		if p.path == "" || !fsx.Exists(p.path) {
			continue
		}
		reach, err := security.Others(p.path)
		if err != nil {
			return nil, err
		}
		if !reach.Open() {
			continue
		}
		finding := security.Finding{Key: p.key, Severity: security.High, Title: fmt.Sprintf("Others can %s %s", reach.Said(), p.what),
			About: fmt.Sprintf("%s may %s %s, %s.", reach.Subject(), reach.Said(), p.path, p.what),
			Fix:   "Let only you read and change " + p.path + ".", Repairs: "Lets only you read and change " + p.path + "."}
		if closed {
			finding.Severity = security.Low
			finding.About += " The icebath folder currently blocks them, so this matters once the file is copied or the folder is opened up."
		}
		path := p.path
		finding.Repair = func(context.Context) (string, error) {
			if err := security.Private(path); err != nil {
				return "", err
			}
			return "Only you may read and change " + path + " now.", nil
		}
		out = append(out, finding)
	}
	return out, nil
}

// A key written in a setting that is no secret: the setting, the names inside its value that lead to it, and the text that holds it
type written struct {
	section config.Section
	setting config.Setting
	path    []string
	text    string
}

// Names of entries whose values are credentials, such as headers that carry a key
var credentialName = regexp.MustCompile(`(?i)^(?:authorization|proxy-authorization|x-api-key|api-key|apikey|x-auth-token|x-access-token|` +
	`.*(?:token|secret|password|passwd|api[_-]?key))$`)

// Settings that are no secret yet hold a key as it is, rather than a reference to a variable: shown on screens and in exports, and read by
// the agent's tools. Each one icebath moves into the .env of the profile, or of every profile for one they share, and references
func keys(_ context.Context, cfg *config.Config) ([]security.Finding, error) {
	var found []written
	for _, section := range cfg.Sections() {
		for _, setting := range section.Settings {
			if config.Secretive(setting) {
				continue
			}
			if source, _ := cfg.Source(setting); source != config.FromFile {
				continue
			}
			walk(cfg.Written(setting.Key), nil, "", func(path []string, text string) {
				found = append(found, written{section: section, setting: setting, path: slices.Clone(path), text: text})
			})
		}
	}
	var out []security.Finding
	for _, w := range found {
		where := w.setting.Title + " of " + w.section.Title
		if len(w.path) > 0 {
			where = strings.Join(w.path, " ") + " in " + where
		}
		name := variable(w.setting, w.path)
		finding := security.Finding{Key: strings.Join(append([]string{w.setting.Key}, w.path...), "."), Severity: security.Medium,
			Title: "A key is stored in " + where + ", which is not a secret setting",
			About: "Non-secret settings are shown on screens and in /settings, included in exports and backups, and readable by the agent's tools. " +
				"read them, so a key written there is seen by more than you.",
			Fix:     "Move the key to the profile's .env as " + name + ", and put ${" + name + "} in the setting instead.",
			Repairs: "Moves the key into the .env as " + name + " and makes the setting reference it."}
		global := cfg.Global(w.setting.Key)
		if global {
			finding.Repairs = "Moves the key into every profile's .env as " + name + " and makes the setting reference it."
		}
		finding.Repair = func(context.Context) (string, error) {
			return move(cfg, w, name, global)
		}
		out = append(out, finding)
	}
	return out, nil
}

// Calls the visit for every text in the value that holds a key standing on its own, with the names inside the value that lead to it: the
// text of an entry whose name says it carries a credential counts whole. A reference to a variable holds none
func walk(value any, path []string, name string, visit func(path []string, text string)) {
	switch v := value.(type) {
	case string:
		text := strings.TrimSpace(v)
		if text == "" || config.Referencing(text) {
			return
		}
		if redact.Holds(text) || name != "" && credentialName.MatchString(name) && len(text) >= 8 {
			visit(path, v)
		}
	case map[string]any:
		for _, key := range slices.Sorted(maps.Keys(v)) {
			walk(v[key], append(path, key), key, visit)
		}
	case []any:
		for i, item := range v {
			walk(item, append(path, strconv.Itoa(i+1)), name, visit)
		}
	case []string:
		for i, item := range v {
			walk(item, append(path, strconv.Itoa(i+1)), name, visit)
		}
	}
}

// Name of the variable a key written in the setting moves to: the first variable that sets the setting for a key that is its whole value,
// else ICEBATH and the key of the setting and the names leading to it, in capitals
func variable(setting config.Setting, path []string) string {
	if len(path) == 0 && len(setting.Env) > 0 && config.EnvName(setting.Env[0]) {
		return setting.Env[0]
	}
	words := strings.FieldsFunc(strings.ToUpper(strings.Join(append([]string{setting.Key}, path...), "_")), func(r rune) bool {
		return !(r >= 'A' && r <= 'Z' || r >= '0' && r <= '9')
	})
	return "ICEBATH_" + strings.Join(words, "_")
}

// Moves the key into the .env of the profile, or of every profile for a setting they share, then has the setting name the variable in its
// place: a key that is the whole value of a setting a variable sets is left to that variable and taken out of the file
func move(cfg *config.Config, w written, name string, global bool) (string, error) {
	targets := []*config.Config{cfg}
	if global {
		names, err := profile.Names(cfg)
		if err != nil {
			return "", err
		}
		targets = nil
		for _, profile := range names {
			targets = append(targets, cfg.In(profile))
		}
	}
	for _, target := range targets {
		if err := target.SaveEnv(name, w.text); err != nil {
			return "", err
		}
	}
	if len(w.path) == 0 && len(w.setting.Env) > 0 && name == w.setting.Env[0] {
		if err := cfg.Set(w.setting.Key, nil); err != nil {
			return "", err
		}
		return fmt.Sprintf("The key is in the .env as %s now, which sets %s.", name, w.setting.Title), nil
	}
	if err := cfg.Set(w.setting.Key, replaced(cfg.Written(w.setting.Key), w.path, "${"+name+"}")); err != nil {
		return "", err
	}
	return fmt.Sprintf("The key is now in the .env as %s, and %s references it.", name, w.setting.Title), nil
}

// The value with the text at the names given replaced, everything else as it was
func replaced(value any, path []string, with string) any {
	if len(path) == 0 {
		return with
	}
	switch v := value.(type) {
	case map[string]any:
		out := maps.Clone(v)
		out[path[0]] = replaced(v[path[0]], path[1:], with)
		return out
	case []any:
		if i, err := strconv.Atoi(path[0]); err == nil && i >= 1 && i <= len(v) {
			out := slices.Clone(v)
			out[i-1] = replaced(v[i-1], path[1:], with)
			return out
		}
	case []string:
		if i, err := strconv.Atoi(path[0]); err == nil && i >= 1 && i <= len(v) {
			out := slices.Clone(v)
			out[i-1] = with
			return out
		}
	}
	return value
}
