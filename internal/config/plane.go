package config

import (
	"context"
	"errors"
	"slices"
	"strings"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/config/credential"
	"github.com/nickheyer/icebath/v2/internal/config/remote"
)

// Settings of a profile Remote Config holds, every name as the plane spells it
type remoteLayer struct {
	profile *remote.Profile
}

func (r *remoteLayer) get(key keyPath) any {
	value, _ := lookup(r.profile.Doc(), key)
	return value
}

func (r *remoteLayer) holds(key keyPath) bool {
	_, ok := lookup(r.profile.Doc(), key)
	return ok
}

func (r *remoteLayer) all() map[string]any {
	return r.profile.Doc()
}

// Names of the mapping under the key in order of their names, as the plane keeps no order of its own
func (r *remoteLayer) order(key keyPath) []string {
	value, _ := lookup(r.profile.Doc(), key)
	m, _ := value.(map[string]any)
	return ordered(m, nil)
}

// Fetches the profile's settings again when the plane changed them. A failure keeps those loaded and is told, as a poll's is
func (r *remoteLayer) load() error {
	if err := r.profile.Refresh(context.Background()); err != nil {
		log.Warn().Err(err).Msg("Remote Config: refresh failed, keeping the loaded config")
	}
	return nil
}

// Saves the key at the profile's level, each part that keeps the spelling held spelled as the plane holds it, nil taking the key out and
// Null keeping no value there, which hides what a level above gives the key. A lock of a level above it refused as any locked key is
func (r *remoteLayer) set(key keyPath, value any) error {
	return r.apply([]planeWrite{{key: key, value: value}})
}

// One write of a group the profile's level takes as one change: the value under the key, nil taking the key out and Null keeping no value
// there, or with to the entry under the key given that name
type planeWrite struct {
	key   keyPath
	value any
	to    string
}

// Saves the writes at the profile's level as one change against the version read, in their order, so a reader finds all of them or none:
// refused whole for a lock or a value the plane refuses, read again and sent once more when another write came first. Each write is
// placed on what the ones before it left, so a key under an entry renamed earlier in the group is written under its new name, each part
// that keeps the spelling held spelled as the plane holds it. A rename of an entry the profile holds nothing under is no write, and one to a
// name another entry holds is refused before anything is sent
func (r *remoteLayer) apply(writes []planeWrite) error {
	_, err := r.applied(writes)
	return err
}

// Saves the writes as apply does, and gives the writes that put back what they replaced as the profile's level held it, the last first:
// a value taken out or replaced written again, a key held with no value as Null, a key that was not there taken out, and an entry renamed
// given its name back. Config.Null itself never reaches the plane: a value is Null there, a nil change of a key the plane keeps as null
func (r *remoteLayer) applied(writes []planeWrite) ([]planeWrite, error) {
	doc := r.profile.Doc()
	var changes []remote.Change
	var back []planeWrite
	for _, each := range writes {
		// A write or a rename inside an item of a list is a write of the whole list, as the plane writes no item of a list on its own
		in, through, err := throughList(doc, each.key)
		if err != nil {
			return nil, err
		}
		if through {
			whole, changed, err := in.changed(each.value, each.to)
			if err != nil {
				return nil, err
			}
			if !changed {
				continue
			}
			each = planeWrite{key: in.key, value: whole}
		} else if each.to == "" && each.value != nil {
			// A new mapping beside a name the profile holds with a dot is refused, as a config.yaml refuses it (*PhantomError)
			if err := phantom(doc, each.key); err != nil {
				return nil, err
			}
		}
		here := resolve(doc, each.key)
		at := here.parts
		before, held := lookup(doc, here)
		switch {
		case each.to != "":
			if !held {
				continue
			}
			target := here.clone()
			target.parts[len(target.parts)-1], target.match[len(target.match)-1] = each.to, exact
			if _, taken := lookup(doc, target); taken {
				return nil, &takenError{name: each.to}
			}
			placed(doc, here, nil, true)
			placed(doc, target, copied(before), false)
			changes = append(changes, remote.Change{Key: remote.Encode(target.parts), Value: copied(before)},
				remote.Change{Key: remote.Encode(at), Unset: true})
			back = append(back, planeWrite{key: target, to: at[len(at)-1]})
		case each.value == nil:
			if !held {
				continue
			}
			placed(doc, here, nil, true)
			changes = append(changes, remote.Change{Key: remote.Encode(at), Unset: true})
			back = append(back, planeWrite{key: here, value: restored(before)})
		default:
			value := nulled(each.value)
			placed(doc, here, copied(value), false)
			changes = append(changes, remote.Change{Key: remote.Encode(at), Value: value})
			if held {
				back = append(back, planeWrite{key: here, value: restored(before)})
			} else {
				back = append(back, planeWrite{key: here})
			}
		}
	}
	if len(changes) == 0 {
		return nil, nil
	}
	err := r.profile.Apply(context.Background(), changes)
	if locked, ok := errors.AsType[*remote.LockedError](err); ok {
		key := writes[0].key.String()
		if path, err := remote.Decode(locked.Path); err == nil {
			key = strings.Join(path, ".")
		}
		return nil, &LockedError{Key: key, By: ByRemote, Source: locked.Level}
	}
	if err != nil {
		return nil, err
	}
	slices.Reverse(back)
	return back, nil
}

