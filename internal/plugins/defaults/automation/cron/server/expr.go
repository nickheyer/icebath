package server

import (
	"cmp"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/automation/cron/crontab"
)

// Expr is a parsed 5-, 6-, or 7-field cron expression supporting names, wrapping ranges, steps, ?, L, W, #, H, and R.
type Expr = crontab.Expr

// unmade is the placeholder hash ID used when validating a cron expression before a job exists.
const unmade = "unmade"

// ParseExpr parses a cron expression for job hash and verifies it produces a run within 50 years.
func ParseExpr(text, hash string) (*Expr, error) {
	e, err := crontab.Parse(text, cmp.Or(hash, unmade))
	if err != nil {
		return nil, err
	}
	if _, err := e.Next(time.Now()); err != nil {
		return nil, err
	}
	return e, nil
}
