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
	"sync"

	"github.com/spf13/cast"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/config/credential"
	"github.com/lotekrelay/icebath/v2/internal/profile"
	"github.com/lotekrelay/icebath/v2/internal/profile/home"
	"github.com/lotekrelay/icebath/v2/internal/security"
	"github.com/lotekrelay/icebath/v2/internal/tools/redact"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

type checks struct{}

// Register registers security checks for directory permissions, secret files, plaintext keys, cleartext endpoints, and managed settings.
func Register(host *security.Security) {
	host.Register(checks{})
}

func (checks) Checks(*config.Config) []security.Check {
	return []security.Check{
		{Name: "config.folder", Title: "icebath directory", Global: true, Run: folder},
		{Name: "config.permissions", Title: "Credential files", Run: files},
		{Name: "config.secrets", Title: "Keys in config files", Run: keys},
		{Name: "config.addresses", Title: "Unencrypted endpoints", Run: addresses},
		{Name: "config.managed", Title: "Managed settings", Global: true, Run: managed},
	}
}

// addresses reports settings configured with plain HTTP or WebSocket URLs to remote hosts.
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
			// Show the written reference (such as ${NAME}) rather than the expanded secret value.
			address := cmp.Or(strings.TrimSpace(cast.ToString(cfg.Written(setting.Key))), value)
			finding := security.Finding{Key: setting.Key, Severity: security.Medium,
				Title: section.Title + " is reached unencrypted at " + security.Shown(address),
				About: fmt.Sprintf("%s in %s uses plain HTTP or WebSocket to a remote host, exposing traffic to network eavesdropping.",
					setting.Title, section.Title),
				Fix: fmt.Sprintf("Use an https:// or wss:// URL for %s in %s, or tunnel over SSH via 127.0.0.1.",
					setting.Title, section.Title)}
			if keyed {
				finding.Severity = security.High
				finding.About = fmt.Sprintf("%s in %s uses plain HTTP or WebSocket to a remote host, exposing its API key and traffic to network eavesdropping.",
					setting.Title, section.Title)
			}
			out = append(out, finding)
		}
	}
	return out, nil
}

// folder checks whether other users can access the icebath home directory or replace it via its parent directory.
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
		// Respect explicit ICEBATH_HOME_MODE requests rather than offering an automated chmod repair.
		out = append(out, security.Finding{Key: "open", Severity: security.Medium, Title: "Others can " + reach.Said() + " the icebath directory " +
			"due to " + home.ModeVariable,
			About: fmt.Sprintf("%s is %s, so %s can %s %s and its subdirectories, which store all profiles' settings, keys, sessions, and memory. "+
				"Credential files remain accessible only to you.", home.ModeVariable, home.Octal(settled.Mode), strings.ToLower(reach.Subject()),
				reach.Said(), dir),
			Fix: "Unset " + home.ModeVariable + ", set it to 0700, or use 0711 to allow traversal without directory listing."})
	case reach.Open():
		out = append(out, security.Finding{Key: "open", Severity: security.High, Title: "Others can " + reach.Said() + " the icebath directory",
			About: fmt.Sprintf("%s can %s %s, which stores all profiles' settings, keys, sessions, and memory.", reach.Subject(),
				reach.Said(), dir),
			Fix:     "Restrict " + dir + " to your user account only.",
			Repairs: "Restricts " + dir + " and its contents to your user account.",
			Repair: func(context.Context) (string, error) {
				if err := security.Private(dir); err != nil {
					return "", err
				}
				return "Restricted " + dir + " to your user account.", nil
			}})
	}
	above, err := security.Replaceable(dir)
	if err != nil {
		return nil, err
	}
	if above != "" {
		finding := security.Finding{Key: "above", Severity: security.High, Title: "Others can replace the icebath directory",
			About: fmt.Sprintf("Others can modify %s, the parent directory of %s, and swap in their own settings, "+
				"such as commands executed as your user.", above, dir),
			Fix: "Restrict write access on " + above + " to your user account, or move the icebath directory with ICEBATH_HOME."}
		if security.Owned(above) {
			finding.Repairs = "Removes write access on " + above + " for all other users."
			finding.Repair = func(context.Context) (string, error) {
				if err := security.Unwritable(above); err != nil {
					return "", err
				}
				return "Removed write access on " + above + " for other users.", nil
			}
		}
		out = append(out, finding)
	}
	return out, nil
}

