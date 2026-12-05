package status

import (
	"context"
	"fmt"

	"github.com/nickheyer/icebath/v2/internal/status"
	"github.com/nickheyer/icebath/v2/internal/tokenizers"
	tokenizersconfig "github.com/nickheyer/icebath/v2/internal/tokenizers/config"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

type report struct {
	tokenizers *tokenizers.Tokenizers
}

func Register(host *status.Status, tk *tokenizers.Tokenizers) {
	host.Register(report{tokenizers: tk})
}

// Sections reports the tokenizers stored in icebath's folder, their count and size, and whether more are downloaded when a model needs a
// tokenizer. The full report adds each tokenizer's size and download time
func (r report) Sections(_ context.Context, ask status.Ask) []status.Section {
	kept := r.tokenizers.Kept()
	fetching := ask.Config.GetBool(tokenizersconfig.Fetch)
	row := status.Row{Label: "Tokenizers", Value: "None kept", Mark: status.Good}
	if len(kept) > 0 {
		row.Value = fmt.Sprintf("%s, %s", strs.Count(len(kept), "tokenizer"), strs.Size(float64(r.tokenizers.Size())))
	}
	if fetching {
		row.Value += ", offered for download when a model needs one"
	} else {
		row.Value += ", not offered for download, so other models' tokens are estimated"
		row.Mark = status.Off
	}
	if ask.Depth == status.Brief {
		return []status.Section{{Name: status.Models, Rows: []status.Row{row}}}
	}
	row.Rows = append(row.Rows, status.Row{Label: "Folder", Value: r.tokenizers.Folder()})
	for _, k := range kept {
		row.Rows = append(row.Rows, status.Row{Label: k.Title(), Value: fmt.Sprintf("%s, %s, downloaded %s", strs.Count(k.Files, "file"),
			strs.Size(float64(k.Size)), k.Fetched.Local().Format("2 January 2006"))})
	}
	return []status.Section{{Name: status.Models, Rows: []status.Row{row}}}
}
