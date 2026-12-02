package status

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/spf13/cast"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/status"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

type report struct{}

func Register(host *status.Status) {
	host.Register(report{})
}

// The settings of the profile in the full report: the files they are kept in and what else sets them, then every setting changed from its
// default, section by section, each as it is written and where it comes from, a secret only by its ends
func (report) Sections(_ context.Context, ask status.Ask) []status.Section {
	if ask.Depth == status.Brief {
		return nil
	}
	cfg := ask.Config
	files := status.Row{Label: "Settings", Value: "config.yaml of the profile"}
	shared, own := cfg.Files()
	if own != "" {
		files.Rows = append(files.Rows, status.Row{Label: "This profile", Value: kept(own)})
	}
	files.Rows = append(files.Rows, status.Row{Label: "Every profile", Value: kept(shared)})
	if remote := cfg.RemoteState(); remote != "" {
		files.Value = "Remote Config"
		files.Rows = append(files.Rows, status.Row{Label: "Remote Config", Value: remote})
	}
	env := status.Row{Label: ".env", Value: "None", Mark: status.Off}
	if variables := cfg.Dotenv(); len(variables) > 0 {
		env = status.Row{Label: ".env", Value: strs.Count(len(variables), "variable") + " in " + cfg.EnvPath()}
	}
	files.Rows = append(files.Rows, env)
	if system := cfg.ManagedSystem(); system != "" {
		files.Rows = append(files.Rows, status.Row{Label: "Managed by", Value: system,
			Notes: []string{"The settings it pins can't be changed here."}})
	}
	declarer, declared := cfg.Declarer()
	if pinned := cfg.ManagedKeys(); len(pinned) > 0 {
		row := status.Row{Label: "Pinned by your administrator", Value: strs.Count(len(pinned), "setting")}
		if declared {
			row.Label = "Declared by " + declarer.By
			row.Notes = []string{strs.Filled(declarer.Settings, declarer.By) + " declares them, and they can't be changed here."}
		}
		files.Rows = append(files.Rows, row)
	}
	if variables := cfg.ManagedEnv(); declared && len(variables) > 0 {
		files.Rows = append(files.Rows, status.Row{Label: "Variables declared", Value: strs.Count(len(variables), "variable"),
			Notes: []string{strs.Filled(declarer.Environment, declarer.By) + " declares them, over every other."}})
	}
	changed := status.Row{Label: "Changed", Value: "None: every setting has its default"}
	count := 0
	for _, section := range config.Listed(cfg.Sections()) {
		var rows []status.Row
		for _, setting := range section.Settings {
			if setting.Internal {
				continue
			}
			source, variable := cfg.Source(setting)
			if source == config.FromDefault {
				continue
			}
			row := status.Row{Label: setting.Title, Value: shown(cfg.Written(setting.Key))}
			if setting.Secret {
				row.Value, row.Secret = "", cfg.GetString(setting.Key)
			}
			switch source {
			case config.FromEnvironment:
				row.Value = strs.Filled(row.Value, "Set") + ", from " + variable
				if setting.Secret {
					row.Value = "from " + variable
				}
			case config.FromManaged:
				by := "pinned by your administrator"
				if declared {
					by = "declared by " + declarer.By
				}
				row.Value = strs.Filled(row.Value, "Set") + ", " + by
				if setting.Secret {
					row.Value = by
				}
			}
			rows = append(rows, row)
		}
		if len(rows) == 0 {
			continue
		}
		count += len(rows)
		changed.Rows = append(changed.Rows, status.Row{Label: section.Title, Value: section.Key, Rows: rows})
	}
	if count > 0 {
		changed.Value = strs.Count(count, "setting") + " changed from the default"
	}
	return []status.Section{{Name: status.Settings, Rows: []status.Row{files, changed}}}
}

// The file and whether it is there
func kept(path string) string {
	if !fsx.Exists(path) {
		return path + ", not made yet"
	}
	return path
}

// A value as it is written, in a line: a list by its items, a table by how many entries it has, a length of time in words
func shown(value any) string {
	switch v := value.(type) {
	case nil:
		return "Nothing"
	case bool:
		return strs.OnOff(v)
	case time.Duration:
		return strs.Span(v)
	case string:
		return strs.Clip(strs.Line(v), 120)
	case []string:
		return strs.Clip(strings.Join(v, ", "), 120)
	case []any:
		items := make([]string, len(v))
		for i, item := range v {
			items[i] = shown(item)
		}
		return strs.Clip(strings.Join(items, ", "), 120)
	case map[string]any:
		names := make([]string, 0, len(v))
		for name := range v {
			names = append(names, name)
		}
		slices.Sort(names)
		return strs.Count(len(v), "entry") + ": " + strs.Clip(strings.Join(names, ", "), 100)
	}
	if text, err := cast.ToStringE(value); err == nil {
		return text
	}
	return fmt.Sprint(value)
}
