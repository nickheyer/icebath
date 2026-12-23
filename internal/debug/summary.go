package debug

import (
	"cmp"
	"context"
	"fmt"
	"maps"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/spf13/cast"

	"github.com/lotekrelay/icebath/v2/internal/config"
	debugconfig "github.com/lotekrelay/icebath/v2/internal/debug/config"
	"github.com/lotekrelay/icebath/v2/internal/gateway"
	gatewayconfig "github.com/lotekrelay/icebath/v2/internal/gateway/config"
	"github.com/lotekrelay/icebath/v2/internal/install"
	"github.com/lotekrelay/icebath/v2/internal/logs"
	"github.com/lotekrelay/icebath/v2/internal/monitoring"
	"github.com/lotekrelay/icebath/v2/internal/terminal"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	toolsconfig "github.com/lotekrelay/icebath/v2/internal/tools/config"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// summaryBanner heads every public summary so a reader of the paste knows what it holds and what it leaves out.
const summaryBanner = "[icebath debug summary: PUBLIC. Allowlisted fields only (versions, names icebath ships, setting names, " +
	"error counts); no log lines or message text. The masked report with logs stays on this computer unless /debug full shares it.]\n"

// Bounds of the public summary.
const (
	// Most rows in each count table
	summaryTop = 20
	// Deepest settings level whose keys are listed one by one
	shapeDepth = 2
)

// summaryLogs names the log files the public summary counts, all written by icebath itself under fixed names.
var summaryLogs = []string{logs.Main, logs.Errors, logs.Crashes}

var (
	// httpStatus matches an HTTP status code named in a log line.
	httpStatus = lazyRegexp(`(?i)\b(?:http|status(?:_code)?|error code)[\s:=]+([1-5]\d\d)\b`)
	// crashed matches the first line of a Go runtime crash in a plain-text log.
	crashed = lazyRegexp(`^(?:panic|fatal error): `)
)

// lazyRegexp compiles expr the first time it is asked for and returns that regexp on every call.
func lazyRegexp(expr string) func() *regexp.Regexp {
	return sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(expr) })
}

// chatApps lists the chat apps registered for a profile.
type chatApps interface {
	Platforms(cfg *config.Config) []gateway.Platform
}

// toolsets lists the toolsets icebath declares.
type toolsets interface {
	Toolsets() []tools.Toolset
}

// Summarizing hands over the chat app and toolset registries whose shipped names the public summary may print.
func (d *Debug) Summarizing(apps chatApps, sets toolsets) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.apps, d.sets = apps, sets
}

// Summarize builds the allowlisted public summary for cfg and keeps it under a share token, like Collect does for the full report.
func (d *Debug) Summarize(ctx context.Context, cfg *config.Config, lines int) Bundle {
	bundle := Bundle{Token: strs.Token(24), Made: time.Now(), Profile: cfg.Profile(),
		Parts: []Part{{Title: "Summary", Text: d.Summary(ctx, cfg, lines)}}}
	d.keep(bundle)
	return bundle
}

// Summary returns the allowlisted public summary for cfg: versions, the install kind, the names icebath ships for the chat apps and
// toolsets in use, the names of the settings that are set, and counts of warnings and errors from the recent log tail. It never holds
// a log line, message text, a setting value, a path, or a name a user or an extension chose, which are counted instead.
func (d *Debug) Summary(ctx context.Context, cfg *config.Config, lines int) string {
	if lines <= 0 {
		lines = d.config.GetInt(debugconfig.Lines)
	}
	lines = min(lines, debugconfig.LinesMost)
	d.mu.Lock()
	apps, sets := d.apps, d.sets
	d.mu.Unlock()
	out := []string{
		"--- icebath debug summary ---",
		"icebath:       " + version(),
		"go:            " + runtime.Version(),
		"os:            " + terminal.Host() + " " + runtime.GOARCH,
		"install_kind:  " + cmp.Or(string(install.Current().Method), "unknown"),
		"platforms:     " + platformNames(cfg, apps),
		"toolsets:      " + toolsetNames(cfg, sets),
		"",
		"settings keys (no values):",
	}
	tree := merged(cfg.Held(true), cfg.Held(false))
	if keys := shape(cfg, tree, "", 0); len(keys) > 0 {
		out = append(out, keys...)
	} else {
		out = append(out, "  (nothing set)")
	}
	out = append(out, d.counts(ctx, cfg, lines)...)
	out = append(out, "--- end summary ---")
	return summaryBanner + strings.Join(out, "\n") + "\n"
}

