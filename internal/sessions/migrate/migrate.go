package migrate

import (
	"context"
	"fmt"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/migrate"
	migrateconfig "github.com/lotekrelay/icebath/v2/internal/migrate/config"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/sessions/export"
	"github.com/lotekrelay/icebath/v2/internal/transport"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

type landers struct {
	sessions *sessions.Sessions
	// transports identifies carriers with provider compaction checkpoints to prune from older replies.
	transports *transport.Registry
}

// Register registers the session migration lander.
func Register(host *migrate.Migrate, s *sessions.Sessions, transports *transport.Registry) {
	l := landers{sessions: s, transports: transports}
	host.Register(migrate.Landers{{Kind: migrate.Sessions{}.Kind(), Plan: l.plan, Land: l.land, Undo: l.undo}})
}

// Maximum number of session files stored in a single import batch.
const batch = 50

type file struct {
	path     string
	modified time.Time
}

// newest returns existing regular session files (resolving symlinks), sorted newest first and capped by config.
func newest(cfg *config.Config, paths []string) []file {
	var files []file
	seen := map[string]bool{}
	for _, path := range paths {
		real, err := fsx.Real(path)
		if err != nil || seen[real] {
			continue
		}
		seen[real] = true
		if info, err := os.Stat(real); err == nil && info.Mode().IsRegular() {
			files = append(files, file{path: real, modified: info.ModTime()})
		}
	}
	slices.SortFunc(files, func(a, b file) int { return b.modified.Compare(a.modified) })
	if most := cfg.GetInt(migrateconfig.Sessions); len(files) > most {
		files = files[:max(most, 0)]
	}
	return files
}

// open resolves the importer, target store, and previously imported sessions for the profile.
func (l landers) open(ctx context.Context, cfg *config.Config, v migrate.Sessions) (sessions.Importer, sessions.Store, *sessions.Held, error) {
	importer, ok := l.sessions.Registry.Importer(v.Importer)
	if !ok {
		return sessions.Importer{}, nil, nil, fmt.Errorf("This build cannot read %s sessions.", v.Importer)
	}
	store, err := l.sessions.Registry.Of(cfg)
	if err != nil {
		return importer, nil, nil, err
	}
	stored, _, err := sessions.ListBare(ctx, store, &sessionsv1.Filter{Profile: cfg.Profile(), Source: importer.Name, IncludeArchived: true,
		IncludeHidden: true, IncludeEmpty: true, IncludeChildren: true})
	if err != nil {
		return importer, store, nil, err
	}
	return importer, store, sessions.Holdings(stored), nil
}

func (l landers) plan(ctx context.Context, cfg *config.Config, thing migrate.Thing) migrate.Fit {
	v, _ := thing.Value.(migrate.Sessions)
	importer, _, held, err := l.open(ctx, cfg, v)
	if err != nil {
		return migrate.Fit{State: migrate.Refused, Why: strs.Sentence(err.Error())}
	}
	files := newest(cfg, v.Paths)
	if len(files) == 0 {
		if cfg.GetInt(migrateconfig.Sessions) == 0 {
			return migrate.Fit{State: migrate.Refused, Why: "Sessions to import is set to 0 in /settings migrate, so no sessions will be imported."}
		}
		return migrate.Fit{State: migrate.Same, Does: "No sessions to import"}
	}
	before := 0
	for _, f := range files {
		if held.File(importer.Name, f.path) {
			before++
		}
	}
	fit := migrate.Fit{To: "Sessions, as " + importer.Title + " sessions"}
	if before == len(files) {
		fit.State, fit.Does = migrate.Same, "All "+strs.Count(len(files), "session")+" already imported"
		return fit
	}
	fit.State = migrate.Fresh
	fit.Does = "Imports " + strs.Count(len(files)-before, "session")
	if before > 0 {
		fit.Does += ", " + strs.Number(float64(before)) + " already imported and unchanged"
	}
	if all := len(v.Paths); all > len(files) {
		fit.Note = fmt.Sprintf("Importing the newest %d of %d (configured in /settings migrate).", len(files), all)
	}
	return fit
}

func (l landers) land(ctx context.Context, cfg *config.Config, thing migrate.Thing, _ migrate.Settle) (migrate.Landed, error) {
	v, _ := thing.Value.(migrate.Sessions)
	importer, store, held, err := l.open(ctx, cfg, v)
	if err != nil {
		return migrate.Landed{}, err
	}
	landed := migrate.Landed{Did: migrate.Merged, Name: importer.Name}
	var transcripts []*sessionsv1.Transcript
	unread := 0
	refused := 0
	flush := func() error {
		if len(transcripts) == 0 {
			return nil
		}
		response, err := store.Import(ctx, cfg.Profile(), transcripts)
		if err != nil {
			return err
		}
		export.ShedImported(ctx, store, l.transports, response.GetIds())
		for i, id := range response.GetIds() {
			count := 0
			if i < len(transcripts) {
				count = len(transcripts[i].GetMessages())
			}
			landed.Parts = append(landed.Parts, id+" "+strconv.Itoa(count))
		}
		transcripts = transcripts[:0]
		return nil
	}
	for _, f := range newest(cfg, v.Paths) {
		if err := ctx.Err(); err != nil {
			return landed, err
		}
		if held.File(importer.Name, f.path) {
			continue
		}
		read, err := importer.Parse(f.path)
		if err != nil {
			unread++
			continue
		}
		if _, before := held.Of(read); before || read.Turns() == 0 {
			continue
		}
		// Skip conversations that fail import validation so valid ones still import.
		transcript := read.Transcript(importer.Title, cfg.Profile())
		if export.Check([]*sessionsv1.Transcript{transcript}) != nil {
			refused++
			continue
		}
		transcripts = append(transcripts, transcript)
		if len(transcripts) == batch {
			if err := flush(); err != nil {
				return landed, err
			}
		}
	}
	if err := flush(); err != nil {
		return landed, err
	}
	landed.Said = "Imported " + strs.Count(len(landed.Parts), "session") + " from " + importer.Title + "."
	if unread > 0 {
		landed.Said += " " + strs.Count(unread, "file") + " could not be read."
	}
	switch {
	case refused == 1:
		landed.Said += " 1 session was skipped because it exceeds import limits or rules."
	case refused > 1:
		landed.Said += " " + strs.Count(refused, "session") + " were skipped because they exceed import limits or rules."
	}
	return landed, nil
}

// undo deletes imported sessions that have had no new messages since migration.
func (l landers) undo(ctx context.Context, cfg *config.Config, landed migrate.Landed, _ migrate.Earlier) (string, error) {
	store, err := l.sessions.Registry.Of(cfg)
	if err != nil {
		return "", err
	}
	deleted, kept := 0, 0
	for _, part := range landed.Parts {
		id, count, _ := strings.Cut(part, " ")
		session, err := store.Get(ctx, id)
		if err != nil {
			continue
		}
		if n, err := strconv.Atoi(count); err == nil && int(session.GetMessages()) > n {
			kept++
			continue
		}
		if _, err := store.Delete(ctx, id); err != nil {
			return "", err
		}
		deleted++
	}
	said := "Deleted " + strs.Count(deleted, "session") + " imported by this migration."
	if kept > 0 {
		said += " " + strs.Count(kept, "session") + " had new activity since import and were kept."
	}
	return said, nil
}
