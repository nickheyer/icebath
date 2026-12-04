package config

import (
	"github.com/spf13/cast"

	"github.com/nickheyer/icebath/v2/internal/config"
)

// Section of how every chat app shows the work on a reply, as each app's own section has it: a value given here holds for every app that
// was given none of its own
const (
	EveryName = "display"
	EveryKey  = Key + "." + EveryName
)

// Key of the setting of the leaf for every chat app, such as Every(LeafStreaming)
func Every(leaf string) string {
	return Display(EveryName, leaf)
}

// Shown returns the leaf's value in force for the app, its setting following the every-app one.
// It is nil where the app's section has no such setting.
func Shown(cfg *config.Config, name, leaf string) any {
	_, own, known := cfg.Setting(Display(name, leaf))
	if !known {
		return nil
	}
	return cfg.Get(own.Key)
}

// ShownWritten returns the written value of the setting that Shown reads.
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

// The leaf as Shown has it, of a setting that is on or off. Unset where the app has no such setting
func ShownOn(cfg *config.Config, name, leaf string, unset bool) bool {
	value := Shown(cfg, name, leaf)
	if value == nil {
		return unset
	}
	return cast.ToBool(value)
}

// The leaf as Shown has it, of a setting of words. Empty where the app has no such setting
func ShownText(cfg *config.Config, name, leaf string) string {
	return cast.ToString(Shown(cfg, name, leaf))
}

// The leaf as Shown has it, of a setting of a list. None where the app has no such setting
func ShownList(cfg *config.Config, name, leaf string) []string {
	return cast.ToStringSlice(Shown(cfg, name, leaf))
}

// The leaf as Shown has it, of a setting of a whole number; 0 where the app has no such setting
func ShownCount(cfg *config.Config, name, leaf string) int {
	return cast.ToInt(Shown(cfg, name, leaf))
}
