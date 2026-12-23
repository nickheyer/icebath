// Package listing caches discovered models, voices, and downloadable files for speech, image, and video services.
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

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
)

// Fresh is the default cache lifetime before a listing is re-fetched.
const Fresh = 24 * time.Hour

// retry is the cooldown before retrying a failed listing fetch.
const retry = time.Minute

// ErrNone indicates the service has no listing endpoint and no values have been recorded from errors yet.
var ErrNone = errors.New("service does not publish a list and no accepted values have been recorded yet")

// ShapeError reports an unexpected response format from a listing endpoint.
type ShapeError struct {
	Label, Address string
}

func (e *ShapeError) Error() string {
	return fmt.Sprintf("%s returned an unexpected response format from %s", e.Label, e.Address)
}

// Unexpected logs an unrecognized listing response and returns a ShapeError.
func Unexpected(label, address string, reply any) error {
	shown, _ := json.Marshal(reply)
	if len(shown) > 2000 {
		shown = append(shown[:2000], "..."...)
	}
	log.Warn().Str("service", label).Str("url", address).RawJSON("reply", jsonOr(shown)).Msg("Service listing response has an unexpected format")
	return &ShapeError{Label: label, Address: address}
}

func jsonOr(raw []byte) []byte {
	if json.Valid(raw) {
		return raw
	}
	quoted, _ := json.Marshal(string(raw))
	return quoted
}

// Key builds a cache key from the service, list name, and source parameters, hashing sensitive inputs.
func Key(service, name string, source ...string) string {
	sum := sha256.Sum256([]byte(strings.Join(source, "\x00")))
	return service + "\x00" + name + "\x00" + hex.EncodeToString(sum[:8])
}

// Store caches service listings in the profile cache folder and deduplicates concurrent fetches.
type Store[T any] struct {
	// File is the cache filename inside the profile cache folder.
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

// kept represents one cached listing entry on disk.
type kept[T any] struct {
	At   time.Time `json:"at"`
	Rows []T       `json:"rows"`
	// Taught marks a listing inferred from an error response rather than a listing endpoint.
	Taught bool `json:"taught,omitempty"`
}

func (s *Store[T]) path(cfg *config.Config) string {
	return filepath.Join(cfg.ProfileDir(cfg.Profile()), "cache", s.File)
}

// Kept returns the cached listing for key and whether an entry exists.
func (s *Store[T]) Kept(cfg *config.Config, key string) ([]T, time.Time, bool) {
	all, err := fsx.ReadJSON[map[string]kept[T]](s.path(cfg))
	if err != nil {
		log.Debug().Err(err).Str("file", s.File).Msg("Could not read service listing cache")
	}
	entry, ok := all[key]
	return entry.Rows, entry.At, ok
}

// Put writes rows to the disk cache under key.
func (s *Store[T]) Put(cfg *config.Config, key string, rows []T, taught bool) {
	err := fsx.UpdateJSON(s.path(cfg), 0o600, func(all *map[string]kept[T]) error {
		if *all == nil {
			*all = map[string]kept[T]{}
		}
		(*all)[key] = kept[T]{At: time.Now(), Rows: rows, Taught: taught}
		return nil
	})
	if err != nil {
		log.Debug().Err(err).Str("file", s.File).Msg("Could not save service listing cache")
	}
}

// Get returns the listing for key, using fresh cached entries or fetching via read. Stale cached entries are returned on error.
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
		log.Debug().Err(err).Str("file", s.File).Msg("Service listing refresh failed, using cached copy")
		return rows, nil
	}
	return nil, err
}

// once deduplicates concurrent fetches for key and caches recent failures for retry.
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
		err = errors.New("service returned an empty list")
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

// Learned stores per-model metadata inferred from service responses and errors.
type Learned[T any] struct {
	// File is the cache filename inside the profile cache folder.
	File string
}

func (l Learned[T]) path(cfg *config.Config) string {
	return filepath.Join(cfg.ProfileDir(cfg.Profile()), "cache", l.File)
}

// Get returns the learned metadata for key, or the zero value if missing.
func (l Learned[T]) Get(cfg *config.Config, key string) T {
	all, err := fsx.ReadJSON[map[string]T](l.path(cfg))
	if err != nil {
		log.Debug().Err(err).Str("file", l.File).Msg("Could not read learned service metadata")
	}
	return all[key]
}

// All returns all learned metadata keyed by model.
func (l Learned[T]) All(cfg *config.Config) map[string]T {
	all, err := fsx.ReadJSON[map[string]T](l.path(cfg))
	if err != nil {
		log.Debug().Err(err).Str("file", l.File).Msg("Could not read learned service metadata")
	}
	return all
}

// Update atomically updates the learned metadata for key.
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
		log.Debug().Err(err).Str("file", l.File).Msg("Could not save learned service metadata")
	}
}
