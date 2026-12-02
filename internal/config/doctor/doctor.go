package doctor

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/doctor"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
)

type checks struct{}

// Registers the checks of the settings: the config files, the keys they hold and the .env of the profile
func Register(host *doctor.Doctor) {
	host.Register(checks{})
}

func (checks) Checks(*config.Config) []doctor.Check {
	return []doctor.Check{
		{Name: "config.backend", Title: "Where settings are kept", Area: doctor.AreaSettings, Order: 10, Run: backend},
		{Name: "config.files", Title: "Config files", Area: doctor.AreaSettings, Order: 20, Run: files},
		{Name: "config.keys", Title: "Settings", Area: doctor.AreaSettings, Order: 30, Run: keys},
		{Name: "config.env", Title: "Keys file", Area: doctor.AreaSettings, Order: 40, Run: env},
		{Name: "config.pins", Title: "Administrator's settings", Area: doctor.AreaSettings, Order: 50, Run: pins},
		{Name: "config.shadowed", Title: "Settings that don't take", Area: doctor.AreaSettings, Order: 60, Run: shadowed},
	}
}

// Whether the settings of the profile can be read where they are kept: the backend the variable names, and Remote Config when it is
// that
func backend(_ context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	name, err := cfg.Backend()
	if err != nil {
		return []doctor.Finding{{Status: doctor.Fail, Text: "The variable naming where settings are kept names nothing icebath knows",
			Detail: doctor.Said(err), Fix: "Set " + config.BackendEnv + " to file or remote, or take it out of the environment.", Key: "variable"}}, nil
	}
	if err := cfg.Usable(cfg.Profile()); err != nil && name == "remote" {
		return []doctor.Finding{{Status: doctor.Fail, Text: "Remote Config can't serve the settings of this profile", Detail: doctor.Said(err),
			Fix: "Check the address and the credentials of Remote Config in the environment, and that the service answers.", Key: "remote"}}, nil
	}
	if name == "remote" {
		return []doctor.Finding{{Status: doctor.Good, Text: "The settings come from Remote Config", Detail: cfg.RemoteState()}}, nil
	}
	return nil, nil
}

// A config file of one scope, as the checks name it
type scope struct {
	path   string
	global bool
	title  string
}

// The config files of the profile: the one every profile shares, and its own when its settings are kept in a file
func scopes(cfg *config.Config) []scope {
	shared, own := cfg.Files()
	out := []scope{{path: shared, global: true, title: "The config.yaml every profile shares"}}
	if own != "" {
		out = append(out, scope{path: own, title: "The config.yaml of profile " + cfg.Profile()})
	}
	return out
}

// Whether each config file reads and parses; one that does not is repaired with the newest copy of it that did, the broken one kept
func files(_ context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	var out []doctor.Finding
	for _, file := range scopes(cfg) {
		data, err := os.ReadFile(file.path)
		switch {
		case errors.Is(err, fs.ErrNotExist):
			continue
		case err != nil:
			out = append(out, doctor.Finding{Status: doctor.Fail, Text: file.title + " can't be read", Detail: doctor.Said(err),
				Fix: "Give the user icebath runs as the right to read and write " + file.path + ".", Key: "unreadable:" + file.path})
			continue
		}
		problem := config.Problem(data)
		if problem == nil {
			continue
		}
		finding := doctor.Finding{Status: doctor.Fail, Text: file.title + " does not parse", Detail: doctor.Said(problem),
			Fix: "Fix " + file.path + ". icebath reads the last copy that parsed until then.", Key: "broken:" + file.path}
		if good := goodCopy(file.path); good != "" {
			path := file.path
			finding.Fix = "Fix " + path + " by hand, or let the doctor put back the last copy that parsed. icebath reads that copy until then."
			finding.Repair = func(context.Context) (string, error) { return restore(path, good) }
		}
		out = append(out, finding)
	}
	if len(out) == 0 {
		out = append(out, doctor.Finding{Status: doctor.Good, Text: "The config files read and parse"})
	}
	return out, nil
}

// Newest copy of a config file that parses, empty when there is none
func goodCopy(path string) string {
	for _, copied := range config.Backups(path, config.Good) {
		if data, err := os.ReadFile(copied); err == nil && config.Problem(data) == nil {
			return copied
		}
	}
	return ""
}

