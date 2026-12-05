package update

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/nickheyer/icebath/v2/internal/install"
	"github.com/nickheyer/icebath/v2/internal/packages"
	"github.com/nickheyer/icebath/v2/internal/power"
	updatesconfig "github.com/nickheyer/icebath/v2/internal/update/config"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
)

// What waits for the wall while the programs are not brought to the versions the new program pins, as Status and the doctor list it
const refreshing = "Bringing the programs to the versions icebath pins"

// Steps the new program owes at its first start
const (
	// Every database every feature keeps checked, one that fails restored from the newest snapshot with a good copy
	stepDatabases = "databases"
	// Programs features installed brought to the versions the new program pins
	stepPrograms = "programs"
	// The channel a retired one sends its followers to kept as the install's
	stepChannel = "channel"
)

// Tries of what is owed before it waits between tries, the wait, and the tries after which it is left to a person
const (
	triesAtOnce = 2
	retryWait   = 15 * time.Minute
	triesMost   = 6
)

// What an update owes once the new program first runs, kept in the settings folder until it is settled
type owed struct {
	Update  string        `json:"update"`
	Install string        `json:"install"`
	Program string        `json:"program"`
	From    install.Build `json:"from"`
	To      install.Build `json:"to"`
	// Digest of the new program, which tells it from a program put there since. Empty when it could not be read, which tells nothing
	Digest string `json:"digest"`
	// Channel retired, and the one it sends its followers to, for the step that keeps it
	Retired     string `json:"retired,omitempty"`
	Destination string `json:"destination,omitempty"`
	// Steps still owed, the failures of the last try of each, those that wait for the computer to be plugged in with why, and the tries
	// so far, of which a look that only waited is none
	Steps    []string          `json:"steps"`
	Failures map[string]string `json:"failures,omitempty"`
	Held     map[string]string `json:"held,omitempty"`
	Tries    int               `json:"tries"`
	Last     time.Time         `json:"last,omitzero"`
	Page     string            `json:"page,omitempty"`
}

// File of what the install owes, in the settings folder
func (u *Updater) owedPath(id string) string {
	return filepath.Join(u.records(), "owed", id+".json")
}

// What the install owes, false when it owes nothing
func (u *Updater) owing(id string) (owed, bool) {
	var o owed
	data, err := os.ReadFile(u.owedPath(id))
	if err != nil || json.Unmarshal(data, &o) != nil {
		return owed{}, false
	}
	return o, true
}

func (u *Updater) keepOwed(o owed) error {
	data, err := json.MarshalIndent(o, "", "  ")
	if err != nil {
		return err
	}
	return fsx.Write(u.owedPath(o.Install), data, 0o600)
}

// Writes what the new program owes at its first start
func (r *run) owe(built install.Build) {
	o := owed{Update: r.receipt.ID, Install: r.id, Program: r.plan.Install.Program, From: r.plan.Build, To: built,
		Steps: []string{stepDatabases, stepPrograms}, Page: r.plan.Target.Page}
	o.Digest, _ = fsx.Digest(o.Program)
	if r.plan.Retired != "" {
		o.Retired, o.Destination = r.plan.Retired, r.plan.Channel
		o.Steps = append(o.Steps, stepChannel)
	}
	if err := r.u.keepOwed(o); err != nil {
		r.receipt.owe("completion", "The new program's owed first-start steps could not be written: "+err.Error(), "")
		return
	}
	r.receipt.step("owed", true, "The new program settles what the update owes when it first starts.")
}

// complete settles an update's owed steps once this process runs the newly installed program. Each step is tried in turn, and a failed
// step is tried again at a later check, with a wait between tries after the first few. After the maximum number of tries, the step is
// given up and reported as a doctor finding with a repair that tries it again. Program downloads wait for the computer to be plugged
// in, following the On battery setting for downloads
func (u *Updater) complete(ctx context.Context) {
	u.settleOwed(ctx, false)
}

// Settles what is owed now, whatever the waits between tries, as the doctor's repair asks. What is still owed
func (u *Updater) Settle(ctx context.Context) ([]string, error) {
	return u.settleOwed(ctx, true)
}

