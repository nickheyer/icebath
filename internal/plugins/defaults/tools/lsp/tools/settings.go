package tools

import (
	"fmt"
	"reflect"
	"strings"
	"time"

	"github.com/spf13/cast"

	"github.com/nickheyer/icebath/v2/internal/config"
	lspconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/lsp/config"
	"github.com/nickheyer/icebath/v2/internal/tools"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Shortest idle time a server is stopped after, as the idle setting's help says; its setting can't hold it as its least, which would also
// raise the zero that means never
const minIdle = 30 * time.Second

// One entry of the servers setting, by id: as it is read for use, and as it is written, every ${NAME} kept, for what is shown of it
type serverEntry struct {
	id      string
	raw     map[string]any
	written map[string]any
}

// The language server settings of a profile as a service runs by them
type settings struct {
	enabled                   bool
	waitMode                  string
	wait, warmup, retry, idle time.Duration
	// A missing server is installed the first time a file needs it
	auto bool
	// Exclude globs, and whether the setting is no list, which keeps every workspace out
	excludes       []string
	excludeInvalid bool
	bundle         string
	entries        []serverEntry
	commands       map[string][]string
	envs           map[string]map[string]string
	inits          map[string]map[string]any
	disabled       map[string]bool
}

// Settings of the profile, the servers table read as its file writes it
func (m *Manager) read(cfg *config.Config) settings {
	s := settings{enabled: cfg.GetBool(lspconfig.Enabled), waitMode: cfg.GetString(lspconfig.WaitMode), wait: cfg.GetDuration(lspconfig.WaitTimeout),
		warmup: cfg.GetDuration(lspconfig.WarmupTimeout), retry: cfg.GetDuration(lspconfig.BrokenRetry), idle: cfg.GetDuration(lspconfig.IdleTimeout),
		auto: cfg.GetBool(lspconfig.InstallWhenNeeded), bundle: cfg.GetString(lspconfig.PowerShellBundle), commands: map[string][]string{},
		envs: map[string]map[string]string{}, inits: map[string]map[string]any{}, disabled: map[string]bool{}}
	if s.waitMode != lspconfig.WaitDocument && s.waitMode != lspconfig.WaitFull {
		s.waitMode = lspconfig.WaitDocument
	}
	if s.idle > 0 && s.idle < minIdle {
		s.idle = minIdle
	}
	excludes, ok := tools.Folders(cfg, lspconfig.ExcludeRoots)
	for i, pattern := range excludes {
		excludes[i] = fsx.ExpandHome(pattern)
	}
	s.excludes, s.excludeInvalid = excludes, !ok
	s.entries = fromSettings(cfg)
	for _, e := range s.entries {
		command := commandOf(e.raw[lspconfig.Command])
		// The command of a server icebath knows is the path of its program, which may hold what a shell would split or take away, such
		// as a space or a backslash: a path that is there is the program whole
		if text, ok := e.raw[lspconfig.Command].(string); ok && builtin(e.id) {
			if whole := fsx.ExpandHome(strings.TrimSpace(text)); whole != "" && fsx.Exists(whole) {
				command = []string{whole}
			}
		}
		if len(command) > 0 {
			s.commands[e.id] = command
		}
		if env, ok := e.raw[lspconfig.Env].(map[string]any); ok {
			vars := map[string]string{}
			for k, v := range env {
				vars[k] = fmt.Sprint(v)
			}
			s.envs[e.id] = vars
		}
		if init, ok := e.raw[lspconfig.Init].(map[string]any); ok {
			s.inits[e.id] = init
		}
		if truthy(e.raw[lspconfig.Disabled]) {
			s.disabled[e.id] = true
		}
	}
	return s
}

// Words of a server's command: a command line split as a shell splits it, or a list of words kept as written; none for any other value or
// a line that does not split
func commandOf(v any) []string {
	switch command := v.(type) {
	case string:
		words, err := strs.Shell(command)
		if err != nil {
			return nil
		}
		return words
	case []any:
		var words []string
		for _, part := range command {
			if word := fmt.Sprint(part); part != nil && word != "" {
				words = append(words, word)
			}
		}
		return words
	}
	return nil
}

// Whether a value written as on, yes, true or a number other than zero says so
func truthy(v any) bool {
	switch t := v.(type) {
	case bool:
		return t
	case string:
		return config.Yes(t)
	case int, int64, float64:
		return cast.ToFloat64(t) != 0
	}
	return false
}

// Whether two readings of the settings start the same service
func (s settings) same(other settings) bool { return reflect.DeepEqual(s, other) }

// Entries of the servers setting in the order the settings write them, their names as written, each read for use and as written
func fromSettings(cfg *config.Config) []serverEntry {
	table, _ := cfg.Get(lspconfig.Servers).(map[string]any)
	written, _ := cfg.Written(lspconfig.Servers).(map[string]any)
	var entries []serverEntry
	for _, id := range cfg.Order(lspconfig.Servers) {
		if raw, ok := table[id].(map[string]any); ok {
			as, _ := written[id].(map[string]any)
			entries = append(entries, serverEntry{id: id, raw: raw, written: as})
		}
	}
	return entries
}

// Items of a list of folders or patterns of them, empty ones left out, as tools.Folders reads them; false when the value is anything but a
// list of text. What the status of the servers shows of such a setting, read as it is written
func foldersOf(value any) ([]string, bool) {
	var items []any
	switch list := value.(type) {
	case nil:
	case []string:
		items = anyList(list)
	case []any:
		items = list
	default:
		return []string{}, false
	}
	out := []string{}
	for _, item := range items {
		folder, ok := item.(string)
		if !ok {
			return []string{}, false
		}
		if folder = strings.TrimSpace(folder); folder != "" {
			out = append(out, folder)
		}
	}
	return out, true
}

// A server's command line as a person wrote it, every ${NAME} kept: the line itself, or a list of words as a shell line; empty for any
// other value
func commandLineOf(v any) string {
	switch command := v.(type) {
	case string:
		return strings.TrimSpace(command)
	case []any:
		return strs.Quote(commandOf(command)...)
	}
	return ""
}