// version returns the release tag of the running binary, or a development build label with its short commit.
func version() string {
	running := install.Running()
	switch {
	case running.Published():
		return running.Shown()
	case running.Commit != "":
		return "development build " + strs.Head(running.Commit, 7)
	}
	return "development build"
}

// platformNames lists the enabled chat apps by name when icebath ships them, and counts the ones extensions add.
func platformNames(cfg *config.Config, apps chatApps) string {
	if apps == nil {
		return "unknown"
	}
	var names []string
	custom := 0
	for _, platform := range apps.Platforms(cfg) {
		switch {
		case !gateway.Wanted(cfg, platform):
		case cfg.Fixed(gatewayconfig.Platform(platform.Name)):
			names = append(names, platform.Name)
		default:
			custom++
		}
	}
	slices.Sort(names)
	return counted(slices.Compact(names), custom, "none")
}

// toolsetNames lists the toolsets the settings choose by name when icebath declares them, and counts custom toolsets and tool names.
func toolsetNames(cfg *config.Config, sets toolsets) string {
	var used []string
	places, _ := cfg.Get(toolsconfig.Places).(map[string]any)
	for _, place := range places {
		fields := cast.ToStringMap(place)
		used = append(used, cast.ToString(fields[toolsconfig.PlaceBase]))
		used = append(used, cast.ToStringSlice(fields[toolsconfig.PlaceOn])...)
		used = append(used, cast.ToStringSlice(fields[toolsconfig.PlaceOff])...)
	}
	if cfg.GetBool(toolsconfig.Held) {
		used = append(used, cfg.GetStringSlice(toolsconfig.Only)...)
	}
	used = slices.DeleteFunc(used, func(name string) bool { return strings.TrimSpace(name) == "" })
	if len(used) == 0 {
		return "(default)"
	}
	if sets == nil {
		return strs.Count(len(used), "name")
	}
	shipped := map[string]bool{}
	for _, set := range sets.Toolsets() {
		if !set.Own {
			shipped[set.Name] = true
		}
	}
	var names []string
	custom := 0
	for _, name := range used {
		if name = strings.TrimSpace(name); shipped[name] {
			names = append(names, name)
		} else {
			custom++
		}
	}
	slices.Sort(names)
	return counted(slices.Compact(names), custom, "none")
}

// counted joins names and adds the count of entries that were left unnamed.
func counted(names []string, custom int, none string) string {
	if custom > 0 {
		names = append(names, "+"+strconv.Itoa(custom)+" custom")
	}
	return cmp.Or(strings.Join(names, ", "), none)
}

// merged combines the shared settings tree with the profile's own, the profile winning where both set a key.
func merged(shared, own map[string]any) map[string]any {
	out := maps.Clone(shared)
	if out == nil {
		out = map[string]any{}
	}
	for key, value := range own {
		inner, nested := value.(map[string]any)
		if held, both := out[key].(map[string]any); nested && both {
			out[key] = merged(held, inner)
			continue
		}
		out[key] = value
	}
	return out
}

// shape lists the names of the stored settings under prefix, never their values. Only keys icebath registers are named; entries a
// user names (providers, servers, chats) and keys icebath does not know are counted.
func shape(cfg *config.Config, tree map[string]any, prefix string, depth int) []string {
	indent := strings.Repeat("  ", depth+1)
	var lines []string
	unknown := 0
	for _, name := range slices.Sorted(maps.Keys(tree)) {
		key := name
		if prefix != "" {
			key = prefix + "." + name
		}
		if !cfg.Fixed(key) {
			unknown++
			continue
		}
		_, _, setting := cfg.Setting(key)
		switch value := tree[name].(type) {
		case map[string]any:
			if !setting && depth < shapeDepth {
				lines = append(lines, indent+name+":")
				lines = append(lines, shape(cfg, value, key, depth+1)...)
			} else {
				lines = append(lines, indent+name+": {"+strs.Count(len(value), "entry")+"}")
			}
		case []any:
			lines = append(lines, indent+name+": ["+strs.Count(len(value), "item")+"]")
		case []string:
			lines = append(lines, indent+name+": ["+strs.Count(len(value), "item")+"]")
		default:
			lines = append(lines, indent+name)
		}
	}
	if unknown > 0 {
		lines = append(lines, indent+"(+"+strs.Count(unknown, "other key")+")")
	}
	return lines
}

// tally counts warnings and errors by level and component (keyed "level\tcomponent"), failure kinds, and HTTP status codes.
type tally struct {
	components map[string]int
	kinds      map[string]int
	codes      map[string]int
}

