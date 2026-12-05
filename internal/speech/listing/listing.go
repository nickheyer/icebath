// Package listing keeps what a speech, image or video service lists of itself: its models, voices and downloadable files, read from the
// service at run time and kept in the profile's cache folder, and what the service's refusals taught about each model.
package listing

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
)

// Fresh is how long a listing read from a service stands before the service is asked again, when its reader gives no time of its own.
const Fresh = 24 * time.Hour

// retry is how long a failed read stands before the service is asked again.
const retry = time.Minute

// ErrNone is the error of a listing that a service has no endpoint for and that no refusal has taught yet.
var ErrNone = errors.New("the service does not publish a list, and none of its replies has listed the accepted values yet")

// ShapeError is the error of a reply whose shape the reader does not know. The reader logged the reply, and it yields no rows.
type ShapeError struct {
	Label, Address string
}

func (e *ShapeError) Error() string {
	return fmt.Sprintf("%s answered %s in a form that icebath does not read", e.Label, e.Address)
}

// Unexpected logs a reply of an unknown shape and returns the error that a reader gives for it.
func Unexpected(label, address string, reply any) error {
	shown, _ := json.Marshal(reply)
	if len(shown) > 2000 {
		shown = append(shown[:2000], "..."...)
	}
	log.Warn().Str("service", label).Str("url", address).RawJSON("reply", jsonOr(shown)).Msg("A service's listing reply has an unknown shape, so it lists nothing")
	return &ShapeError{Label: label, Address: address}
}

func jsonOr(raw []byte) []byte {
	if json.Valid(raw) {
		return raw
	}
	quoted, _ := json.Marshal(string(raw))
	return quoted
}

// Key returns the cache key of a list: the service, the list's name and a digest of what the list depends on, such as the address it is
// read at and the key it is read with. The key itself is never kept.
func Key(service, name string, source ...string) string {
	sum := sha256.Sum256([]byte(strings.Join(source, "\x00")))
	return service + "\x00" + name + "\x00" + hex.EncodeToString(sum[:8])
}

// Store keeps the lists of one kind of row in a file of the profile's cache folder. One read of a list runs at a time, and a failed read
// stands for a minute before the service is asked again.
type Store[T any] struct {
	// File is the name of the cache file in the profile's cache folder.
	File string
	mu   sync.Mutex
	runs map[string]*run[T]
}

type run[T any] struct {
	done    chan struct{}
	running bool
	rows    []T
	err     error
	failed  time.Time
}

// kept is one list as the cache file holds it.
type kept[T any] struct {
	At   time.Time `json:"at"`
	Rows []T       `json:"rows"`
	// Taught marks a list that a refusal taught, which stands until another refusal or a listing replaces it.
	Taught bool `json:"taught,omitempty"`
}

func (s *Store[T]) path(cfg *config.Config) string {
	return filepath.Join(cfg.ProfileDir(cfg.Profile()), "cache", s.File)
}

// Kept returns the list on disk under the key, and whether there is one.
func (s *Store[T]) Kept(cfg *config.Config, key string) ([]T, time.Time, bool) {
	all, err := fsx.ReadJSON[map[string]kept[T]](s.path(cfg))
	if err != nil {
		log.Debug().Err(err).Str("file", s.File).Msg("A service listing cache could not be read")
	}
	entry, ok := all[key]
	return entry.Rows, entry.At, ok
}

// Put keeps rows on disk as the list under the key. taught marks a list that a refusal taught.
func (s *Store[T]) Put(cfg *config.Config, key string, rows []T, taught bool) {
	err := fsx.UpdateJSON(s.path(cfg), 0o600, func(all *map[string]kept[T]) error {
		if *all == nil {
			*all = map[string]kept[T]{}
		}
		(*all)[key] = kept[T]{At: time.Now(), Rows: rows, Taught: taught}
		return nil
	})
	if err != nil {
		log.Debug().Err(err).Str("file", s.File).Msg("A service listing could not be saved")
	}
}

