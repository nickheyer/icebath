package config

import (
	"path/filepath"
	"sync"

	"github.com/lotekrelay/icebath/v2/pkg/fsx"
)

// AwayFolder is the folder under the data folder that holds a marker for each profile a plugin runs somewhere other than this host.
const AwayFolder = "profiles_run_elsewhere"

// Away explains why this host does not run a profile: a plugin runs the profile's whole backend elsewhere and writes its folder there,
// so nothing on this host loads its keys or starts the commands its files name.
type Away interface {
	// Error returns the refusal for running the profile on this host.
	Error() string
	// Keys returns the line shown where the profile's keys are listed.
	Keys() string
}

// awayState holds the check that finds a profile's run-elsewhere marker and the answers it gave, per profile.
type awayState struct {
	mu    sync.Mutex
	check func(home string) Away
	kept  map[string]keptAway
}

// keptAway is one profile's answer, valid while the marker folder and the profiles folder keep the versions it was found with.
type keptAway struct {
	stamp string
	away  Away
}

// UseAway hands over the check that returns why a plugin runs the profile whose folder is home elsewhere, or nil when it runs here.
func (c *Config) UseAway(check func(home string) Away) {
	c.away.mu.Lock()
	defer c.away.mu.Unlock()
	c.away.check, c.away.kept = check, map[string]keptAway{}
}

// Away returns why a plugin runs c's profile somewhere other than this host, or nil when the profile runs here. While it is away this
// host reads none of the profile's .env, .op.env or secret stores and starts none of the commands its files name. The answer is kept
// until a marker is added or removed or a profile folder is replaced, which change the versions of those two folders, and a reading
// asks only once.
func (c *Config) Away() Away {
	return keep(c.standing(), topic{kind: "away", name: c.Profile()}, c.findAway)
}

// findAway asks the check about c's profile, reusing the answer it gave while neither folder changed.
func (c *Config) findAway() Away {
	name := c.Profile()
	c.away.mu.Lock()
	check := c.away.check
	c.away.mu.Unlock()
	if check == nil || name == "" {
		return nil
	}
	markers, markersSettled := fsx.Settled(filepath.Join(c.dir, AwayFolder))
	homes, homesSettled := fsx.Settled(filepath.Join(c.dir, profiles))
	stamp := markers + "\x00" + homes
	c.away.mu.Lock()
	kept, ok := c.away.kept[name]
	c.away.mu.Unlock()
	if ok && kept.stamp == stamp {
		return kept.away
	}
	away := check(c.ProfileDir(name))
	// Only "runs here" is kept: a folder changed within the file system's timestamp precision may change again unseen, and an away
	// answer (a marker, or a marker folder that could not be read) is asked again at every read, so clearing it is seen at once.
	if away == nil && markersSettled && homesSettled {
		c.away.mu.Lock()
		c.away.kept[name] = keptAway{stamp: stamp, away: away}
		c.away.mu.Unlock()
	}
	return away
}

// Loaded returns the variables of the profile's .env that this host takes values from: none while a plugin runs the profile elsewhere,
// since that backend writes the file, and the file's variables otherwise. Writers that ask what the file holds before replacing a line
// read Dotenv.
func (c *Config) Loaded() map[string]string {
	if c.Away() != nil {
		return nil
	}
	return c.Dotenv()
}

// Pinned returns the value an administrator pinned at key, and whether one is pinned. A profile a plugin runs elsewhere takes the
// settings that choose how this host starts programs for it only from a pin, since that backend writes the profile's own config.
func (c *Config) Pinned(key string) (any, bool) {
	return c.pinnedAt(c.planner().path(key))
}
