package migrate

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/migrate"
	migrateconfig "github.com/nickheyer/icebath/v2/internal/migrate/config"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/internal/sessions/export"
	"github.com/nickheyer/icebath/v2/internal/transport"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

type landers struct {
	sessions *sessions.Sessions
	// transports name the carriers that keep checkpoints of a provider's own compaction, which a landing sheds from older live replies
	transports *transport.Registry
}

// Conversations of another agent, read by the session importer of that agent and kept as sessions of the profile, each once however often
// its setup is brought in
func Register(host *migrate.Migrate, s *sessions.Sessions, transports *transport.Registry) {
	l := landers{sessions: s, transports: transports}
	host.Register(migrate.Landers{{Kind: migrate.Sessions{}.Kind(), Plan: l.plan, Land: l.land, Undo: l.undo}})
}

// Most sessions files a batch of an import stores at once
const batch = 50

// A session file with when it last changed
type file struct {
	path     string
	modified time.Time
}

// The files of the thing that are there, links followed, the newest first, at most as many as the settings let one import bring
func newest(cfg *config.Config, paths []string) []file {
	var files []file
	seen := map[string]bool{}
	for _, path := range paths {
		real, err := filepath.EvalSymlinks(path)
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

// The importer of the thing, the store of the profile, and the sessions imported from the agent before
func (l landers) open(ctx context.Context, cfg *config.Config, v migrate.Sessions) (sessions.Importer, sessions.Store, *sessions.Held, error) {
	importer, ok := l.sessions.Registry.Importer(v.Importer)
	if !ok {
		return sessions.Importer{}, nil, nil, fmt.Errorf("This build can't read %s sessions.", v.Importer)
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
			return migrate.Fit{State: migrate.Refused, Why: "Sessions brought in is 0 in /settings migrate, so none come."}
		}
		return migrate.Fit{State: migrate.Same, Does: "There is no session to bring"}
	}
	before := 0
	for _, f := range files {
		if held.File(importer.Name, f.path) {
			before++
		}
	}
	fit := migrate.Fit{To: "Sessions, as " + importer.Title + " sessions"}
	if before == len(files) {
		fit.State, fit.Does = migrate.Same, "Every one of its "+strs.Count(len(files), "session")+" was brought in before"
		return fit
	}
	fit.State = migrate.Fresh
	fit.Does = "Brings in " + strs.Count(len(files)-before, "session")
	if before > 0 {
		fit.Does += ", " + strs.Number(float64(before)) + " imported earlier and left unchanged"
	}
	if all := len(v.Paths); all > len(files) {
		fit.Note = fmt.Sprintf("The newest %d of %d come, as Sessions brought in says in /settings migrate.", len(files), all)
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
		// A conversation the import checks refuse is left out and counted, so the rest still come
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
	landed.Said = "Brought in " + strs.Count(len(landed.Parts), "session") + " of " + importer.Title + "."
	if unread > 0 {
		landed.Said += " " + strs.Count(unread, "file") + " could not be read."
	}
	switch {
	case refused == 1:
		landed.Said += " 1 session was left out, because it breaks a limit or rule of an import."
	case refused > 1:
		landed.Said += " " + strs.Count(refused, "session") + " were left out, because they break a limit or rule of an import."
	}
	return landed, nil
}

// Deletes the sessions the import brought in that nobody went on with since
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
	said := "Deleted " + strs.Count(deleted, "session") + " the import brought in."
	if kept > 0 {
		said += " " + strs.Count(kept, "session") + " went on since, so they stay."
	}
	return said, nil
}