// Get returns the list under the key. A copy on disk younger than fresh is returned directly. Otherwise read asks the service, and its rows
// are kept. When the read fails, the copy on disk stays in use, however old. read nil means the service has no listing endpoint: the list
// is whatever its refusals taught, and ErrNone while they taught nothing. refresh asks the service now.
func (s *Store[T]) Get(ctx context.Context, cfg *config.Config, key string, fresh time.Duration, refresh bool,
	read func(ctx context.Context) ([]T, error)) ([]T, error) {
	rows, at, held := s.Kept(cfg, key)
	if read == nil {
		if held {
			return rows, nil
		}
		return nil, ErrNone
	}
	if fresh <= 0 {
		fresh = Fresh
	}
	if held && !refresh && time.Since(at) < fresh {
		return rows, nil
	}
	got, err := s.once(ctx, key, refresh, read)
	if err == nil {
		s.Put(cfg, key, got, false)
		return got, nil
	}
	if held {
		log.Debug().Err(err).Str("file", s.File).Msg("A service listing could not be read again, so the copy on disk is used")
		return rows, nil
	}
	return nil, err
}

// once runs one read of the key at a time, and gives a failed read's error for a minute without asking again unless refresh.
func (s *Store[T]) once(ctx context.Context, key string, refresh bool, read func(ctx context.Context) ([]T, error)) ([]T, error) {
	s.mu.Lock()
	if s.runs == nil {
		s.runs = map[string]*run[T]{}
	}
	current := s.runs[key]
	switch {
	case current != nil && current.running:
		done := current.done
		s.mu.Unlock()
		select {
		case <-done:
			return current.rows, current.err
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	case current != nil && !refresh && time.Since(current.failed) < retry:
		failure := current.err
		s.mu.Unlock()
		return nil, failure
	}
	current = &run[T]{done: make(chan struct{}), running: true}
	s.runs[key] = current
	s.mu.Unlock()
	rows, err := read(ctx)
	if err == nil && len(rows) == 0 {
		err = errors.New("the service listed nothing")
	}
	s.mu.Lock()
	current.rows, current.err, current.running = rows, err, false
	close(current.done)
	if err != nil && ctx.Err() == nil {
		current.failed = time.Now()
	} else {
		delete(s.runs, key)
	}
	s.mu.Unlock()
	return rows, err
}

// Learned keeps, in a file of the profile's cache folder, what a service's replies and refusals taught about each of its models.
type Learned[T any] struct {
	// File is the name of the file in the profile's cache folder.
	File string
}

func (l Learned[T]) path(cfg *config.Config) string {
	return filepath.Join(cfg.ProfileDir(cfg.Profile()), "cache", l.File)
}

// Get returns what was learned under the key, the zero value when nothing was.
func (l Learned[T]) Get(cfg *config.Config, key string) T {
	all, err := fsx.ReadJSON[map[string]T](l.path(cfg))
	if err != nil {
		log.Debug().Err(err).Str("file", l.File).Msg("Learned service facts could not be read")
	}
	return all[key]
}

// All returns everything learned, by key, read once.
func (l Learned[T]) All(cfg *config.Config) map[string]T {
	all, err := fsx.ReadJSON[map[string]T](l.path(cfg))
	if err != nil {
		log.Debug().Err(err).Str("file", l.File).Msg("Learned service facts could not be read")
	}
	return all
}

// Update changes what was learned under the key.
func (l Learned[T]) Update(cfg *config.Config, key string, change func(learned *T)) {
	err := fsx.UpdateJSON(l.path(cfg), 0o600, func(all *map[string]T) error {
		if *all == nil {
			*all = map[string]T{}
		}
		learned := (*all)[key]
		change(&learned)
		(*all)[key] = learned
		return nil
	})
	if err != nil {
		log.Debug().Err(err).Str("file", l.File).Msg("A learned service fact could not be saved")
	}
}
