package status

import (
	"context"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/extensions"
	"github.com/nickheyer/icebath/v2/internal/status"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

type report struct {
	extensions *extensions.Extensions
}

func Register(host *status.Status, ex *extensions.Extensions) {
	host.Register(report{extensions: ex})
	host.Register(packs{extensions: ex})
	host.Register(projects{extensions: ex})
}

// The extensions the profile installed: how many are on in the brief report. Each with its version, whether it runs and why not, and the
// update its last check found in the full one
func (r report) Sections(_ context.Context, ask status.Ask) []status.Section {
	cfg := ask.Config
	installed := r.extensions.Installed(cfg)
	on := 0
	for _, extension := range installed {
		if extension.On {
			on++
		}
	}
	row := status.Row{Label: "Extensions", Value: strs.Count(len(installed), "extension") + " installed, " + strs.Number(float64(on)) + " on"}
	if len(installed) == 0 {
		row.Value, row.Mark = "None installed", status.Off
	}
	if ask.Depth == status.Brief {
		if len(installed) == 0 {
			return nil
		}
		return []status.Section{{Name: status.Extensions, Rows: []status.Row{row}}}
	}
	updates := r.extensions.Updates(cfg)
	for _, extension := range installed {
		title, version := extension.Name, ""
		if manifest := extension.Manifest; manifest != nil {
			title, version = strs.Filled(manifest.Title, extension.Name), manifest.Version
		}
		item := status.Row{Label: title}
		_, runs := r.extensions.Runs(cfg.Profile(), extension.Name)
		failed := stopped(r.extensions, cfg.Profile(), extension.Name)
		state := ""
		switch {
		case extension.Problem != "":
			item.Mark = status.Bad
			item.Notes = append(item.Notes, strs.Full(extension.Problem))
		case !extension.On:
			state, item.Mark = "turned off", status.Off
		case runs:
			state, item.Mark = "running", status.Good
		case failed != nil:
			state, item.Mark = "stopped", status.Bad
			item.Notes = append(item.Notes, strs.Full(failed.Error()))
		default:
			state = "on"
		}
		// An extension that gives no version says how it stands alone
		item.Value = strs.Filled(version, strs.Capital(state))
		if version != "" && state != "" {
			item.Value = version + ", " + state
		}
		if available, ok := updates[extension.Name]; ok {
			item.Rows = append(item.Rows, status.Row{Label: "Update", Value: short(available.From) + " to " + short(available.To), Mark: status.Warn})
		}
		var trusted []string
		for _, kind := range r.extensions.Trusted(extension.Manifest) {
			trusted = append(trusted, kind.Noun)
		}
		if len(trusted) > 0 {
			item.Rows = append(item.Rows, status.Row{Label: "Trust grants", Value: strs.Capital(strs.And(trusted))})
		}
		var asks []string
		for _, answer := range r.extensions.Granted(extension.Manifest) {
			asks = append(asks, answer.Noun)
		}
		if len(asks) > 0 {
			asked := status.Row{Label: "Required permissions", Value: strs.Capital(strs.And(asks))}
			if extension.On {
				for _, lack := range r.extensions.Lacking(ask.Config, extension) {
					asked.Mark = status.Warn
					asked.Notes = append(asked.Notes, strs.Full(lack))
				}
			}
			item.Rows = append(item.Rows, asked)
		}
		item.Rows = append(item.Rows, status.Row{Label: "From", Value: source(extension.Record)})
		row.Rows = append(row.Rows, item)
	}
	return []status.Section{{Name: status.Extensions, Rows: []status.Row{row}}}
}

// Logs of the extensions of the profile, one each, which the debug report carries the end of
func (r report) Logs(cfg *config.Config) []status.Log {
	var logs []status.Log
	for _, extension := range r.extensions.Installed(cfg) {
		logs = append(logs, status.Log{Title: "Extension " + extension.Name, Path: extensions.LogPath(cfg, extension.Name)})
	}
	return logs
}

// Where the extension was installed from, a user reads it
func source(record extensions.Record) string {
	switch {
	case record.URL != "" && record.Ref != "":
		return record.URL + " at " + record.Ref
	case record.URL != "":
		return record.URL
	}
	return strs.Filled(record.Entry, record.Source)
}

// A commit or a digest by its first characters
func short(id string) string {
	return strs.Head(id, 12)
}

// Why the code of the extension of the profile stopped, nil while it runs or was never started
func stopped(host *extensions.Extensions, profile, name string) error {
	for _, guest := range host.Known(profile) {
		if guest.Extension().Name == name && !guest.Running() {
			return guest.Failed()
		}
	}
	return nil
}
