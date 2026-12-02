package doctor

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/doctor"
	"github.com/nickheyer/icebath/v2/internal/install"
	"github.com/nickheyer/icebath/v2/internal/update"
)

// A look for a newer version that failed this long ago or more is worth a word
const failingFor = 3 * 24 * time.Hour

type checks struct {
	updater *update.Updater
}

func Register(host *doctor.Doctor, up *update.Updater) {
	host.Register(checks{updater: up})
}

func (c checks) Checks(*config.Config) []doctor.Check {
	return []doctor.Check{
		{Name: "update.check", Title: "Newer versions", Area: doctor.AreaInstall, Order: 20, Run: c.check},
		{Name: "update.interrupted", Title: "Updates cut short", Area: doctor.AreaInstall, Order: 21, Run: c.interrupted},
		{Name: "update.owed", Title: "What an update owes", Area: doctor.AreaInstall, Order: 22, Run: c.owed},
		{Name: "update.channels", Title: "Channels of installs", Area: doctor.AreaInstall, Order: 23, Run: c.channels},
		{Name: "update.folder", Title: "Folder of the program", Area: doctor.AreaInstall, Order: 24, Run: c.folder},
	}
}

// Whether a newer version waits, and whether looking for one keeps failing
func (c checks) check(context.Context, *config.Config) ([]doctor.Finding, error) {
	st := c.updater.Standing()
	o := st.Offer
	switch {
	case !st.Looking && !st.Offered:
		return []doctor.Finding{{Status: doctor.Note, Text: "icebath does not look for newer versions on its own",
			Fix: "Turn Look for new versions on in /update, or look now with /update check.", Key: "off"}}, nil
	case !st.Offered:
		return nil, nil
	case o.Failure != "" && time.Since(o.Checked) >= failingFor:
		return []doctor.Finding{{Status: doctor.Warn, Text: "Looking for a newer version has failed for days", Detail: o.Failure,
			Fix: "Check that this computer reaches GitHub, through its proxy when it uses one, then look again with /update check.",
			Key: "failing"}}, nil
	case o.Newer():
		return []doctor.Finding{{Status: doctor.Note, Text: "icebath " + o.Version + " is out", Detail: "this is " + st.Build.Shown(),
			Fix: o.Said(), Key: "newer"}}, nil
	}
	return []doctor.Finding{{Status: doctor.Good, Text: "This is the newest version of " + st.Channel, Detail: st.Build.Shown()}}, nil
}

// Whether an update was cut short and left a swap or a receipt to settle
func (c checks) interrupted(context.Context, *config.Config) ([]doctor.Finding, error) {
	what, ok := c.updater.Interrupted()
	if !ok {
		return nil, nil
	}
	return []doctor.Finding{{Status: doctor.Fail, Text: "An update of icebath ended part way", Detail: what,
		Fix: "Repair finishes it or puts the program back, or /update settle does.", Key: "interrupted",
		Repair: func(context.Context) (string, error) { return c.updater.Recover() }}}, nil
}

// Whether the last update still owes steps of the new program's first start, or the person's restarts
func (c checks) owed(context.Context, *config.Config) ([]doctor.Finding, error) {
	var findings []doctor.Finding
	steps, failures, _ := c.updater.Owed()
	for _, step := range steps {
		why := failures[step]
		if why == "" {
			why = "Not done yet: the new program does it at its first start."
		}
		findings = append(findings, doctor.Finding{Status: doctor.Warn, Text: "An update still owes a step: " + step, Detail: why,
			Fix: "Repair tries it now, or /update settle does.", Key: "step-" + step,
			Repair: func(ctx context.Context) (string, error) {
				left, err := c.updater.Settle(ctx)
				if err != nil {
					return "", err
				}
				if len(left) > 0 {
					return "", fmt.Errorf("%s is still owed. Start the new version of icebath first.", strings.Join(left, ", "))
				}
				return "Settled what the update owed.", nil
			}})
	}
	if last := c.updater.Standing().Last; last != nil {
		for _, action := range last.Actions {
			findings = append(findings, doctor.Finding{Status: doctor.Warn, Text: "An update left something for you to do",
				Detail: action.Reason, Fix: action.Reason, Key: "action-" + action.Step + "-" + action.At.Format(time.RFC3339)})
		}
	}
	return findings, nil
}

// Whether the settings keep the channel of installs that are no more
func (c checks) channels(_ context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	var findings []doctor.Finding
	for _, stale := range update.StaleRecords(cfg) {
		id := stale.ID
		findings = append(findings, doctor.Finding{Status: doctor.Note, Text: "The settings keep the channel of an install that is gone",
			Detail: stale.Why, Fix: "Repair forgets it.", Key: id,
			Repair: func(context.Context) (string, error) {
				if err := update.ForgetRecords(cfg, []string{id}); err != nil {
					return "", err
				}
				return "Forgot the channel of the install " + id + ".", nil
			}})
	}
	return findings, nil
}

// Whether an install that updates itself can write the folder of its program
func (c checks) folder(context.Context, *config.Config) ([]doctor.Finding, error) {
	st := c.updater.Standing()
	if st.Install.Program == "" || st.Install.Steward != "" || st.Install.Method == install.Pinned {
		return nil, nil
	}
	dir := filepath.Dir(st.Install.Program)
	if st.Unwritable() {
		return []doctor.Finding{{Status: doctor.Fail, Text: "icebath can't write the folder of its program, so it can't update itself",
			Detail: dir, Fix: st.Refusal, Key: "unwritable"}}, nil
	}
	return []doctor.Finding{{Status: doctor.Good, Text: "icebath can put a new program in the folder of its own", Detail: dir}}, nil
}