// Puts the good copy in place of the broken file, keeping a copy of the broken one for the person to compare
func restore(path, good string) (string, error) {
	data, err := os.ReadFile(good)
	if err != nil {
		return "", err
	}
	kept := config.Backup(path, config.Corrupt, config.BackupKeep)
	if err := fsx.Replace(path, data, 0o600); err != nil {
		return "", err
	}
	said := "Put back " + filepath.Base(good) + " as " + path
	if kept != "" {
		said += ", the broken file kept as " + kept
	}
	return said, nil
}

// Keys of the config files no setting reads, kept in the file that never reads them, or holding a value their setting does not take.
// Each is repaired: a key no setting reads is taken out, one in the wrong file moved to the right one, a value not taken put back to the
// default
func keys(_ context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	var out []doctor.Finding
	for _, file := range scopes(cfg) {
		walk(cfg, cfg.Held(file.global), "", func(key string, value any) {
			out = append(out, judged(cfg, file, key, value)...)
		})
	}
	if len(out) == 0 {
		out = append(out, doctor.Finding{Status: doctor.Good, Text: "Every key of the config files is a setting that takes its value"})
	}
	return out, nil
}

// Calls see on every key of the tree that is a setting, inside a table setting, or no setting at all, going into the sections it names
func walk(cfg *config.Config, tree map[string]any, prefix string, see func(key string, value any)) {
	names := make([]string, 0, len(tree))
	for name := range tree {
		names = append(names, name)
	}
	slices.Sort(names)
	for _, name := range names {
		key, value := prefix+name, tree[name]
		if _, _, ok := cfg.Setting(key); ok {
			see(key, value)
			continue
		}
		if _, _, ok := cfg.Under(key); ok {
			continue
		}
		if child, mapping := value.(map[string]any); mapping {
			if _, ok := cfg.Section(key); ok {
				walk(cfg, child, key+".", see)
				continue
			}
		}
		see(key, value)
	}
}

// What is wrong with one key of a file, nothing for a setting in its own file that takes its value
func judged(cfg *config.Config, file scope, key string, value any) []doctor.Finding {
	name, ref := "config.yaml of "+cfg.Profile(), key+"@profile"
	if file.global {
		name, ref = "the shared config.yaml", key+"@shared"
	}
	_, setting, known := cfg.Setting(key)
	switch {
	case !known:
		return []doctor.Finding{{Status: doctor.Warn, Text: name + " holds " + key + ", which is not a setting", Key: "stray:" + ref,
			Fix: "Take " + key + " out of " + file.path + ", or correct its name. /settings lists every setting.",
			Repair: func(context.Context) (string, error) {
				return "Took " + key + " out of " + file.path, cfg.Drop(file.global, key)
			}}}
	case cfg.Global(key) != file.global:
		where := "the config.yaml of each profile"
		if cfg.Global(key) {
			where = "the config.yaml every profile shares"
		}
		return []doctor.Finding{{Status: doctor.Warn, Text: name + " holds " + key + ", which is read from " + where + " alone",
			Key: "misplaced:" + ref, Fix: "Move " + key + " from " + file.path + " to " + where + ".",
			Repair: func(context.Context) (string, error) {
				if !cfg.Holds(key) {
					if err := cfg.Set(key, value); err != nil {
						return "", err
					}
				}
				return "Moved " + key + " to " + where, cfg.Drop(file.global, key)
			}}}
	}
	checked, err := setting.Check(value)
	if err == nil {
		err = cfg.Refused(key, checked)
	}
	if err == nil {
		return nil
	}
	return []doctor.Finding{{Status: doctor.Warn, Text: setting.Title + " holds a value it does not take", Detail: key + ": " + doctor.Said(err),
		Key: "refused:" + ref, Fix: "Change " + key + " in /settings, or let the doctor put its default back.",
		Repair: func(context.Context) (string, error) {
			return fmt.Sprintf("Put the default of %s back", key), cfg.Drop(file.global, key)
		}}}
}

