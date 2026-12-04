package server

import (
	"cmp"
	"time"

	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/cron/crontab"
)

// A cron expression as a job's schedule holds it: five fields, minute hour day month weekday, six with the seconds after them, or seven
// with a year after those. Names of months and days, ranges that wrap, steps, ? for a day field left open, L, 5L or L5, fri#2, 15W, H
// from the job's id and R drawn for each run, as alpha reads them (cron/crontab)
type Expr = crontab.Expr

// Id H takes its value from where no job is given yet, such as a schedule checked before its job is made
const unmade = "unmade"

// The expression read for the job of the id, H's value taken from it, refused in words when a field is wrong or it has no run in the next
// 50 years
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