// counts returns the log section of the summary: per log a line count and level counts, then the combined tables. Only warning and
// error records and Go crash lines are mined; other lines add nothing but the line count.
func (d *Debug) counts(ctx context.Context, cfg *config.Config, lines int) []string {
	whole := int64(d.config.GetInt(debugconfig.Whole))
	out := []string{"", "logs (counts from the recent tail; no line text):"}
	all := tally{components: map[string]int{}, kinds: map[string]int{}, codes: map[string]int{}}
	var files []string
	for _, log := range d.status.Logs(cfg) {
		if slices.Contains(summaryLogs, filepath.Base(log.Path)) && !slices.Contains(files, log.Path) {
			files = append(files, log.Path)
		}
	}
	shared := logs.FolderIn(cfg.Dir())
	for _, path := range files {
		if ctx.Err() != nil {
			break
		}
		name := filepath.Base(path)
		label := name
		// The profile's own log and the shared log of the same name are told apart by where they live, never by a display title.
		if filepath.Dir(path) == shared && slices.ContainsFunc(files, func(other string) bool {
			return other != path && filepath.Base(other) == name
		}) {
			label += " (shared)"
		}
		snap, err := capture(path, whole, lines)
		if err != nil || strings.TrimSpace(snap.text) == "" {
			out = append(out, fmt.Sprintf("  %-28s absent or empty", label))
			continue
		}
		levels, scanned := all.add(last(snap.text, lines))
		var said []string
		for _, level := range []string{"warn", "error", "fatal"} {
			if levels[level] > 0 {
				said = append(said, level+" "+strconv.Itoa(levels[level]))
			}
		}
		out = append(out, fmt.Sprintf("  %-28s %s scanned; %s", label, strs.Count(scanned, "line"),
			cmp.Or(strings.Join(said, ", "), "no warnings or errors")))
	}
	out = append(out, "", "warnings and errors by component:")
	out = append(out, ranked(all.components, func(key string, n int) string {
		level, part, _ := strings.Cut(key, "\t")
		return fmt.Sprintf("  %-8s %-48s x%d", level, part, n)
	})...)
	out = append(out, "", "failure kinds (lines mentioning):")
	out = append(out, ranked(all.kinds, func(kind string, n int) string { return fmt.Sprintf("  %-56s x%d", kind, n) })...)
	out = append(out, "", "http status codes (lines mentioning):")
	codes := slices.Sorted(maps.Keys(all.codes))
	if len(codes) == 0 {
		out = append(out, "  none")
	}
	for _, code := range codes {
		out = append(out, fmt.Sprintf("  %s  x%d", code, all.codes[code]))
	}
	return out
}

// add counts one log tail into t and returns its per-level counts and its line count.
func (t tally) add(text string) (map[string]int, int) {
	levels := map[string]int{}
	lines := strings.Split(strings.TrimRight(text, "\n"), "\n")
	statusPattern := httpStatus()
	crashPattern := crashed()
	for _, line := range lines {
		line = strings.TrimSuffix(line, "\r")
		record, _ := logs.Parse(line)
		level := ""
		switch record.Level {
		case "warn", "error":
			level = record.Level
		case "fatal", "panic":
			level = "fatal"
		}
		if level == "" && crashPattern.MatchString(line) {
			level = "fatal"
		}
		if level == "" {
			continue
		}
		levels[level]++
		t.components[level+"\t"+component(record)]++
		said := record.Message
		for _, field := range record.Fields {
			if field.Name == "error" {
				said += " " + field.Value
			}
		}
		if kind := monitoring.Classify(said); kind != "" && kind != monitoring.Unknown {
			t.kinds[string(kind)]++
		}
		named := map[string]bool{}
		for _, match := range statusPattern.FindAllStringSubmatch(record.Line(), -1) {
			named[match[1]] = true
		}
		for code := range named {
			t.codes[code]++
		}
	}
	return levels, len(lines)
}

// component names the source package of an icebath record, or "(other)" for records written by anything else.
func component(record logs.Record) string {
	file, _, _ := strings.Cut(record.Caller, ":")
	if record.Component == "" || !strings.HasPrefix(file, "internal/") && !strings.HasPrefix(file, "pkg/") &&
		!strings.HasPrefix(file, "cmd/") {
		return "(other)"
	}
	return record.Component
}

// ranked formats the summaryTop largest counts, largest first, or "none".
func ranked(counts map[string]int, row func(key string, n int) string) []string {
	keys := slices.Collect(maps.Keys(counts))
	slices.SortFunc(keys, func(a, b string) int { return cmp.Or(cmp.Compare(counts[b], counts[a]), strings.Compare(a, b)) })
	if len(keys) == 0 {
		return []string{"  none"}
	}
	var out []string
	for _, key := range keys[:min(len(keys), summaryTop)] {
		out = append(out, row(key, counts[key]))
	}
	return out
}
