package security

import (
	"cmp"
	"context"
	"errors"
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
	"github.com/nickheyer/icebath/v2/internal/config/credential"
	"github.com/nickheyer/icebath/v2/internal/profile"
	"github.com/nickheyer/icebath/v2/internal/profile/home"
	"github.com/nickheyer/icebath/v2/internal/security"
	"github.com/nickheyer/icebath/v2/internal/tools/redact"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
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
				"The files that hold keys stay yours alone.", home.ModeVariable, home.Octal(settled.Mode), strings.ToLower(reach.Subject()),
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

// A key the settings file holds as it is: the setting it is in, the names inside the setting's value that lead to it (an item of a list by
// its number from 0) and how a person reads them, its key as the settings keep it, its text (a number as its digits), and whether a
// setting or field declares a secret there
type written struct {
	section  config.Section
	setting  config.Setting
	path     []string
	words    []string
	key      string
	text     string
	declared bool
}

// Names of entries whose values are credentials, such as headers that carry a key
var credentialName = regexp.MustCompile(`(?i)^(?:authorization|proxy-authorization|x-api-key|api-key|apikey|x-auth-token|x-access-token|` +
	`.*(?:token|secret|password|passwd|api[_-]?key))$`)

// Keys the settings files hold as they are rather than as a reference to a variable. A key in a setting or field that declares a secret is
// still copied into backups and profile copies; a key anywhere else is also shown on screens and in exports, and read by the agent's
// tools. Each one icebath moves into the .env through Hold and references, and a copy a variable of the setting stands over is taken out
func keys(_ context.Context, cfg *config.Config) ([]security.Finding, error) {
	scopes := map[bool]map[string]any{false: cfg.Held(false), true: cfg.Held(true)}
	var out []security.Finding
	for _, section := range cfg.Sections() {
		for _, setting := range section.Settings {
			held := config.Dig(scopes[cfg.Global(setting.Key)], setting.Key)
			if held == nil {
				continue
			}
			source, decides := cfg.Source(setting)
			leaves(held, nil, nil, "", func(path, words []string, name string, value any) {
				if w, ok := standing(setting, path, name, value); ok {
					w.section, w.words = section, slices.Clone(words)
					out = append(out, report(cfg, w, source, decides))
				}
			})
		}
	}
	return out, nil
}

// The key the value at the path inside the setting is, false for a value that holds none: no text or number, blank, a reference to a
// variable, a masked copy of a key, a secret icebath keeps itself such as a sign-in token, or a value no declaration marks a secret that
// neither looks like a key nor stands under a name of one
func standing(setting config.Setting, path []string, name string, value any) (written, bool) {
	text, ok := literal(value)
	trimmed := strings.TrimSpace(text)
	if !ok || trimmed == "" || config.Referencing(trimmed) {
		return written{}, false
	}
	key := setting.Key
	for _, part := range path {
		key += "." + config.Escape(part)
	}
	declared, secret := declaration(setting, path)
	_, isText := value.(string)
	switch {
	case credential.Masked(trimmed, !credential.Password(key)):
		return written{}, false
	case secret && (setting.Internal || declared.Internal):
		return written{}, false
	case !secret && !(isText && (redact.Holds(trimmed) || name != "" && credentialName.MatchString(name) && len(trimmed) >= 8)):
		return written{}, false
	}
	return written{setting: setting, path: slices.Clone(path), key: key, text: text, declared: secret}, true
}

// The setting or field that declares a secret at the part the path inside the setting names or above it, false when none does
func declaration(setting config.Setting, path []string) (config.Setting, bool) {
	if setting.Secret {
		return setting, true
	}
	inside := ""
	for i, part := range path {
		if i > 0 {
			inside += "."
		}
		inside += config.Escape(part)
		if declared, ok := setting.Part(inside); ok && declared.Secret {
			return declared, true
		}
	}
	return config.Setting{}, false
}

// Text a key is written as in the settings: text as it is, a number as its digits. false for any other value
func literal(value any) (string, bool) {
	switch value.(type) {
	case string, int, int8, int16, int32, int64, uint, uint8, uint16, uint32, uint64, float32, float64:
		return cast.ToString(value), true
	}
	return "", false
}

// The finding of a key the audit found, with what puts it right: the key moved into the .env through the settings of a profile that reads
// the copy in the file, or the copy taken out when no profile reads it, as a variable of the setting stands over it
func report(cfg *config.Config, w written, source config.Source, decides string) security.Finding {
	where := w.setting.Title + " of " + w.section.Title
	if len(w.words) > 0 {
		where = strings.Join(w.words, " ") + " in " + where
	}
	place, carried := "config.yaml", "config.yaml is copied into backups and profile copies"
	if destination, err := cfg.Destination(w.key); err == nil && filepath.Base(destination) != "config.yaml" {
		place = "the " + destination
		carried = strs.Capital(place) + " reach every computer that uses them"
	}
	out := security.Finding{Key: w.key, Severity: security.Medium,
		Title: "A key is stored in " + where + ", which is not a secret setting",
		About: "Non-secret settings are shown on screens and in /settings, included in exports and backups, and readable by the agent's " +
			"tools, so a key written there is seen by more than you."}
	if w.declared {
		out.Severity = security.Low
		out.Title = "The key of " + where + " is kept in " + place
		out.About = carried + ", and the keys file is where keys belong."
	}
	via := cfg
	if source == config.FromEnvironment {
		out.About += " " + decides + " sets " + w.setting.Title + " for this profile, so it never reads the copy in " + place + "."
		readers := reading(cfg, w.setting)
		if len(readers) == 0 {
			out.Fix = "Take the key out of " + place + "."
			if locked := cfg.Lock(w.key); locked != nil {
				out.Fix += " " + locked.Reason()
				return out
			}
			out.Repairs = "Takes the key out of " + place + ", where " + decides + " stands over it."
			out.Repair = func(context.Context) (string, error) {
				return drop(cfg, w, place, decides)
			}
			return out
		}
		if len(readers) == 1 {
			out.About += " The profile " + readers[0] + " reads it there."
		} else {
			out.About += " The profiles " + strs.And(readers) + " read it there."
		}
		via = cfg.In(readers[0])
	}
	// The variable Hold keeps the key in: the first one of a whole setting that names any, else the one credential.Variable derives
	reads := len(w.path) == 0 && len(w.setting.Env) > 0 && config.EnvName(w.setting.Env[0])
	name := credential.Variable(via.Key(w.key))
	if reads {
		name = w.setting.Env[0]
	}
	into := "the profile's .env"
	switch global := via.Global(w.key); {
	case global && reads:
		into = "the .env of every profile that reads it from " + place
	case global:
		into = "every profile's .env"
	}
	if reads {
		out.Fix = "Move the key to " + into + " as " + name + ", which sets " + w.setting.Title + ", and take it out of " + place + "."
		out.Repairs = "Moves the key into " + into + " as " + name + " and takes it out of " + place + "."
	} else {
		out.Fix = "Move the key to " + into + " as " + name + ", and put ${" + name + "} in its place."
		out.Repairs = "Moves the key into " + into + " as " + name + " and makes the setting reference it."
	}
	if locked := via.Lock(w.key); locked != nil {
		out.Fix += " " + locked.Reason()
		out.Repairs = ""
		return out
	}
	out.Repair = func(context.Context) (string, error) {
		return move(via, w, place)
	}
	return out
}

// Profiles other than the one of the settings that read the setting from the file every profile shares, as no variable of the setting is
// set for them. None for a setting each profile keeps its own of
func reading(cfg *config.Config, setting config.Setting) []string {
	if !cfg.Global(setting.Key) {
		return nil
	}
	var out []string
	for _, name := range cfg.Profiles() {
		if name == cfg.Profile() {
			continue
		}
		if source, _ := cfg.In(name).Source(setting); source != config.FromEnvironment {
			out = append(out, name)
		}
	}
	return out
}

// Calls the visit for every value inside the value that is no list or table, with the names inside the value that lead to it (an item of a
// list by its number from 0), the same names as a person reads them (an item of a list as item and its place from 1), and the last name
// among them that is no item of a list
func leaves(value any, path, words []string, name string, visit func(path, words []string, name string, value any)) {
	switch v := value.(type) {
	case map[string]any:
		for _, key := range slices.Sorted(maps.Keys(v)) {
			leaves(v[key], append(slices.Clip(path), key), append(slices.Clip(words), key), key, visit)
		}
	case []any:
		for i, item := range v {
			leaves(item, append(slices.Clip(path), strconv.Itoa(i)), append(slices.Clip(words), "item "+strconv.Itoa(i+1)), name, visit)
		}
	case []string:
		for i, item := range v {
			leaves(item, append(slices.Clip(path), strconv.Itoa(i)), append(slices.Clip(words), "item "+strconv.Itoa(i+1)), name, visit)
		}
	default:
		visit(path, words, name, v)
	}
}

// Moves the key into the .env through Hold, with the settings of a profile that reads the copy in the file, then writes what the setting
// keeps in its place, as long as the file still holds the key the audit found. Every .env Hold wrote is put back when that write fails
func move(via *config.Config, w written, place string) (string, error) {
	before := dotenvs(via, w.key)
	held, err := via.Hold(w.key, w.text)
	if err != nil {
		return "", err
	}
	if err := replace(via, w, held.Kept); err != nil {
		return "", errors.Join(err, restore(via, held, before))
	}
	said := fmt.Sprintf("The key is in %s as %s, and %s reads it as ${%s}.", envs(via, held.Profiles), held.Variable, w.key, held.Variable)
	if held.Kept == nil {
		said = fmt.Sprintf("The key is in %s as %s, which sets %s, and %s no longer holds it.", envs(via, held.Profiles), held.Variable,
			w.setting.Title, place)
	}
	// What the .env could not keep of the key is said with it, as the key saved is not quite the one the file held
	if warning := strings.TrimSpace(held.Warning); warning != "" {
		said += "\n" + warning
	}
	return said, nil
}

// Takes the copy of the key out of the file, which no profile reads as a variable of the setting stands over it
func drop(cfg *config.Config, w written, place, decides string) (string, error) {
	if err := replace(cfg, w, nil); err != nil {
		return "", err
	}
	return "The key is out of " + place + ", and " + decides + " still sets " + w.setting.Title + ".", nil
}

// Writes the value in place of the key the audit found, nil taking it out, in one write of the file that holds it: refused, with nothing
// written, when the file holds anything else there now
func replace(cfg *config.Config, w written, with any) error {
	return cfg.Edit(w.key, func(held any) (any, error) {
		if text, ok := literal(held); !ok || text != w.text {
			return nil, fmt.Errorf("%s changed after the audit looked at it, so it was left as it is. Run the audit again.", w.key)
		}
		return with, nil
	})
}

// What the .env of each profile a Hold of the key may write to holds before it, by profile
func dotenvs(cfg *config.Config, key string) map[string]map[string]string {
	names := []string{cfg.Profile()}
	if cfg.Global(key) {
		names = cfg.Profiles()
	}
	out := make(map[string]map[string]string, len(names))
	for _, name := range names {
		out[name] = maps.Clone(of(cfg, name).Dotenv())
	}
	return out
}

// Puts the variable Hold wrote back as the .env of each profile held it before, the last one written first: taken out of a .env that did
// not hold it
func restore(cfg *config.Config, held config.Held, before map[string]map[string]string) error {
	if held.Variable == "" {
		return nil
	}
	var errs []error
	for _, name := range slices.Backward(held.Profiles) {
		was, had := before[name][held.Variable]
		errs = append(errs, of(cfg, name).RestoreEnv(held.Variable, was, had))
	}
	return errors.Join(errs...)
}

// The .env a key is kept in, as a person reads it: the path of the one profile's, or the .env of each profile named
func envs(cfg *config.Config, profiles []string) string {
	if len(profiles) == 1 {
		return filepath.Clean(of(cfg, profiles[0]).EnvPath())
	}
	return "the .env of the profiles " + strs.And(profiles)
}

// Settings of the profile with the name: these themselves for their own profile, so what a session laid over them counts as Hold counts it
func of(cfg *config.Config, name string) *config.Config {
	if name == cfg.Profile() {
		return cfg
	}
	return cfg.In(name)
}
