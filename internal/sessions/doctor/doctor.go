package doctor

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/doctor"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	sessionsconfig "github.com/lotekrelay/icebath/v2/internal/sessions/config"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Store size threshold above which searches and backups slow down.
const large = 1 << 30

type checks struct {
	sessions *sessions.Sessions
}

// Register registers session store health and size checks.
func Register(host *doctor.Doctor, s *sessions.Sessions) {
	host.Register(checks{sessions: s})
}

func (c checks) Checks(*config.Config) []doctor.Check {
	return []doctor.Check{
		{Name: "sessions.store", Title: "Session store", Area: doctor.AreaStorage, Order: 10, Limit: 2 * time.Minute, Run: c.store},
		{Name: "sessions.size", Title: "Session store size", Area: doctor.AreaStorage, Order: 11, Run: c.size},
	}
}

// store verifies store integrity and search index state, offering a backup-first repair if damaged.
func (c checks) store(ctx context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	store, err := c.sessions.Of(cfg)
	if err != nil {
		return []doctor.Finding{{Status: doctor.Fail, Text: "Session store cannot be opened", Detail: doctor.Said(err),
			Fix: strs.Full(err.Error()), Key: "unopened"}}, nil
	}
	var bad []string
	err = store.Maintain(ctx, &sessionsv1.MaintainRequest{Task: sessionsv1.Task_TASK_REPAIR, CheckOnly: true}, func(line string, tone sessions.Tone) {
		if tone == sessions.ToneBad {
			bad = append(bad, line)
		}
	})
	if unneeded, ok := errors.AsType[*sessions.Unneeded](err); ok || err == nil {
		text := "Session store opens cleanly"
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
	return []doctor.Finding{{Status: doctor.Fail, Text: "Session store failed integrity check", Detail: detail, Key: "damaged",
		Fix: "Stop all other icebath processes on this machine, then run /doctor fix or /storage repair. A backup is " +
			"created first.",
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

// size reports search index rebuild progress and warns when the store exceeds 1 GB.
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
		out = append(out, doctor.Finding{Status: doctor.Note, Text: "Session search index is rebuilding",
			Detail: strs.Number(float64(indexing.GetPercent())) + "% done", Key: "indexing"})
	}
	if stats.GetBytes() > large {
		finding := doctor.Finding{Status: doctor.Note, Text: "Session store is large", Detail: strs.Size(float64(stats.GetBytes())),
			Key: "large"}
		if !cfg.GetBool(sessionsconfig.AutoPrune) {
			finding.Status = doctor.Warn
			finding.Fix = "Run /autoprune on to delete old sessions, or /storage optimize to compact the store."
		}
		out = append(out, finding)
	}
	return out, nil
}