// files checks permissions on profile directories, config files, and .env files.
// On Unix, findings behind a locked-down icebath directory are reported at Low severity as defense-in-depth hygiene.
func files(_ context.Context, cfg *config.Config) ([]security.Finding, error) {
	home, err := security.Others(cfg.Dir())
	if err != nil {
		return nil, err
	}
	closed := runtime.GOOS != "windows" && !home.Open()
	shared, own := cfg.Files()
	dir := cfg.ProfileDir(cfg.Profile())
	paths := []struct{ key, path, what string }{
		{"profile", dir, "the " + cfg.Profile() + " profile directory"},
		{"settings", own, "the " + cfg.Profile() + " profile settings"},
		{"env", cfg.EnvPath(), "the " + cfg.Profile() + " profile keys"},
		{"op-env", filepath.Join(dir, ".op.env"), "the 1Password environment variables for profile " + cfg.Profile()},
		{"shared", shared, "the shared settings"},
		{"program-env", config.ProjectEnvPath(), "the shared project environment variables"},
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
			About:   fmt.Sprintf("%s can %s %s (%s).", reach.Subject(), reach.Said(), p.path, p.what),
			Fix:     "Restrict read and write access on " + p.path + " to your user account.",
			Repairs: "Restricts read and write access on " + p.path + " to your user account."}
		if closed {
			finding.Severity = security.Low
			finding.About += " The icebath directory currently blocks access, so this only applies if the file is copied or directory permissions are relaxed."
		}
		path := p.path
		finding.Repair = func(context.Context) (string, error) {
			if err := security.Private(path); err != nil {
				return "", err
			}
			return "Restricted access on " + path + " to your user account.", nil
		}
		out = append(out, finding)
	}
	return out, nil
}

// written describes a literal secret value discovered inside a config file.
type written struct {
	section  config.Section
	setting  config.Setting
	path     []string
	words    []string
	key      string
	text     string
	declared bool
}

// credentialName matches map keys and header names commonly holding credentials.
var credentialName = sync.OnceValue(func() *regexp.Regexp {
	return regexp.MustCompile(`(?i)^(?:authorization|proxy-authorization|x-api-key|api-key|apikey|x-auth-token|x-access-token|` +
		`.*(?:token|secret|password|passwd|api[_-]?key))$`)
})

// keys scans config files for literal secrets instead of ${VAR} references and offers to migrate them to .env.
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

// standing checks whether value at path inside setting is a literal secret that should be moved to .env.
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
	case !secret && !(isText && (redact.Holds(trimmed) || name != "" && credentialName().MatchString(name) && len(trimmed) >= 8)):
		return written{}, false
	}
	return written{setting: setting, path: slices.Clone(path), key: key, text: text, declared: secret}, true
}

// declaration finds the setting or nested field declaring Secret for path, or false if none does.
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

// literal formats a string or numeric scalar as text, returning false for other types.
func literal(value any) (string, bool) {
	switch value.(type) {
	case string, int, int8, int16, int32, int64, uint, uint8, uint16, uint32, uint64, float32, float64:
		return cast.ToString(value), true
	}
	return "", false
}

