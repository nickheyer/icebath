package config

import (
	"github.com/spf13/cast"

	"github.com/lotekrelay/icebath/v2/internal/config"
)

// Shared display defaults section keys; values set here apply to apps without their own override.
const (
	EveryName = "display"
	EveryKey  = Key + "." + EveryName
)

// Every returns the shared display setting key for a leaf across all chat apps (e.g., Every(LeafStreaming)).
func Every(leaf string) string {
	return Display(EveryName, leaf)
}

// Shown returns the effective display leaf value for an app, following shared defaults,
// or nil if the app does not define that leaf.
func Shown(cfg *config.Config, name, leaf string) any {
	_, own, known := cfg.Setting(Display(name, leaf))
	if !known {
		return nil
	}
	return cfg.Get(own.Key)
}

// ShownWritten returns the raw written value for the setting read by Shown.
func ShownWritten(cfg *config.Config, name, leaf string) any {
	_, own, known := cfg.Setting(Display(name, leaf))
	if !known {
		return nil
	}
	if _, tag := cfg.Followed(own, cfg.Raw(own.Key)); tag != "" {
		return cfg.Written(own.Follows)
	}
	return cfg.Written(own.Key)
}

// ShownOn returns a boolean display leaf value, or unset if the app does not define that leaf.
func ShownOn(cfg *config.Config, name, leaf string, unset bool) bool {
	value := Shown(cfg, name, leaf)
	if value == nil {
		return unset
	}
	return cast.ToBool(value)
}

// ShownText returns a string display leaf value, or empty if the app does not define that leaf.
func ShownText(cfg *config.Config, name, leaf string) string {
	return cast.ToString(Shown(cfg, name, leaf))
}

// ShownList returns a string-slice display leaf value, or nil if the app does not define that leaf.
func ShownList(cfg *config.Config, name, leaf string) []string {
	return cast.ToStringSlice(Shown(cfg, name, leaf))
}