// A value the plane held, as a write that puts it back sends it: one held with no value as Null, which the plane keeps as null
func restored(value any) any {
	if value == nil {
		return Null
	}
	return copied(value)
}

// Whether the part of the profile's settings at the path holds a secret as Remote Config judges a write, the path being the parts of the
// part's key with an item of a list under the key of its list: a part that a setting, or a field of a table's entries, declares Secret,
// and every part inside one, holds a secret, and a part they declare without it holds none. A part nothing declares is judged by its
// name, as the plane judges it
func (c *Config) planeSecret(path []string) bool {
	whole := strings.Join(path, ".")
	for n := len(path); n > 0; n-- {
		_, setting, ok := c.Setting(strings.Join(path[:n], "."))
		if !ok {
			continue
		}
		at := restore{setting: setting}
		for _, name := range path[n:] {
			if at.secret() {
				return true
			}
			// The fields of a record in a list follow the key of the list, as the plane names them
			if !at.entry && at.setting.Kind() == List && at.setting.Entry != nil {
				at = restore{setting: at.setting, entry: true}
			}
			next, declared := at.step(name)
			if !declared {
				return credential.Secret(whole)
			}
			at = next
		}
		if at.entry {
			return credential.Secret(whole)
		}
		return at.secret()
	}
	return credential.Secret(whole)
}

// Puts the value under the parts of the key in a tree of settings, making the mappings on the way, or with out takes the name at the end
// of the key out of it. A value on the way that is no mapping is replaced by one, as the plane replaces it
func placed(tree map[string]any, key keyPath, value any, out bool) {
	node := tree
	for i, part := range key.parts {
		name, ok := pickIn(node, part, key.match[i])
		if !ok {
			name = part
		}
		if i == len(key.parts)-1 {
			if out {
				delete(node, name)
			} else {
				node[name] = value
			}
			return
		}
		next, ok := node[name].(map[string]any)
		if !ok {
			if out {
				return
			}
			next = map[string]any{}
			node[name] = next
		}
		node = next
	}
}

// Moves what the profile's level holds under the key to the name to in one change, each part that keeps the spelling held spelled as the
// plane holds it, so no reader ever finds the entry under both names or under neither. A lock of a level above either refused as any locked
// key is. The plane keeps no order and no comments, so nothing else is kept but what the entry holds
func (r *remoteLayer) rename(key keyPath, to string, _ *declared) error {
	if _, through, err := throughList(r.profile.Doc(), key); err != nil || through {
		if err != nil {
			return err
		}
		return r.apply([]planeWrite{{key: key, to: to}})
	}
	from := resolve(r.profile.Doc(), key).parts
	if _, held := lookup(r.profile.Doc(), key); !held {
		return nil
	}
	target := append(slices.Clone(from[:len(from)-1]), to)
	err := r.profile.Move(context.Background(), remote.Encode(from), remote.Encode(target))
	if locked, ok := errors.AsType[*remote.LockedError](err); ok {
		return &LockedError{Key: key.String(), By: ByRemote, Source: locked.Level}
	}
	return err
}

func (r *remoteLayer) where() string   { return r.profile.Destination() }
func (r *remoteLayer) writable() error { return nil }

func (r *remoteLayer) stand() *stoodLayer {
	return &stoodLayer{layer: r, tree: r.profile.Doc(), locks: r.profile.Locks(), nulls: true}
}

// Level that locks the key or a key above it, each part of a lock matched as the key answers to names, so a lock written in another case
// than the key icebath declares still holds
func (r *remoteLayer) locked(key keyPath) string {
	for _, lock := range r.profile.Locks() {
		if covers(lock.Path, key) {
			return lock.Level
		}
	}
	return ""
}

// Whether the lock covers the key: its parts start the key's
func covers(lock []string, key keyPath) bool {
	return key.coveredBy(lock)
}
