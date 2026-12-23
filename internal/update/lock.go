package update

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/install"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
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
	where := "Another icebath process"
	switch install.Purpose(h.Purpose) {
	case install.Server:
		where = "icebath server"
	case install.Embedded:
		where = "Program with an embedded icebath server"
	}
	var about []string
	if h.PID > 0 {
		about = append(about, fmt.Sprintf("PID %d", h.PID))
	}
	if h.Profile != "" {
		about = append(about, "profile "+h.Profile)
	}
	said := where
	if len(about) > 0 {
		said += " (" + strings.Join(about, ", ") + ")"
	}
	said += " has been " + h.Doing
	if !h.Since.IsZero() {
		said += " for " + strs.Span(time.Since(h.Since).Truncate(time.Second))
	}
	return said + "."
}

// holding returns the holder of the update lock this process publishes while it is doing doing, with the purpose its presence records.
func (u *Updater) holding(doing string) holder {
	h := holder{PID: os.Getpid(), Doing: doing, Since: time.Now()}
	if here := u.presence(); here != nil {
		h.Purpose = string(here.Self().Purpose)
	}
	return h
}

// lockPath returns the installation update lock file path (automatically released on process exit).
func lockPath(id string) string {
	return filepath.Join(shared(id), "update.lock")
}

// holderPath returns the file that describes the holder of the update lock to the processes that find the lock held. It means something
// only while a live process holds the lock, and every holder publishes its own when it takes the lock, so it is written without waiting
// for the disk.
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
		err = fsx.Publish(holderPath(id), data, 0o600)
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
		// The holder has not published what it does yet, or its file cannot be read: what it is and since when are unknown.
		return holder{Doing: "updating"}, false
	}
	return h, true
}

// running reports whether a process holds the update lock, this one included (fsx.Holding). A holder it can judge by process ID and
// start time is judged without touching the lock, so a look at the status cannot keep an update from getting it, and a holder that
// ended without releasing the lock counts as gone, even after another program starts under its process ID. A holder in another PID
// namespace is settled by the kernel.
func running(id string) (holder, bool) {
	if _, held := fsx.Holding(lockPath(id)); !held {
		return holder{}, false
	}
	h, _ := readHolder(id)
	return h, true
}

// doing updates the current activity in the lock holder metadata.
func (h *holder) doing(id, what string) {
	h.Doing = what
	if data, err := json.Marshal(h); err == nil {
		fsx.Publish(holderPath(id), data, 0o600)
	}
}
