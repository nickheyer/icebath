package doctor

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/doctor"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	sessionsconfig "github.com/nickheyer/icebath/v2/internal/sessions/config"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Size past which the store of sessions is large enough to slow searches and backups
const large = 1 << 30

type checks struct {
	sessions *sessions.Sessions
}

// Registers the checks of the store the profile keeps its sessions in
func Register(host *doctor.Doctor, s *sessions.Sessions) {
	host.Register(checks{sessions: s})
}

func (c checks) Checks(*config.Config) []doctor.Check {
	return []doctor.Check{
		{Name: "sessions.store", Title: "Session store", Area: doctor.AreaStorage, Order: 10, Limit: 2 * time.Minute, Run: c.store},
		{Name: "sessions.size", Title: "Size of the session store", Area: doctor.AreaStorage, Order: 11, Run: c.size},
	}
}

// Whether the store of the profile opens cleanly, its layout and its search index whole, as a repair of it that only looks finds it. One
// that does not is repaired, a backup of it made first; a repair refused while other processes hold the store says so
func (c checks) store(ctx context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	store, err := c.sessions.Of(cfg)
	if err != nil {
		return []doctor.Finding{{Status: doctor.Fail, Text: "The session store of the profile can't be opened", Detail: doctor.Said(err),
			Fix: strs.Full(err.Error()), Key: "unopened"}}, nil
	}
	var bad []string
	err = store.Maintain(ctx, &sessionsv1.MaintainRequest{Task: sessionsv1.Task_TASK_REPAIR, CheckOnly: true}, func(line string, tone sessions.Tone) {
		if tone == sessions.ToneBad {
			bad = append(bad, line)
		}
	})
	if unneeded, ok := errors.AsType[*sessions.Unneeded](err); ok || err == nil {
		text := "The session store opens cleanly"
		if ok {
			text = strings.TrimSuffix(strs.Opening(unneeded.Text), ".")
		}
		return []doctor.Finding{{Status: doctor.Good, Text: text}}, nil
	}
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	detail := doctor.Said(err)
	if len(bad) > 0 {
		detail = strs.Line(bad[0])
	}
	return []doctor.Finding{{Status: doctor.Fail, Text: "The session store does not open cleanly", Detail: detail, Key: "damaged",
		Fix: "Stop every other icebath of this computer, then let the doctor repair the store, or use Repair in /storage. A backup of it is " +
			"made first.",
		Repair: func(ctx context.Context) (string, error) {
			var said []string
			err := store.Maintain(ctx, &sessionsv1.MaintainRequest{Task: sessionsv1.Task_TASK_REPAIR, Backup: true},
				func(line string, _ sessions.Tone) { said = append(said, strings.TrimSpace(line)) })
			if unneeded, ok := errors.AsType[*sessions.Unneeded](err); ok {
				return unneeded.Text, nil
			}
			if err != nil {
				return "", err
			}
			return strings.Join(said, " "), nil
		}}}, nil
}

// How much the store holds: a store past a gigabyte with old sessions kept for good, and a search index still being rebuilt
func (c checks) size(ctx context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	store, err := c.sessions.Of(cfg)
	if err != nil {
		return nil, nil
	}
	stats, err := store.Stats(ctx, cfg.Profile())
	if err != nil {
		return nil, err
	}
	var out []doctor.Finding
	if indexing := stats.GetIndexing(); indexing != nil {
		out = append(out, doctor.Finding{Status: doctor.Note, Text: "The search index of the sessions is being rebuilt",
			Detail: strs.Number(float64(indexing.GetPercent())) + "% done", Key: "indexing"})
	}
	if stats.GetBytes() > large {
		finding := doctor.Finding{Status: doctor.Note, Text: "The session store is large", Detail: strs.Size(float64(stats.GetBytes())),
			Key: "large"}
		if !cfg.GetBool(sessionsconfig.AutoPrune) {
			finding.Status = doctor.Warn
			finding.Fix = "Let icebath delete old sessions with /autoprune on, or optimize the store in /storage."
		}
		out = append(out, finding)
	}
	return out, nil
}
