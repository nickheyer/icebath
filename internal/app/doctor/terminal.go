package doctor

import (
	"context"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/doctor"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/termsetup"
)

// The check of the terminal icebath runs in, which /terminal-setup sets up
type terminals struct{}

func (terminals) Checks(*config.Config) []doctor.Check {
	return []doctor.Check{{Name: "app.terminal", Title: "Terminal", Area: doctor.AreaSystem, Order: 75, Run: terminal}}
}

// Whether the terminal icebath runs in gives the terminal app every key it acts on: which keys it does not, and that /terminal-setup sets
// it up, a repair making the same changes; nothing where icebath runs in no terminal it knows, as a background service does
func terminal(ctx context.Context, _ *config.Config) ([]doctor.Finding, error) {
	sys := termsetup.Here(ctx)
	var findings []doctor.Finding
	for _, t := range termsetup.Detect(sys) {
		plan := termsetup.Setup(t, sys)
		switch {
		case plan.Done():
			findings = append(findings, doctor.Finding{Status: doctor.Good, Text: t.Name + " gives the app every key it acts on",
				Key: "ready:" + t.ID})
		case termsetup.Remote(sys) && t.ID != "tmux":
			findings = append(findings, doctor.Finding{Status: doctor.Note, Text: t.Name + " runs on the computer you connect from",
				Fix: "Run /terminal-setup in icebath on that computer to give the app every key there.", Key: "remote:" + t.ID})
		case plan.Refused != "":
			// A refusal that comes before the keys are looked at, such as a file that can't be read, names none the terminal misses
			text := "icebath can't set up " + t.Name
			if len(plan.Missing) > 0 {
				text = t.Name + " does not give the app " + strs.And(plan.Missing)
			}
			findings = append(findings, doctor.Finding{Status: doctor.Warn, Text: text, Fix: plan.Refused, Key: "kept:" + t.ID})
		default:
			findings = append(findings, doctor.Finding{Status: doctor.Warn, Text: t.Name + " does not give the app " + strs.And(plan.Missing),
				Fix: "Type /terminal-setup in icebath to set it up, or let the doctor do it. /terminal-setup undo takes it out again.",
				Key: "missing:" + t.ID, Repair: func(ctx context.Context) (string, error) {
					if err := termsetup.Apply(ctx, plan); err != nil {
						return "", err
					}
					return t.Name + " is set up.", nil
				}})
		}
	}
	return findings, nil
}
