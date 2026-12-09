package config

import (
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
)

// Owner of the keys under a prefix, which every write a user asks for of them goes through, such as a plugin whose settings name things
// it keeps or go together. Each is handed the full key as the settings keep it, the parts icebath declares spelled as declared and the names
// a user gives as they were written, and the value read, nil putting the default back
type Guard struct {
	// Why a value kept under the key can't be used, nil when it can: what a write of it would refuse. Nil takes every value
	Check func(cfg *Config, key string, value any) error
	// Checks a write as Check does and makes it itself, true when it did. false leaves it to the generic one, which a refusal stops. Nil
	// leaves every write Check takes to the generic one
	Write func(cfg *Config, key string, value any) (bool, error)
	// Checks and makes a write as Write does, and says something of it to the person, such as the keys a change of an address left behind:
	// the note goes to what hears the notes of the settings the write was made through (Noting) once the write is made. Used in place of
	// Write when set
	Noted func(cfg *Config, key string, value any) (note string, done bool, err error)
	// Checks that the entry under the key may be given the name to, and gives it that name itself, true when it did, such as an owner that
	// keeps more than the settings under the name. false leaves it to the generic rename, which a refusal stops. Nil checks the entry under
	// its new name with Check, as it reads once it is renamed, and leaves the rename to the generic one
	Rename func(cfg *Config, key, to string) (bool, error)
}

// Hands the writes a user asks for of the key and every key under it to the guard, the guard of the longest prefix taking a key. The
// prefix is a key icebath declares, which a key answers to in any case
func (c *Config) Guard(prefix string, guard Guard) {
	c.guardMu.Lock()
	defer c.guardMu.Unlock()
	if c.guards == nil {
		c.guards = map[string]Guard{}
	}
	c.guards[strings.TrimSpace(prefix)] = guard
}

// Settings whose writes hand each note a guard gives with a write it made to note (Guard.Noted): how a surface that makes a change says
// beside it what the owner of the key said of it. A nil note hands them to no one
func (c *Config) Noting(note func(text string)) *Config {
	noting := *c
	noting.noting = note
	return &noting
}

// Hands a note of a guard to what hears the notes of these settings, nothing for an empty note or no one hearing
func (c *Config) note(text string) {
	if text != "" && c.noting != nil {
		c.noting(text)
	}
}

// Guard of the key, false when none owns it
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

// Why the owner of the key refuses the value, nil when it takes it or no guard owns the key. Asked through a reading, the owner is handed
// the settings as they are, what the reading kept dropped first
func (c *Config) Refused(key string, value any) error {
	c.readAgain()
	key = c.Key(key)
	guard, ok := c.guard(key)
	if !ok || guard.Check == nil {
		return nil
	}
	return guard.Check(c, key, value)
}

// Saves the value as everything kept under the prefix, in one write, so that no reader sees half of a change of several keys under it; a
// view made Within writes it only while the prefix is kept
func (v View) Replace(value any) error {
	if v.config == nil || v.bare {
		return errors.New("config: nothing to keep under " + v.prefix)
	}
	return v.config.write(v.within, v.prefix, value)
}

// Refusal of a Merge into a table the file no longer holds
var ErrGone = errors.New("config: the table is gone")

// Sets the fields of the table under the prefix, nil taking one out, every other field as the file holds it at the moment of the write:
// the file is held from before the table is read until it is written, so no other write of the table, here or in another process, lands
// between them. The table is the file's own, as Edit hands it, so no value the administrator pins and no value of a session's layer is
// written into the file with it. ErrGone when the file holds no table there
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

// Gives the entry under the key the name to, the last part of the key put in its place, as a user asks for it: through the guard that owns
// the key, which checks it and may make the rename itself, otherwise checked under its new name by the guard's Check and made as Move makes
// it. Through a reading, what the reading kept is dropped before and after it, so the guard decides by the settings as they are. Refused
// with an *IgnoredError while this run leaves the settings files out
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

// Gives the entry under the key the name to in the settings of its scope, in place, past the guard of the key as Set writes, which is how
// the owner of a key makes a rename it checked itself, and as the layer keeps it: a config.yaml keeps the entry's place, its comments, its
// formatting, its anchor and every reference in it, Remote Config moves it in one change. Refused as Set refuses a write of either name: a
// lock of either, the administrator pinning anything under the old name, which would stay under it, and a config.yaml that does not read
// or parse. And refused when another entry holds the new name already. Nothing for an entry the settings hold nothing under. A rename
// through a reading is decided by the settings as they are, what the reading kept dropped before and after it. Refused with an
// *IgnoredError while this run leaves the settings files out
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

// Saves a value a user asked for under the key, nil removing it: through the guard that owns the key, which checks it and may make the
// write itself, otherwise as Set does. A note the guard gives with the write goes to what hears the notes of these settings (Noting) once
// the write is made. Through a reading, what the reading kept is dropped before and after it, so the guard decides by the settings as they
// are. Refused with an *IgnoredError while this run leaves the settings files out, before any guard is asked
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
