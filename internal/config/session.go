package config

// Layer represents per-session config overrides layered over files and below environment variables.
type Layer struct {
	Values map[string]any
	Bare   bool
}

// With returns a Config with session layer applied, or c unchanged if layer is nil.
func (c *Config) With(layer *Layer) *Config {
	return &Config{core: c.core, profile: c.profile, plain: c.plain, session: layer, making: c.making, batch: c.batch, noting: c.noting}
}

// layered returns the session layer override for key, or (nil, true) under a Bare layer or ICEBATH_IGNORE_USER_CONFIG.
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

// layerDecides returns the session layer value for path and whether the layer overrides the path.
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

// rebased merges a write through a session overlay onto the current backing store value using threeWay.
func (c *Config) rebased(look *finder, store layer, path keyPath, value any) (any, bool) {
	frozen, decides := c.layerDecides(path)
	if !decides {
		return value, true
	}
	// Under a Bare layer, exclude default-valued branches from the frozen snapshot.
	if c.session != nil && c.session.Bare {
		frozen = defaultBranch(frozen, look.defaultAt(path))
	}
	live := (&reading{look: look, path: path}).canon(store.get(path))
	merged := threeWay(anyLists(live), anyLists(value), anyLists(c.Written(path.String())), anyLists(frozen))
	return merged, !Equal(merged, live)
}

// anyLists converts []string slices to []any recursively for uniform comparison with file values.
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
