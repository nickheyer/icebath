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

// Value of the leaf of how the chats of the app of the name show the work on a reply: the value given the app itself, in its section, by
// its variable or by a pin, else the one given every chat app, else the default of the app; nil where the section of the app has no such
// setting, as an app without the words of Has.Words has none for them
func Shown(cfg *config.Config, name, leaf string) any {
	return shown(cfg, name, leaf, cfg.Get)
}

// The leaf as Shown has it, as the person wrote it: each reference to a variable kept in its place, as what is said to a person reads it
func ShownWritten(cfg *config.Config, name, leaf string) any {
	return shown(cfg, name, leaf, cfg.Written)
}

// The leaf as Shown has it, read the way read reads a key
func shown(cfg *config.Config, name, leaf string, read func(string) any) any {
	_, own, known := cfg.Setting(Display(name, leaf))
	if !known {
		return nil
	}
	if source, _ := cfg.Source(own); source != config.FromDefault {
		return read(own.Key)
	}
	if _, every, ok := cfg.Setting(Every(leaf)); ok {
		if source, _ := cfg.Source(every); source != config.FromDefault {
			return read(every.Key)
		}
	}
	return read(own.Key)
}

// The leaf as Shown has it, of a setting that is on or off; unset where the app has no such setting
func ShownOn(cfg *config.Config, name, leaf string, unset bool) bool {
	value := Shown(cfg, name, leaf)
	if value == nil {
		return unset
	}
	return cast.ToBool(value)
}

// The leaf as Shown has it, of a setting of words; empty where the app has no such setting
func ShownText(cfg *config.Config, name, leaf string) string {
	return cast.ToString(Shown(cfg, name, leaf))
}

// The leaf as Shown has it, of a setting of a list; none where the app has no such setting
func ShownList(cfg *config.Config, name, leaf string) []string {
	return cast.ToStringSlice(Shown(cfg, name, leaf))
}

// The leaf as Shown has it, of a setting of a whole number; 0 where the app has no such setting
func ShownCount(cfg *config.Config, name, leaf string) int {
	return cast.ToInt(Shown(cfg, name, leaf))
}