func (u *Updater) settleOwed(ctx context.Context, now bool) ([]string, error) {
	id := install.ID()
	o, ok := u.owing(id)
	if !ok {
		return nil, nil
	}
	b := install.Running()
	if b.Version != o.To.Version || b.Commit != o.To.Commit {
		// This process runs the program from before the update. The new one settles it. A program replaced since owes nothing of it
		if digest, err := fsx.Digest(o.Program); err == nil && o.Digest != "" && digest != o.Digest {
			os.Remove(u.owedPath(id))
			u.amend(o.Update, func(r *Receipt) {
				r.owe("completion", "The program the update put in place was replaced before it ever ran, so what it owed was dropped.", "")
			})
		}
		return o.Steps, nil
	}
	if !now && (o.Tries >= triesMost || o.Tries >= triesAtOnce && time.Since(o.Last) < retryWait) {
		return o.Steps, nil
	}
	release, other, err := lockUpdate(id, holder{PID: os.Getpid(), Update: o.Update, Doing: "settling what the update owes",
		Since: time.Now()})
	if err != nil || other != nil {
		return o.Steps, err
	}
	defer release()
	// Another process may have settled it meanwhile
	if o, ok = u.owing(id); !ok {
		return nil, nil
	}
	say := func(line string) { u.note(o.Update, line) }
	o.Failures, o.Held = map[string]string{}, map[string]string{}
	var left, failed []string
	for _, step := range o.Steps {
		if why := u.held(step, now); why != "" {
			o.Held[step] = why
			left = append(left, step)
			continue
		}
		if err := u.settleStep(ctx, o, step, say); err != nil {
			o.Failures[step] = err.Error()
			left = append(left, step)
			failed = append(failed, step)
			say(err.Error())
		}
	}
	o.Steps = left
	// A look whose steps only waited for the wall tried nothing, so it counts as no try
	if len(failed) > 0 || len(o.Held) == 0 {
		o.Tries, o.Last = o.Tries+1, time.Now()
	}
	if len(left) > 0 {
		u.keepOwed(o)
		if len(failed) == 0 {
			return left, nil
		}
		retry := "icebath tries again at its next start."
		if o.Tries >= triesMost {
			retry = "/doctor repairs it."
		}
		u.amend(o.Update, func(r *Receipt) {
			for _, step := range failed {
				r.owe(step, o.Failures[step], retry)
			}
		})
		return left, errors.New("Some of what the update owes could not be done: " + o.Failures[failed[0]])
	}
	os.Remove(u.owedPath(id))
	u.amend(o.Update, func(r *Receipt) {
		r.Completed = time.Now()
		r.Followups = slices.DeleteFunc(r.Followups, func(f Followup) bool {
			return slices.Contains([]string{stepDatabases, stepPrograms, stepChannel, "completion"}, f.Step)
		})
		if r.Outcome == Partial && len(r.Followups) == 0 && len(r.Actions) == 0 {
			r.Outcome = Success
		}
	})
	text := "icebath " + b.Shown() + " ran for the first time and settled what the update from " + o.From.Shown() + " owed."
	if o.Page != "" {
		text += " What changed: " + o.Page
	}
	u.emit(Event{Kind: Completed, Text: text, Version: b.Shown(), Update: o.Update})
	say(text)
	return nil, nil
}

// One step the update owes
func (u *Updater) settleStep(ctx context.Context, o owed, step string, say func(string)) error {
	switch step {
	case stepDatabases:
		if u.backups == nil {
			return nil
		}
		var broken []string
		for _, damage := range u.backups.AfterUpdate(ctx, say) {
			if damage.Restored == "" {
				broken = append(broken, fmt.Sprintf("%s of %s (%s)", damage.Title, profileSaid(damage.Profile), damage.Problem))
			}
		}
		if len(broken) > 0 {
			return fmt.Errorf("These databases failed their check and no good copy was found: %s. /backup restores one from a snapshot.",
				strings.Join(broken, "; "))
		}
	case stepPrograms:
		if !u.config.GetBool(updatesconfig.Programs) || u.packages == nil {
			return nil
		}
		return u.refreshPrograms(ctx, say)
	case stepChannel:
		adopted, err := u.adopt(o.Install, o.Program, o.Retired, o.Destination)
		if err != nil {
			return fmt.Errorf("The channel %s, which replaces the retired %s, could not be saved for this install: %w", o.Destination, o.Retired, err)
		}
		if adopted {
			say("This install follows " + o.Destination + " from now on, as " + o.Retired + " is retired into it.")
		}
	}
	return nil
}

// Why a step the update owes waits now, empty when it runs: bringing the programs to their pins fetches them with nobody asking, so it
// waits for the computer to be plugged in as On battery says of downloads, unless a user asked for it now, as the doctor's repair does
func (u *Updater) held(step string, now bool) string {
	if step != stepPrograms || !u.config.GetBool(updatesconfig.Programs) || u.packages == nil {
		return ""
	}
	if now {
		power.Release(power.Downloads, refreshing)
		return ""
	}
	return power.Waits(u.config, power.Downloads, refreshing)
}

// Profile in words, every profile for none
func profileSaid(profile string) string {
	if profile == "" {
		return "every profile"
	}
	return "the profile " + profile
}

// Brings the programs features installed to the versions this build pins: those installed at another version than their pin, and the
// Python sets built with older pins, but those the user worked out again for newer packages
func (u *Updater) refreshPrograms(ctx context.Context, say func(string)) error {
	programs, err := u.packages.List(u.config)
	if err != nil {
		return err
	}
	var names []string
	for _, p := range programs {
		if p.Standing == packages.Outdated && !p.Updated {
			names = append(names, p.Name)
		}
	}
	if len(names) == 0 {
		return nil
	}
	say("Bringing " + fmt.Sprint(len(names)) + " programs to the versions this build pins...")
	ok, err := u.packages.Install(ctx, u.config, packages.InstallArgs{Names: names}, reporter{say: say})
	if err != nil {
		return err
	}
	if !ok {
		return errors.New("Some programs could not be brought to the versions this build pins. /programs shows which, and Check there " +
			"tries again.")
	}
	return nil
}

// Reporter of the package manager that says its lines into the update log
type reporter struct {
	say func(string)
}

func (r reporter) Line(text string, _ packages.Tone) { r.say(text) }
func (r reporter) Status(string)                     {}
func (r reporter) Terminal() (bool, int)             { return false, 0 }

// Changes the receipt of the update as it is written, when it is still kept
func (u *Updater) amend(update string, change func(r *Receipt)) {
	r, ok := readReceipt(u.receipts(), update)
	if !ok || r.ID != update {
		return
	}
	change(&r)
	u.keep(&r)
}

// What the install owes, for the doctor and the status: the steps by what they do, and why each failed last or waits for the computer to
// be plugged in
func (u *Updater) Owed() (steps []string, why map[string]string, update string) {
	o, ok := u.owing(install.ID())
	if !ok {
		return nil, nil, ""
	}
	why = maps.Clone(o.Failures)
	if why == nil {
		why = map[string]string{}
	}
	maps.Copy(why, o.Held)
	return o.Steps, why, o.Update
}
