package install

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"time"

	"github.com/nickheyer/icebath/v2/pkg/fsx"
)

// File of the settings folder that says, by install and by part of icebath, which install the first start settled there: what the first
// start after an install owes is owed again once an installer runs again or a package manager puts another version in place
const SettledName = "settled.json"

// Longest a part waits for another process of this settings folder that writes the record
const settledWait = 10 * time.Second

// Path of the record
func settledPath(settings string) string {
	return filepath.Join(settings, SettledName)
}

// Mark of the install a part settled, by install and part
type settledRecord map[string]map[string]string

func readSettled(settings string) settledRecord {
	record := settledRecord{}
	data, err := os.ReadFile(settledPath(settings))
	if err == nil {
		json.Unmarshal(data, &record)
	}
	return record
}

// Mark of the install of this process that what its first start owes keys on: when its installer finished, as its stamp says, otherwise,
// for a program a package manager or an image holds, the version and commit of this build, so each version it puts in place owes once.
// Empty for an install that owes nothing, such as a program built and copied by hand
func (i Install) mark() string {
	if i.Tree != "" && !i.Stamp.Completed.IsZero() {
		return i.Stamp.Completed.UTC().Format(time.RFC3339)
	}
	if i.Steward != "" {
		if b := Running(); b.Version != "" || b.Commit != "" {
			return b.Version + "@" + b.Commit
		}
	}
	return ""
}

// Whether the first start after the install owes the part something in the settings folder: an installer finished, or a package manager
// put this version in place, and no start of this settings folder settled it for the part yet
func (i Install) Owed(settings, part string) bool {
	mark := i.mark()
	return mark != "" && readSettled(settings)[i.ID][part] != mark
}

// Records that the part settled what the install owed it in the settings folder, until an installer finishes again
func (i Install) Settle(ctx context.Context, settings, part string) error {
	mark := i.mark()
	if mark == "" {
		return nil
	}
	release, err := fsx.Lock(ctx, settledPath(settings)+".lock", settledWait)
	if err != nil {
		return err
	}
	defer release()
	record := readSettled(settings)
	if record[i.ID] == nil {
		record[i.ID] = map[string]string{}
	}
	record[i.ID][part] = mark
	data, err := json.MarshalIndent(record, "", "  ")
	if err != nil {
		return err
	}
	return fsx.Write(settledPath(settings), data, 0o600)
}
