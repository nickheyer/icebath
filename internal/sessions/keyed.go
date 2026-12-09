package sessions

import "slices"

// Keying is a registrant that keeps a value of a whole conversation under a key of the session model settings and lists the sessions by
// it, such as the sessions that hold an inbox entry. The store keeps an index of the sessions that hold each key a registrant names, so a
// listing of the newest sessions with the key reads those sessions alone. A key has only letters, digits and underscores, and the store
// keeps no index for any other key, nor for a key that differs in letter case alone from a key it already keeps an index of, because SQLite
// reads index names without regard to case. Such a key is still listed, by reading the sessions without an index.
type Keying interface {
	KeyedConfig() []string
}

// KeyedConfig returns every model settings key that a registrant implementing Keying names, in this registry and in every registry nested
// in it, sorted and each once. A registry nested in the host asks the host registry.
func (r *Registry) KeyedConfig() []string {
	if r.host != nil && &r.host.Registry != r {
		return r.host.Registry.KeyedConfig()
	}
	keys := r.keyed()
	slices.Sort(keys)
	return slices.Compact(keys)
}

// keyed returns the keys that the registrants in this registry name, including the registrants in nested registries, as they name them
func (r *Registry) keyed() []string {
	var keys []string
	for _, registrant := range r.registrants {
		switch found := registrant.(type) {
		case *Registry:
			keys = append(keys, found.keyed()...)
		case Keying:
			keys = append(keys, found.KeyedConfig()...)
		}
	}
	return keys
}
