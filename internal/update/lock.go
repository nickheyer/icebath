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

// Who runs an update of an install
type holder struct {
	PID     int       `json:"pid"`
	Purpose string    `json:"purpose"`
	Profile string    `json:"profile"`
	Update  string    `json:"update"`
	Doing   string    `json:"doing"`
	Since   time.Time `json:"since"`
}

// The holder in words: what it does, where and since when
func (h holder) said() string {
	where := "another icebath terminal"
	if h.Purpose == "server" {
		where = "icebath server"
	}
	return fmt.Sprintf("%s (process %d, profile %s) is %s since %s ago.", where, h.PID, h.Profile, h.Doing,
		strs.Span(time.Since(h.Since).Truncate(time.Second)))
}

// Lock of the updates of an install, which one process holds while it updates, released by the system when it ends however it ends
func lockPath(id string) string {
	return filepath.Join(shared(id), "update.lock")
}

func holderPath(id string) string {
	return filepath.Join(shared(id), "holder.json")
}

// Takes the lock of the updates of the install for the holder; while another process holds it, who that is and a nil release
func lockUpdate(id string, h holder) (func(), *holder, error) {
	release, free, err := fsx.TryLock(lockPath(id))
	if err != nil {
		return nil, nil, fmt.Errorf("The lock of the updates of this icebath can't be taken: %w", err)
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

// Who holds the lock, as it wrote itself down
func readHolder(id string) (holder, bool) {
	var h holder
	data, err := os.ReadFile(holderPath(id))
	if err != nil || json.Unmarshal(data, &h) != nil {
		return holder{PID: 0, Doing: "updating", Since: time.Now()}, false
	}
	return h, true
}

// The update another process of the install runs now, false when none runs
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

// Writes down what the holder does now, for those who look
func (h *holder) doing(id, what string) {
	h.Doing = what
	if data, err := json.Marshal(h); err == nil {
		fsx.Write(holderPath(id), data, 0o600)
	}
}
