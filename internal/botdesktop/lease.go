package botdesktop

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
)

// Lease holder constants.
const (
	Agent = "agent"
	Human = "human"
)

const humanMessage = "A human has taken control of this desktop (possibly entering a credential). Screen actions and captures are blocked until control is returned. Explain what you need in your reply."

// HumanHasControl is returned when an agent action is blocked by a human lease.
type HumanHasControl struct{ Message string }

func (e *HumanHasControl) Error() string { return e.Message }

// Lease tracks who controls a profile's desktop. Epoch increments on every control change.
type Lease struct {
	Holder string `json:"holder"`
	// Viewer identifies the client that took the human lease (never exposed).
	Viewer string `json:"viewer_id,omitempty"`
	// Since is the Unix timestamp of the last control change.
	Since  float64 `json:"since"`
	Reason string  `json:"reason"`
	Epoch  int64   `json:"epoch"`
}

func now() float64 { return float64(time.Now().UnixNano()) / 1e9 }

// Hash returns a short SHA-256 prefix of the controlling viewer ID, or empty if none.
func (l Lease) Hash() string {
	if l.Viewer == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(l.Viewer))
	return hex.EncodeToString(sum[:])[:12]
}

func leasePath(cfg *config.Config) string { return filepath.Join(StateDir(cfg), "lease.json") }

// unreadableViewer is the viewer named by a lease read from an unreadable or corrupt file, which keeps the agent blocked until the next
// write repairs the file.
const unreadableViewer = "unreadable-lease"

// Controls reports whether viewer holds the human lease. The viewer an unreadable lease names never controls the screen, so no client
// gains input by choosing that ID while the file is damaged.
func (l Lease) Controls(viewer string) bool {
	return l.Holder == Human && viewer != "" && viewer != unreadableViewer && l.Viewer == viewer
}

// readLease reads the lease file, defaulting to Agent if missing or Human if unreadable.
func readLease(path string) Lease {
	raw, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return Lease{Holder: Agent, Since: now()}
	}
	corrupt := func(reason string) Lease {
		return Lease{Holder: Human, Viewer: unreadableViewer, Since: now(), Reason: reason}
	}
	if err != nil {
		return corrupt("lease file unreadable")
	}
	var l Lease
	if json.Unmarshal(bytes.TrimPrefix(raw, []byte("\xef\xbb\xbf")), &l) != nil || l.Holder != Agent && l.Holder != Human {
		return corrupt("lease file corrupt")
	}
	return l
}

func writeLease(path string, l Lease) error {
	data, err := json.Marshal(l)
	if err != nil {
		return err
	}
	return fsx.Write(path, data, 0o600)
}

// Lease returns the current desktop lease, releasing any abandoned human lease first.
func (d *Desktop) Lease(cfg *config.Config) Lease {
	d.abandoned(cfg)
	return readLease(leasePath(cfg))
}

// transition atomically updates the lease file under a cross-process lock and emits a Leased event.
func (d *Desktop) transition(cfg *config.Config, mutate func(*Lease) bool) (Lease, error) {
	path := leasePath(cfg)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return Lease{}, err
	}
	unlock, err := fsx.Lock(context.Background(), filepath.Join(filepath.Dir(path), "lease.lock"), -1)
	if err != nil {
		return Lease{}, err
	}
	l := readLease(path)
	changed := mutate(&l)
	if changed {
		l.Epoch++
		err = writeLease(path, l)
	}
	unlock()
	if err != nil || !changed {
		return l, err
	}
	d.leased(cfg, l)
	return l, nil
}

// Take transfers desktop control to viewer, keeping existing control by the same viewer.
func (d *Desktop) Take(cfg *config.Config, viewer, reason string) (Lease, error) {
	if viewer == unreadableViewer {
		return Lease{}, errors.New("That viewer ID is reserved. Take control with another viewer ID.")
	}
	d.Touch(cfg)
	return d.transition(cfg, func(l *Lease) bool {
		if l.Holder == Human && l.Viewer == viewer {
			return false
		}
		*l = Lease{Holder: Human, Viewer: viewer, Since: now(), Reason: reason, Epoch: l.Epoch}
		return true
	})
}

// Handback configures conditional lease release.
type Handback struct {
	Viewer string
	Unless bool
	Epoch  *int64
}

// Release returns desktop control to the agent if the epoch and viewer constraints match.
func (d *Desktop) Release(cfg *config.Config, h Handback) (Lease, error) {
	return d.transition(cfg, func(l *Lease) bool {
		switch {
		case h.Epoch != nil && l.Epoch != *h.Epoch:
			log.Info().Int64("epoch", *h.Epoch).Msg("bot-desktop lease: ignoring stale epoch release")
			return false
		case h.Unless && l.Holder == Human:
			log.Info().Msg("bot-desktop lease: ignoring bare release while a human has control")
			return false
		case h.Viewer != "" && l.Holder == Human && l.Viewer != h.Viewer:
			log.Info().Msg("bot-desktop lease: ignoring release from another viewer")
			return false
		case l.Holder == Agent:
			return false
		}
		*l = Lease{Holder: Agent, Since: now(), Epoch: l.Epoch}
		return true
	})
}

// HumanHolds reports whether a human currently controls the desktop.
func (d *Desktop) HumanHolds(cfg *config.Config) bool { return d.Lease(cfg).Holder == Human }

// Admit checks whether an agent action can proceed, returning HumanHasControl if blocked.
func (d *Desktop) Admit(cfg *config.Config) (int64, error) {
	l := d.Lease(cfg)
	if l.Holder == Human {
		return l.Epoch, &HumanHasControl{humanMessage}
	}
	return l.Epoch, nil
}

// Epoch returns the current lease epoch.
func (d *Desktop) Epoch(cfg *config.Config) int64 { return d.Lease(cfg).Epoch }
