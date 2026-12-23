package status

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/spf13/cast"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/security"
	"github.com/lotekrelay/icebath/v2/internal/status"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

type report struct{}

func Register(host *status.Status) {
	host.Register(report{})
}

// Sections returns the full settings status report: config sources and non-default settings grouped by section, with secrets redacted.
func (report) Sections(_ context.Context, ask status.Ask) []status.Section {
	if ask.Depth == status.Brief {
		// Even the brief report says why a profile a plugin runs elsewhere shows every key as not set.
		if away := ask.Config.Away(); away != nil {
			return []status.Section{{Name: status.Settings, Rows: []status.Row{{Label: ".env", Value: "Not read on this host", Mark: status.Warn,
				Notes: []string{away.Keys()}}}}}
		}
		return nil
	}
	cfg := ask.Config
	files := status.Row{Label: "Settings", Value: "Profile config.yaml"}
	shared, own := cfg.Files()
	if own != "" {
		files.Rows = append(files.Rows, status.Row{Label: "This profile", Value: kept(own)})
	}
	files.Rows = append(files.Rows, status.Row{Label: "Every profile", Value: kept(shared)})
	if remote := cfg.RemoteState(); remote != "" {
		files.Value = "Remote Config"
		files.Rows = append(files.Rows, status.Row{Label: "Remote Config", Value: remote})
	}
	env := status.Row{Label: ".env", Mark: status.Off}
	if away := cfg.Away(); away != nil {
		// A plugin runs this profile elsewhere, so its keys show as not set here, and the line says why.
		env = status.Row{Label: ".env", Value: "Not read on this host", Mark: status.Warn, Notes: []string{away.Keys()}}
	} else if variables := cfg.Dotenv(); len(variables) > 0 {
		env = status.Row{Label: ".env", Value: strs.Count(len(variables), "variable") + " in " + cfg.EnvPath()}
	}
	files.Rows = append(files.Rows, env)
	if system := cfg.ManagedSystem(); system != "" {
		files.Rows = append(files.Rows, status.Row{Label: "Managed by", Value: system,
			Notes: []string{"Pinned settings cannot be changed here."}})
	}
	declarer, declared := cfg.Declarer()
	if pinned := cfg.ManagedKeys(); len(pinned) > 0 {
		row := status.Row{Label: "Pinned by administrator", Value: strs.Count(len(pinned), "setting")}
		if declared {
			row.Label = "Declared by " + declarer.By
			row.Notes = []string{"Declared in " + strs.Filled(declarer.Settings, declarer.By) + "; cannot be changed here."}
		}
		files.Rows = append(files.Rows, row)
	}
	if variables := cfg.ManagedEnv(); declared && len(variables) > 0 {
		files.Rows = append(files.Rows, status.Row{Label: "Variables declared", Value: strs.Count(len(variables), "variable"),
			Notes: []string{"Declared in " + strs.Filled(declarer.Environment, declarer.By) + "; overrides all other sources."}})
	}
	changed := status.Row{Label: "Changed"}
	count := 0
	for _, section := range config.Listed(cfg.Sections()) {
		var rows []status.Row
		for _, setting := range section.Settings {
			if setting.Internal || !cfg.Shown(setting) {
				continue
			}
			source, variable := cfg.Source(setting)
			if source == config.FromDefault {
				continue
			}
			row := status.Row{Label: setting.Title, Value: shown(setting, config.Masked(setting, cfg.Written(setting.Key)))}
			if setting.Secret {
				row.Value, row.Secret = "", cfg.GetString(setting.Key)
			}
			switch source {
			case config.FromEnvironment:
				row.Notes = append(row.Notes, "env "+variable)
			case config.FromManaged:
				row.Notes = append(row.Notes, "locked")
			}
			rows = append(rows, row)
		}
		if len(rows) == 0 {
			continue
		}
		count += len(rows)
		changed.Rows = append(changed.Rows, status.Row{Label: section.Title, Value: section.Key, Rows: rows})
	}
	changed.Value = strs.Count(count, "setting")
	return []status.Section{{Name: status.Settings, Rows: []status.Row{files, changed}}}
}

// kept annotates path if the file does not yet exist on disk.
func kept(path string) string {
	if !fsx.Exists(path) {
		return path + " (not created yet)"
	}
	return path
}

// shown formats value, what setting holds, on a single line, summarizing maps and redacting URL userinfo, queries, and secret path
// segments via security.Shown.
func shown(setting config.Setting, value any) string {
	switch v := value.(type) {
	case nil:
		return ""
	case bool:
		return strs.OnOff(v)
	case time.Duration:
		return strs.Span(v)
	case string:
		// Strip userinfo, query strings, fragments, and long/secret path segments from URLs, also one whose host, port or scheme is a
		// ${NAME} reference. A path that begins with one keeps every character.
		return strs.Line(security.Addressless(setting, v))
	case []string:
		items := make([]string, len(v))
		for i, item := range v {
			items[i] = shown(setting, item)
		}
		return strings.Join(items, ", ")
	case []any:
		items := make([]string, len(v))
		for i, item := range v {
			items[i] = shown(setting, item)
		}
		return strings.Join(items, ", ")
	case map[string]any:
		names := make([]string, 0, len(v))
		for name := range v {
			names = append(names, name)
		}
		slices.Sort(names)
		return strs.Count(len(v), "entry") + ": " + strings.Join(names, ", ")
	}
	if text, err := cast.ToStringE(value); err == nil {
		return text
	}
	return fmt.Sprint(value)
}
