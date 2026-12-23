//go:build windows

package profile

import (
	"context"
	"os"
	"path/filepath"
	"strings"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/launch"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
)

// locationRecord is the file inside the icebath folder recording its last resolved path at startup.
const locationRecord = "location"

// linksPhase is the startup watchdog phase used while updating junctions after moving the icebath folder.
const linksPhase = "home_junctions"

// rejoin leads the junctions inside the icebath folder to where their folders are when the folder is not where it was at the last
// start, because it or a folder above it was moved or renamed. A junction holds a full path, so each one a restore made in place of
// a link, and each one made by hand that leads into the folder, would lead to the old place. The folder is taken at the place the
// links and junctions on its own path lead to, so one that is reached through a junction and was moved behind it counts as moved. The
// folder's path is recorded once every junction is set, so a start that could not set one walks the folder again.
func (p *Profiles) rejoin(ctx context.Context) {
	root := fsx.Resolved(p.config.Dir())
	record := filepath.Join(root, locationRecord)
	data, err := os.ReadFile(record)
	was := strings.TrimSpace(string(data))
	switch {
	case err == nil && strings.EqualFold(was, root):
		return
	case err != nil || !filepath.IsAbs(was):
		// Nothing says where the folder was, so only the junctions that keep a link's own text can be set.
		was = ""
	}
	launch.StartupOf(ctx).Lease(handLease, linksPhase)
	changed, err := fsx.Rejoin(root, was)
	if changed > 0 {
		log.Info().Int("junctions", changed).Str("from", was).Str("folder", root).Msg("Updated junctions for the moved icebath folder")
	}
	if err != nil {
		log.Warn().Err(err).Str("from", was).Str("folder", root).Msg("Failed to update some junctions after the icebath folder moved. " +
			"They may still point to the old location and will be retried on next start")
		return
	}
	if err := fsx.Write(record, []byte(root+"\n"), 0o600); err != nil {
		log.Warn().Err(err).Str("path", record).Msg("Failed to record the icebath folder location. Junctions will be checked again on next start")
	}
}
