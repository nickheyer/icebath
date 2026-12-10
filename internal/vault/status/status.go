package status

import (
	"context"

	"github.com/nickheyer/icebath/v2/internal/status"
	"github.com/nickheyer/icebath/v2/internal/vault"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

type report struct {
	vault *vault.Vault
}

func Register(host *status.Status, va *vault.Vault) {
	host.Register(report{vault: va})
}

// The autofill vault, in the full report: where its key is kept, and every password manager it reads accounts from with how it stands
func (r report) Sections(_ context.Context, ask status.Ask) []status.Section {
	if ask.Depth == status.Brief {
		return nil
	}
	cfg := ask.Config
	row := status.Row{Label: "Autofill vault", Mark: status.Good}
	key, err := r.vault.Key(cfg)
	switch {
	case err != nil:
		row.Value, row.Mark, row.Notes = "Its key can't be read", status.Bad, []string{strs.Full(err.Error())}
	case key.Storage == "keychain":
		row.Value = "Key in " + strs.Filled(key.Keychain, "the keychain")
	case key.Storage == "file":
		row.Value = "Key in " + key.Path
	default:
		row.Value, row.Mark = "Empty (no key yet)", status.Off
	}
	if key.Left != "" {
		row.Notes = append(row.Notes, "An old key is left in the keychain under "+key.Left+".")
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
