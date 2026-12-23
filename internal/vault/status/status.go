package status

import (
	"context"

	"github.com/lotekrelay/icebath/v2/internal/status"
	"github.com/lotekrelay/icebath/v2/internal/vault"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

type report struct {
	vault *vault.Vault
}

func Register(host *status.Status, va *vault.Vault) status.Registrant {
	told := report{vault: va}
	host.Register(told)
	return told
}

// Sections reports vault key storage and password manager status in full reports.
func (r report) Sections(_ context.Context, ask status.Ask) []status.Section {
	if ask.Depth == status.Brief {
		return nil
	}
	cfg := ask.Config
	row := status.Row{Label: "Autofill vault", Mark: status.Good}
	key, err := r.vault.Key(cfg)
	switch {
	case err != nil:
		row.Value, row.Mark, row.Notes = "Key unreadable", status.Bad, []string{strs.Full(err.Error())}
	case key.Storage == "keychain":
		row.Value = "Key in " + strs.Filled(key.Keychain, "the keychain")
	case key.Storage == "file":
		row.Value = "Key in " + key.Path
	default:
		row.Value, row.Mark = "Empty (uninitialized)", status.Off
	}
	if key.Left != "" {
		row.Notes = append(row.Notes, "Old keychain entry remains under "+key.Left+".")
	}
	for _, source := range r.vault.Sources(cfg) {
		item := status.Row{Label: source.Title, Value: source.State, Mark: status.Good}
		switch {
		case source.Locked:
			item.Mark = status.Warn
		case !source.Ready:
			item.Mark = status.Off
		}
		if source.Missing != "" {
			item.Notes = []string{source.Missing}
		}
		row.Rows = append(row.Rows, item)
	}
	return []status.Section{{Name: status.Safety, Rows: []status.Row{row}}}
}
