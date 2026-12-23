package migrate

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
)

// Clean renames a source application's directory so it is not re-imported.
// If dry is true, it previews the target path and contents without modifying anything; otherwise it records the rename.
func (m *Migrate) Clean(ctx context.Context, cfg *config.Config, name, path string, dry, anyway bool) (Cleaned, error) {
	source, err := m.source(name)
	if err != nil {
		return Cleaned{}, err
	}
	if source.Clean == nil {
		return Cleaned{}, fmt.Errorf("icebath does not modify the %s directory because the application still uses it.", source.Title)
	}
	at, err := place(source, cfg, Ask{Place: path})
	if err != nil {
		return Cleaned{}, err
	}
	if source.Running != nil && !dry && !anyway {
		if running := source.Running(ctx); len(running) > 0 {
			return Cleaned{}, &Busy{Said: fmt.Sprintf("%s is running (%s) and may recreate its directory immediately. Stop it first, or force "+
				"cleanup anyway.", source.Title, strings.Join(running, "; "))}
		}
	}
	cleaned, err := source.Clean(ctx, at, dry)
	if err != nil || dry {
		return cleaned, err
	}
	release, err := m.hold(cfg)
	if err != nil {
		return cleaned, err
	}
	defer release()
	record, err := Read(cfg)
	if err != nil {
		return cleaned, err
	}
	record.Cleaned = append(record.Cleaned, Aside{Source: source.Name, Title: source.Title, From: at.Path, To: cleaned.To, At: time.Now().UTC()})
	return cleaned, m.keep(cfg, record)
}