// Whether the .env of the profile reads, and its lines that set nothing, such as one missing its =
func env(_ context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	path := cfg.EnvPath()
	data, err := os.ReadFile(path)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return nil, nil
	case err != nil:
		return []doctor.Finding{{Status: doctor.Fail, Text: "The keys file of the profile can't be read", Detail: doctor.Said(err),
			Fix: "Give the user icebath runs as the right to read and write " + path + ".", Key: "unreadable"}}, nil
	}
	var out []doctor.Finding
	scanner := bufio.NewScanner(bytes.NewReader(bytes.TrimPrefix(data, []byte("\xef\xbb\xbf"))))
	scanner.Buffer(make([]byte, 64*1024), 1<<20)
	for n := 1; scanner.Scan(); n++ {
		line := strings.TrimSpace(strings.TrimSuffix(scanner.Text(), "\r"))
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		line = strings.TrimSpace(strings.TrimPrefix(line, "export "))
		if name, _, ok := strings.Cut(line, "="); !ok || strings.TrimSpace(name) == "" || strings.ContainsAny(strings.TrimSpace(name), " \t") {
			out = append(out, doctor.Finding{Status: doctor.Warn, Text: fmt.Sprintf("Line %d of the keys file sets nothing", n),
				Detail: path, Fix: fmt.Sprintf("Write line %d of %s as NAME=value, or take it out.", n, path), Key: fmt.Sprintf("line:%d", n)})
		}
	}
	if err := scanner.Err(); err != nil {
		out = append(out, doctor.Finding{Status: doctor.Fail, Text: "The keys file of the profile does not read to its end",
			Detail: doctor.Said(err), Fix: "Split the long line of " + path + ", or take it out.", Key: "long"})
	}
	return out, nil
}

// Values the administrator pins, or a system such as NixOS declares, that no setting takes, which icebath ignores
func pins(_ context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	var out []doctor.Finding
	pinner, fix := "The administrator's settings", func(key string) string {
		return "Ask whoever manages this computer to correct " + key + " in the administrator's config.yaml."
	}
	if declarer, ok := cfg.Declarer(); ok {
		pinner, fix = declarer.By+"'s settings", func(key string) string {
			return declared(declarer, "Correct "+key)
		}
	}
	walk(cfg, cfg.Pins(), "", func(key string, value any) {
		_, setting, known := cfg.Setting(key)
		if !known {
			out = append(out, doctor.Finding{Status: doctor.Warn, Text: pinner + " pin " + key + ", which is not a setting", Fix: fix(key),
				Key: "stray:" + key})
			return
		}
		if _, err := setting.Check(value); err != nil {
			out = append(out, doctor.Finding{Status: doctor.Warn, Text: pinner + " pin a value " + setting.Title + " does not take",
				Detail: key + ": " + doctor.Said(err), Fix: fix(key), Key: "refused:" + key})
		}
	})
	return out, nil
}

// What a person does about a value a system declares: the change, where it is declared, and the command that puts it in place
func declared(declarer config.Declarer, change string) string {
	words := change
	if declarer.Settings != "" {
		words += " in " + declarer.Settings
	}
	words += " of your " + declarer.By + " configuration"
	if declarer.Apply != "" {
		words += ", then run " + declarer.Apply
	}
	return words + "."
}

// Values the profile's own settings or those every profile shares hold under a key the administrator pins or a system declares: a change
// a person made that never takes, as the pin wins over it. Repair takes the value out of the file that holds it
func shadowed(_ context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	var out []doctor.Finding
	by := "the administrator"
	declarer, isDeclared := cfg.Declarer()
	if isDeclared {
		by = declarer.By
	}
	for _, key := range cfg.ManagedKeys() {
		if !cfg.Holds(key) {
			continue
		}
		global := cfg.Global(key)
		where, _ := cfg.Destination(key)
		fix := "Take " + key + " out of " + where + ", since " + by + " decides it."
		if isDeclared {
			fix = "Take " + key + " out of " + where + ". " + declared(declarer, "Change it")
		}
		out = append(out, doctor.Finding{Status: doctor.Warn, Text: "Your settings hold " + key + ", which " + by + " decides, so your value " +
			"is not used", Detail: where, Key: "held:" + key, Fix: fix,
			Repair: func(context.Context) (string, error) {
				if err := cfg.Drop(global, key); err != nil {
					return "", err
				}
				return "Took " + key + " out of " + where + ".", nil
			}})
	}
	return out, nil
}
