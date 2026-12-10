package update

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// holder identifies the process holding the installation update lock.
type holder struct {
	PID     int       `json:"pid"`
	Purpose string    `json:"purpose"`
	Profile string    `json:"profile"`
	Update  string    `json:"update"`
	Doing   string    `json:"doing"`
	Since   time.Time `json:"since"`
}

// said formats the lock holder summary.
func (h holder) said() string {
	where := "another icebath terminal"
	if h.Purpose == "server" {
		where = "icebath server"
	}
	return fmt.Sprintf("%s (PID %d, profile %s) has been %s for %s.", where, h.PID, h.Profile, h.Doing,
		strs.Span(time.Since(h.Since).Truncate(time.Second)))
}

// lockPath returns the installation update lock file path (automatically released on process exit).
func lockPath(id string) string {
	return filepath.Join(shared(id), "update.lock")
}

func holderPath(id string) string {
	return filepath.Join(shared(id), "holder.json")
}

// lockUpdate acquires the installation update lock or returns the current holder.
func lockUpdate(id string, h holder) (func(), *holder, error) {
	release, free, err := fsx.TryLock(lockPath(id))
	if err != nil {
		return nil, nil, fmt.Errorf("Failed to acquire update lock: %w", err)
	}
	if !free {
		other, _ := readHolder(id)
		return nil, &other, nil
	}
	data, err := json.Marshal(h)
	if err == nil {
		err = fsx.Write(holderPath(id), data, 0o600)
	}
	if err != nil {
		release()
		return nil, nil, err
	}
	return func() {
		os.Remove(holderPath(id))
		release()
	}, nil, nil
}

// readHolder loads the current update lock holder metadata.
func readHolder(id string) (holder, bool) {
	var h holder
	data, err := os.ReadFile(holderPath(id))
	if err != nil || json.Unmarshal(data, &h) != nil {
		return holder{PID: 0, Doing: "updating", Since: time.Now()}, false
	}
	return h, true
}

// running reports whether another process currently holds the update lock.
func running(id string) (holder, bool) {
	release, free, err := fsx.TryLock(lockPath(id))
	if err != nil {
		return holder{}, false
	}
	if free {
		release()
		return holder{}, false
	}
	h, _ := readHolder(id)
	return h, true
}

// doing updates the current activity in the lock holder metadata.
func (h *holder) doing(id, what string) {
	h.Doing = what
	if data, err := json.Marshal(h); err == nil {
		fsx.Write(holderPath(id), data, 0o600)
	}
}
