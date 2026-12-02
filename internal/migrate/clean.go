package migrate

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
)

// Puts the folder of the program aside at the person's ask, as OpenClaw's cleanup renames it so neither the program nor the agent takes it
// up again by mistake; a dry run says where it would go and what it holds. Nothing of the folder is removed, and the record of the profile
// keeps where it went
func (m *Migrate) Clean(ctx context.Context, cfg *config.Config, name, path string, dry, anyway bool) (Cleaned, error) {
	source, err := m.source(name)
	if err != nil {
		return Cleaned{}, err
	}
	if source.Clean == nil {
		return Cleaned{}, fmt.Errorf("icebath leaves the folder of %s as it is: the program goes on using it.", source.Title)
	}
	at, err := place(source, cfg, Ask{Place: path})
	if err != nil {
		return Cleaned{}, err
	}
	if source.Running != nil && !dry && !anyway {
		if running := source.Running(ctx); len(running) > 0 {
			return Cleaned{}, &Busy{Said: fmt.Sprintf("%s is running (%s), and it may make its folder again at once. Stop it first, or clean "+
				"up anyway.", source.Title, strings.Join(running, "; "))}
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
	return cleaned, write(cfg, record)
}
