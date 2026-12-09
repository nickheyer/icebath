package config

// What one session sets over the settings of its profile, such as what a launch of the command line asked for its run: values by key over
// the files and below the environment, and whether the files are left out, their defaults standing in for them
type Layer struct {
	Values map[string]any
	Bare   bool
}

// Settings of the same profile with the layer over them. A nil layer gives them as they are
func (c *Config) With(layer *Layer) *Config {
	return &Config{core: c.core, profile: c.profile, plain: c.plain, session: layer, making: c.making, batch: c.batch, noting: c.noting}
}

// Value the session's layer gives the key as the settings keep it, and whether it decides it: a value it sets, or nothing in place of the
// files under a bare layer. A run that leaves the settings files out (Ignored) reads every key the layer leaves as a bare layer reads it
func (c *Config) layered(key string) (any, bool) {
	if c.session != nil {
		if value, ok := c.session.Values[key]; ok {
			return value, true
		}
		if c.session.Bare {
			return nil, true
		}
	}
	return nil, c.Ignored()
}

// What the session's layer holds for the key as the settings keep it, and whether the layer decides the key: a value it sets at the key, or
// the part under the key of a table it sets above it, or nothing for a bare layer, which leaves the files out
func (c *Config) layerDecides(path keyPath) (any, bool) {
	if c.session == nil {
		return nil, false
	}
	for n := len(path.parts); n > 0; n-- {
		head := keyPath{parts: path.parts[:n], match: path.match[:n]}
		value, ok := c.session.Values[head.String()]
		if !ok {
			continue
		}
		if n == len(path.parts) {
			return copied(value), true
		}
		table, _ := value.(map[string]any)
		part, _ := lookup(table, keyPath{parts: path.parts[n:], match: path.match[n:]})
		return copied(part), true
	}
	if c.session.Bare {
		return map[string]any{}, true
	}
	return nil, false
}

// Value a write of the key lands, and whether it changes what the store holds. Through a session's layer that decides the key, the value
// was made from what the session read, so only what it changed from that is laid over what the store holds now (threeWay): an entry the
// session added is added, one it took out is taken out, and what was changed behind the session, here or in another process, stays, as
// does a table or a list taken out there. The layer's own value is what the session froze. The value as given otherwise
func (c *Config) rebased(look *finder, store layer, path keyPath, value any) (any, bool) {
	frozen, decides := c.layerDecides(path)
	if !decides {
		return value, true
	}
	// A bare layer's view is the defaults with the layer's own values over them: what of it is still a default was never the operator's
	if c.session != nil && c.session.Bare {
		frozen = defaultBranch(frozen, look.defaultAt(path))
	}
	live := (&reading{look: look, path: path}).canon(store.get(path))
	merged := threeWay(anyLists(live), anyLists(value), anyLists(c.Written(path.String())), anyLists(frozen))
	return merged, !Equal(merged, live)
}

// Copy of a value with every list of text in it a list of anything, as a file holds a list, so values read from a file and from a setting
// compare item for item
func anyLists(value any) any {
	switch v := value.(type) {
	case []string:
		out := make([]any, len(v))
		for i, item := range v {
			out[i] = item
		}
		return out
	case []any:
		out := make([]any, len(v))
		for i, item := range v {
			out[i] = anyLists(item)
		}
		return out
	case map[string]any:
		out := make(map[string]any, len(v))
		for name, item := range v {
			out[name] = anyLists(item)
		}
		return out
	}
	return value
}
