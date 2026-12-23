package config

import (
	"context"
	"errors"
	"slices"
	"strings"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/config/credential"
	"github.com/lotekrelay/icebath/v2/internal/config/remote"
)

// remoteLayer stores profile settings backed by Remote Config.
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

// order returns sorted map keys at key because Remote Config omits intrinsic key ordering.
func (r *remoteLayer) order(key keyPath) []string {
	value, _ := lookup(r.profile.Doc(), key)
	m, _ := value.(map[string]any)
	return ordered(m, nil)
}

// load refreshes settings from Remote Config, logging a warning and keeping cached state on failure.
func (r *remoteLayer) load() error {
	if err := r.profile.Refresh(context.Background()); err != nil {
		log.Warn().Err(err).Msg("Remote Config: refresh failed, keeping the loaded config")
	}
	return nil
}

// set writes value at key in Remote Config, using Null to mask inherited values.
func (r *remoteLayer) set(key keyPath, value any) error {
	return r.apply([]planeWrite{{key: key, value: value}})
}

// planeWrite represents a single write or rename operation in a Remote Config batch.
type planeWrite struct {
	key   keyPath
	value any
	to    string
}

// apply commits a batch of writes atomically against Remote Config.
func (r *remoteLayer) apply(writes []planeWrite) error {
	_, err := r.applied(writes)
	return err
}

// applied commits a batch of writes to Remote Config and returns inverse operations for rollback.
func (r *remoteLayer) applied(writes []planeWrite) ([]planeWrite, error) {
	doc := r.profile.Doc()
	var changes []remote.Change
	var back []planeWrite
	for _, each := range writes {
		// List element edits rewrite the entire list because Remote Config writes lists atomically.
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
			// Reject writes that would create a map alongside a dotted key (*PhantomError).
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

// restored converts a prior Remote Config value into a rollback payload, using Config.Null for explicit nulls.
func restored(value any) any {
	if value == nil {
		return Null
	}
	return copied(value)
}

// planeSecret reports whether path is a secret for Remote Config based on schema Secret flags or key naming.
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
			// Record fields inside a list inherit directly under the list key.
			if !at.entry && at.setting.Kind() == List && at.setting.Entry != nil {
				at = restore{setting: at.setting, entry: true}
			}
			next, declared := at.step(name)
			if !declared {
				return credential.Secret(whole, c.CredentialNames()...)
			}
			at = next
		}
		if at.entry {
			return credential.Secret(whole, c.CredentialNames()...)
		}
		return at.secret()
	}
	return credential.Secret(whole, c.CredentialNames()...)
}

// placed updates tree in memory for key (or deletes it when out is true).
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

// rename moves an entry to a new key atomically in Remote Config.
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

// locked returns the highest Remote Config lock level covering key, or "" if unlocked.
func (r *remoteLayer) locked(key keyPath) string {
	for _, lock := range r.profile.Locks() {
		if covers(lock.Path, key) {
			return lock.Level
		}
	}
	return ""
}

// covers reports whether lock path is a prefix of key.
func covers(lock []string, key keyPath) bool {
	return key.coveredBy(lock)
}
