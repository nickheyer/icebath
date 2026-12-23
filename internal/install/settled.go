package install

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"time"

	"github.com/lotekrelay/icebath/v2/pkg/fsx"
)

// SettledName is the settings file tracking which post-install tasks have completed per install ID and component.
const SettledName = "settled.json"

// Maximum time to wait for the settled file lock.
const settledWait = 10 * time.Second

// settledPath returns the path to settled.json in settings.
func settledPath(settings string) string {
	return filepath.Join(settings, SettledName)
}

// settledRecord maps install ID and component name to the completed install marker.
type settledRecord map[string]map[string]string

func readSettled(settings string) settledRecord {
	record := settledRecord{}
	data, err := os.ReadFile(settledPath(settings))
	if err == nil {
		json.Unmarshal(data, &record)
	}
	return record
}

// mark returns the unique install marker (installer timestamp or version@commit) used to detect post-install work, or empty for unmanaged builds.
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

// Owed reports whether post-install tasks for part still need to run in settings.
func (i Install) Owed(settings, part string) bool {
	mark := i.mark()
	return mark != "" && readSettled(settings)[i.ID][part] != mark
}

// Settle marks post-install tasks for part as completed in settings.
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