// report builds a security finding and automated .env migration (or removal if overridden) for a literal secret.
func report(cfg *config.Config, w written, source config.Source, decides string) security.Finding {
	where := w.setting.Title + " in " + w.section.Title
	if len(w.words) > 0 {
		where = strings.Join(w.words, " ") + " in " + where
	}
	place, carried := "config.yaml", "config.yaml is included in backups and profile copies"
	if destination, err := cfg.Destination(w.key); err == nil && filepath.Base(destination) != "config.yaml" {
		place = destination
		carried = strs.Capital(place) + " syncs across machines using it"
	}
	out := security.Finding{Key: w.key, Severity: security.Medium,
		Title: "A key is stored in " + where + ", which is not a secret setting",
		About: "Settings that are not secret are shown unmasked by /settings and every icebath client, are included in exports and " +
			"backups, and can be read by agent tools."}
	if w.declared {
		out.Severity = security.Low
		out.Title = "The key for " + where + " is stored in " + place
		out.About = carried + ", so keys belong in the keys file."
	}
	via := cfg
	// A launch variable overrides the copy only while it is set, and the copy applies again once the variable is removed.
	if source == config.FromEnvironment && !config.LaunchOnly(decides) {
		out.About += " " + decides + " overrides " + w.setting.Title + " for this profile, so the copy in " + place + " is unused."
		readers := reading(cfg, w.setting)
		if len(readers) == 0 {
			out.Fix = "Remove the key from " + place + "."
			if locked := cfg.Lock(w.key); locked != nil {
				out.Fix += " " + locked.Reason()
				return out
			}
			out.Repairs = "Removes the unused key from " + place + " (overridden by " + decides + ")."
			out.Repair = func(context.Context) (string, error) {
				return drop(cfg, w, place, decides)
			}
			return out
		}
		if len(readers) == 1 {
			out.About += " Profile " + readers[0] + " still reads it."
		} else {
			out.About += " Profiles " + strs.And(readers) + " still read it."
		}
		via = cfg.In(readers[0])
	}
	// A whole setting with a declared env variable uses that variable, and every other one derives one with credential.Variable.
	// A launch variable is never written to a keys file, so the setting it names gets a variable of its own, as Hold gives it.
	reads := len(w.path) == 0 && len(w.setting.Env) > 0 && config.EnvName(w.setting.Env[0]) && !config.LaunchOnly(w.setting.Env[0])
	name := credential.Variable(via.Key(w.key))
	if reads {
		name = w.setting.Env[0]
	}
	into := "the profile's .env"
	switch global := via.Global(w.key); {
	case global && reads:
		into = "the .env of each profile reading it from " + place
	case global:
		into = "every profile's .env"
	}
	if reads {
		out.Fix = "Move the key to " + into + " as " + name + " (which sets " + w.setting.Title + ") and remove it from " + place + "."
		out.Repairs = "Moves the key into " + into + " as " + name + " and removes it from " + place + "."
	} else {
		out.Fix = "Move the key to " + into + " as " + name + " and replace it with ${" + name + "}."
		out.Repairs = "Moves the key into " + into + " as " + name + " and replaces it with a variable reference."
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

// reading returns other profiles that read the shared setting rather than overriding it via an environment variable.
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

// leaves traverses nested maps and slices, invoking visit for each scalar leaf with both raw paths and 1-based item labels.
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

// move extracts a literal secret into .env via Hold and replaces the config entry, rolling back .env on config write failure.
func move(via *config.Config, w written, place string) (string, error) {
	before := dotenvs(via, w.key)
	held, err := via.Hold(w.key, w.text)
	if err != nil {
		return "", err
	}
	if err := replace(via, w, held.Kept); err != nil {
		return "", errors.Join(err, restore(via, held, before))
	}
	said := fmt.Sprintf("Saved key in %s as %s, and %s references ${%s} in its place.", envs(via, held.Profiles), held.Variable, w.key,
		held.Variable)
	if held.Kept == nil {
		said = fmt.Sprintf("Saved key in %s as %s (for %s) and removed it from %s.", envs(via, held.Profiles), held.Variable,
			w.setting.Title, place)
	}
	// Include any character-sanitization warning emitted when writing .env.
	if warning := strings.TrimSpace(held.Warning); warning != "" {
		said += "\n" + warning
	}
	return said, nil
}

// drop removes a literal key from the config file when an environment variable already overrides it.
func drop(cfg *config.Config, w written, place, decides string) (string, error) {
	if err := replace(cfg, w, nil); err != nil {
		return "", err
	}
	return "Removed the key from " + place + ", and " + decides + " still sets " + w.setting.Title + ".", nil
}

// replace atomically updates w.key to with if its stored value still matches w.text.
func replace(cfg *config.Config, w written, with any) error {
	return cfg.Edit(w.key, func(held any) (any, error) {
		if text, ok := literal(held); !ok || text != w.text {
			return nil, fmt.Errorf("%s changed since the audit ran, so it was left unchanged. Re-run the audit.", w.key)
		}
		return with, nil
	})
}

// dotenvs snapshots the .env maps of all profiles affected by a Hold operation on key.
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

// restore reverts .env variables modified by Hold in reverse profile order.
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

// envs formats the .env destination path or profile list for repair messages.
func envs(cfg *config.Config, profiles []string) string {
	if len(profiles) == 1 {
		return filepath.Clean(of(cfg, profiles[0]).EnvPath())
	}
	return "the .env files for profiles " + strs.And(profiles)
}

// of returns cfg when name matches its profile, or the named profile's Config otherwise.
func of(cfg *config.Config, name string) *config.Config {
	if name == cfg.Profile() {
		return cfg
	}
	return cfg.In(name)
}
