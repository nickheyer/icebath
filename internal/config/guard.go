package config

import (
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
)

// Guard intercepts user writes and renames under a registered key prefix.
type Guard struct {
	// Check validates a value before write, and an error it returns rejects the write.
	Check func(cfg *Config, key string, value any) error
	// Write validates and performs the write directly, returning true if handled.
	Write func(cfg *Config, key string, value any) (bool, error)
	// Noted acts like Write and emits a user-facing note via Config.Noting. It takes precedence over Write.
	Noted func(cfg *Config, key string, value any) (note string, done bool, err error)
	// Rename validates and performs an entry rename directly, returning true if handled.
	Rename func(cfg *Config, key, to string) (bool, error)
}

// Guard registers a Guard for key prefix and its descendants, and the longest matching prefix wins.
func (c *Config) Guard(prefix string, guard Guard) {
	c.guardMu.Lock()
	defer c.guardMu.Unlock()
	if c.guards == nil {
		c.guards = map[string]Guard{}
	}
	c.guards[strings.TrimSpace(prefix)] = guard
}

// Noting returns a Config that forwards Guard.Noted messages to note.
func (c *Config) Noting(note func(text string)) *Config {
	noting := *c
	noting.noting = note
	return &noting
}

// note delivers a non-empty guard note to the configured listener.
func (c *Config) note(text string) {
	if text != "" && c.noting != nil {
		c.noting(text)
	}
}

// guard returns the Guard with the longest matching prefix for key.
func (c *Config) guard(key string) (Guard, bool) {
	c.guardMu.RLock()
	defer c.guardMu.RUnlock()
	var longest string
	var owner Guard
	found := false
	for prefix, guard := range c.guards {
		if (same(prefix, key, spelled) || below(key, prefix, spelled)) && len(prefix) > len(longest) {
			longest, owner, found = prefix, guard, true
		}
	}
	return owner, found
}

// Refused validates value against the Guard registered for key, flushing any cached read state first.
func (c *Config) Refused(key string, value any) error {
	c.readAgain()
	key = c.Key(key)
	guard, ok := c.guard(key)
	if !ok || guard.Check == nil {
		return nil
	}
	return guard.Check(c, key, value)
}

// Replace overwrites all settings under the view's prefix in a single write.
func (v View) Replace(value any) error {
	if v.config == nil || v.bare {
		return errors.New("config: nothing to keep under " + v.prefix)
	}
	return v.config.write(v.within, v.prefix, value)
}

// ErrGone is returned by View.Merge when the target table no longer exists in the file.
var ErrGone = errors.New("config: the table is gone")

// Merge atomically updates fields of the table under the view's prefix, deleting keys mapped to nil and returning ErrGone if missing.
func (v View) Merge(fields map[string]any) error {
	if v.config == nil || v.bare {
		return errors.New("config: nothing to keep under " + v.prefix)
	}
	return v.config.editAt(v.within, v.prefix, func(held any) (any, error) {
		stored, _ := held.(map[string]any)
		if stored == nil {
			return nil, ErrGone
		}
		entry := make(map[string]any, len(stored)+len(fields))
		maps.Copy(entry, stored)
		for name, value := range fields {
			if value == nil {
				delete(entry, name)
			} else {
				entry[name] = value
			}
		}
		return entry, nil
	})
}

// Rename renames the entry at key to to through any registered Guard, or falls back to Move.
func (c *Config) Rename(key, to string) error {
	c.readAgain()
	defer c.readAgain()
	if c.Ignored() {
		return &IgnoredError{}
	}
	key = c.Key(key)
	if err := KeyName(to); err != nil {
		return err
	}
	if guard, ok := c.guard(key); ok {
		switch {
		case guard.Rename != nil:
			if done, err := guard.Rename(c, key, to); done || err != nil {
				return err
			}
		case guard.Check != nil:
			renamed := splitKey(key)
			renamed[len(renamed)-1] = to
			if err := guard.Check(c, joinKey(renamed), c.Raw(key)); err != nil {
				return err
			}
		}
	}
	return c.Move(key, to)
}

// Move renames the entry at key to to directly in the backing store, bypassing Guards while still enforcing locks and pins.
func (c *Config) Move(key, to string) error {
	c.readAgain()
	defer c.readAgain()
	if c.Ignored() {
		return &IgnoredError{}
	}
	look := c.planner()
	path := look.path(key)
	if err := writableKey(path); err != nil {
		return err
	}
	if err := KeyName(to); err != nil {
		return err
	}
	if len(path.parts) < 2 {
		return fmt.Errorf("%s can't be renamed because it is not a table entry.", path.String())
	}
	target := keyPath{parts: slices.Clone(path.parts), match: slices.Clone(path.match)}
	target.parts[len(target.parts)-1] = to
	for _, each := range []keyPath{path, target} {
		if locked := c.lock(look, each); locked != nil {
			return locked
		}
	}
	if _, pinned := c.pinnedAt(path); pinned {
		return c.pinLock(path.String(), false)
	}
	if _, pinned := c.pinnedAt(target); pinned {
		return c.pinLock(target.String(), false)
	}
	store, err := c.store(path.String())
	if err != nil {
		return err
	}
	release, err := c.holding(store)
	if err != nil {
		return err
	}
	defer release()
	return store.rename(path, to, look.schema())
}

// Change writes value under key through any registered Guard, forwarding Guard.Noted messages via Noting.
func (c *Config) Change(key string, value any) error {
	c.readAgain()
	defer c.readAgain()
	if c.Ignored() {
		return &IgnoredError{}
	}
	key = c.Key(key)
	guard, ok := c.guard(key)
	if !ok {
		return c.Set(key, value)
	}
	switch {
	case guard.Noted != nil:
		note, done, err := guard.Noted(c, key, value)
		if err == nil && !done {
			err = c.Set(key, value)
		}
		if err == nil {
			c.note(note)
		}
		return err
	case guard.Write != nil:
		if done, err := guard.Write(c, key, value); done || err != nil {
			return err
		}
	case guard.Check != nil:
		if err := guard.Check(c, key, value); err != nil {
			return err
		}
	}
	return c.Set(key, value)
}
