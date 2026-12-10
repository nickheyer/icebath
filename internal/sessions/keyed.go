package sessions

import "slices"

// Keying is implemented by registrants that index sessions by model_config keys.
// Alphanumeric-underscore keys with unique lowercase names get dedicated SQLite indexes; other keys fall back to table scans.
type Keying interface {
	KeyedConfig() []string
}

// KeyedConfig returns sorted, deduplicated model_config keys from all Keying registrants in this registry and nested registries.
func (r *Registry) KeyedConfig() []string {
	if r.host != nil && &r.host.Registry != r {
		return r.host.Registry.KeyedConfig()
	}
	keys := r.keyed()
	slices.Sort(keys)
	return slices.Compact(keys)
}

// keyed collects model_config keys from r and its nested registries.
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
