package tools

import (
	"fmt"
	"reflect"
	"strings"
	"time"

	"github.com/spf13/cast"

	"github.com/lotekrelay/icebath/v2/internal/config"
	lspconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/lsp/config"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// serverEntry stores resolved and unexpanded settings for one configured server.
type serverEntry struct {
	id      string
	raw     map[string]any
	written map[string]any
}

// settings stores the parsed LSP configuration for a profile.
type settings struct {
	enabled                   bool
	waitMode                  string
	wait, warmup, retry, idle time.Duration
	// Auto-install missing servers on first use.
	auto bool
	// Exclusion glob patterns and whether the exclude setting had an invalid type.
	excludes       []string
	excludeInvalid bool
	bundle         string
	entries        []serverEntry
	commands       map[string][]string
	envs           map[string]map[string]string
	inits          map[string]map[string]any
	disabled       map[string]bool
}

// read parses LSP settings for cfg's profile.
func (m *Servers) read(cfg *config.Config) settings {
	s := settings{enabled: cfg.GetBool(lspconfig.Enabled), waitMode: cfg.GetString(lspconfig.WaitMode), wait: cfg.GetDuration(lspconfig.WaitTimeout),
		warmup: cfg.GetDuration(lspconfig.WarmupTimeout), retry: cfg.GetDuration(lspconfig.BrokenRetry), idle: cfg.GetDuration(lspconfig.IdleTimeout),
		auto: cfg.GetBool(lspconfig.InstallWhenNeeded), bundle: cfg.GetPath(lspconfig.PowerShellBundle), commands: map[string][]string{},
		envs: map[string]map[string]string{}, inits: map[string]map[string]any{}, disabled: map[string]bool{}}
	if s.waitMode != lspconfig.WaitDocument && s.waitMode != lspconfig.WaitFull {
		s.waitMode = lspconfig.WaitDocument
	}
	excludes, ok := tools.Folders(cfg, lspconfig.ExcludeRoots)
	for i, pattern := range excludes {
		excludes[i] = fsx.ExpandHome(pattern)
	}
	s.excludes, s.excludeInvalid = excludes, !ok
	s.entries = fromSettings(cfg)
	for _, e := range s.entries {
		command := commandOf(e.raw[lspconfig.Command])
		// For built-in servers, treat an existing file path as a single executable rather than shell-splitting it.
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

// commandOf parses a command setting from a shell-quoted string or string slice.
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

// truthy reports whether v represents a true boolean, affirmative string, or non-zero number.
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

// same reports whether two settings snapshots are identical.
func (s settings) same(other settings) bool { return reflect.DeepEqual(s, other) }

// fromSettings returns ordered server entries with both resolved and unexpanded maps.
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

// foldersOf parses a list of folder strings, returning false if value is not a string slice.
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

// commandLineOf formats an unexpanded command setting as a shell-quoted string.
func commandLineOf(v any) string {
	switch command := v.(type) {
	case string:
		return strings.TrimSpace(command)
	case []any:
		return strs.Quote(commandOf(command)...)
	}
	return ""
}
