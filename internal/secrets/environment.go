package secrets

import (
	"bytes"
	"cmp"
	"context"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/config/credential"
	"github.com/lotekrelay/icebath/v2/internal/tools/redact"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Teller delivers one-time user notifications for a profile.
type Teller interface {
	TellIn(profile, text string)
}

// scope caches fetched secret values and .op.env fills for a profile.
type scope struct {
	mu     sync.Mutex
	ready  bool
	report Report
	// fills stores variables from the profile's .op.env.
	fills map[string]string
	// stamp, settled, and marked track the profile's secrets.stamp marker across processes.
	stamp   string
	settled bool
	marked  string
	// held records the last applied store values to detect changes across fetches.
	held atomic.Pointer[map[string]string]
	// stale marks the scope for re-fetch on the next read while keeping prior values until then.
	stale atomic.Bool
	// replaced is set under h.mu when Export or Delete replaces this scope.
	replaced bool
}

// keep updates redaction sources and notifies config if store values changed. Must hold s.mu.
func (s *scope) keep(h *Secrets, c *config.Config, env map[string]string) {
	values := maps.Clone(s.report.Values)
	masked := map[string]string{}
	for _, source := range s.report.Sources {
		for _, name := range source.Existing {
			if value := env[name]; value != "" {
				masked[name] = h.readable(c, name, value)
			}
		}
	}
	for name, value := range values {
		masked[name] = h.readable(c, name, value)
	}
	// Publish redaction sources before notifying config, holding h.mu so a replaced scope cannot overwrite a newer one.
	h.mu.Lock()
	replaced := s.replaced
	if !replaced {
		redact.Publish(c.Profile(), redact.SourcesOrigin, masked, redact.Least)
	}
	h.mu.Unlock()
	if replaced {
		return
	}
	was := s.held.Swap(&values)
	if was == nil && len(values) > 0 || was != nil && !maps.Equal(*was, values) {
		c.Freshened(c.Profile())
	}
}

// readable returns value as seen by profile programs, stripping non-ASCII characters from header credentials.
func (h *Secrets) readable(c *config.Config, name, value string) string {
	if !strings.ContainsFunc(value, outsideASCII) || !h.header(c, name) {
		return value
	}
	return strings.Map(func(r rune) rune {
		if outsideASCII(r) {
			return -1
		}
		return r
	}, value)
}

func outsideASCII(r rune) bool {
	return r > unicode.MaxASCII
}

// header reports whether name is used in an HTTP header (by credential suffix, Secret setting env, or ${NAME} reference in a Secret setting).
func (h *Secrets) header(c *config.Config, name string) bool {
	if credential.HeaderEnv(name) {
		return true
	}
	// Snapshot plain config once to avoid repeated section evaluation.
	plain := c.Plain().Reading()
	for _, section := range plain.Sections() {
		for _, setting := range section.Settings {
			if secretEnv(setting, false, name) {
				return true
			}
		}
	}
	return slices.ContainsFunc(plain.Readers(name), func(key string) bool { return secretKey(plain, key) })
}

// secretEnv reports whether setting or any nested entry field is marked Secret and reads env variable name.
func secretEnv(setting config.Setting, above bool, name string) bool {
	secret := above || setting.Secret
	if secret && slices.ContainsFunc(setting.Env, func(env string) bool { return sameVariable(env, name) }) {
		return true
	}
	if setting.Entry == nil {
		return false
	}
	return slices.ContainsFunc(setting.Entry.Fields, func(field config.Setting) bool { return secretEnv(field, secret, name) })
}

// sameVariable compares environment variable names (case-insensitively on Windows).
func sameVariable(a, b string) bool {
	return a == b || runtime.GOOS == "windows" && strings.EqualFold(a, b)
}

// secretKey reports whether any setting or nested part along key is marked Secret.
func secretKey(c *config.Config, key string) bool {
	parts := config.Parts(key)
	for i, part := range parts {
		parts[i] = config.Escape(part)
	}
	for n := len(parts); n > 0; n-- {
		_, setting, ok := c.Setting(strings.Join(parts[:n], "."))
		if !ok {
			continue
		}
		if setting.Secret {
			return true
		}
		for m := n + 1; m <= len(parts); m++ {
			if part, ok := setting.Part(strings.Join(parts[n:m], ".")); ok && part.Secret {
				return true
			}
		}
	}
	return false
}

// carried preserves previously applied values from stores that failed in the current fetch.
func carried(before, now Report) Report {
	failed := map[string]bool{}
	for _, source := range now.Sources {
		if !source.Result.OK() {
			failed[source.Name] = true
		}
	}
	for name, applied := range before.Applied {
		if _, set := now.Applied[name]; set || !failed[applied.Source] {
			continue
		}
		now.Values[name] = before.Values[name]
		now.Applied[name] = applied
	}
	return now
}

// stampPath returns the cross-process fetch marker file path for the profile.
func stampPath(c *config.Config) string {
	if name := c.Profile(); name != "" {
		return filepath.Join(c.ProfileDir(name), "cache", "secrets.stamp")
	}
	return ""
}

// Marks returns the profile's fetch marker path for config file watchers.
func (h *Secrets) Marks(c *config.Config) []string {
	if path := stampPath(c); path != "" {
		return []string{path}
	}
	return nil
}

// markOf reads the current fetch marker timestamp.
func markOf(path string) string {
	held, _ := os.ReadFile(path)
	return string(held)
}

// mark writes a new fetch marker timestamp and returns its file version if uncontested.
func mark(c *config.Config) string {
	path := stampPath(c)
	if path == "" {
		return ""
	}
	written := []byte(time.Now().UTC().Format(time.RFC3339Nano) + "\n")
	if err := fsx.Write(path, written, 0o600); err != nil {
		log.Debug().Err(err).Msg("The secret store fetch marker could not be written")
	}
	version := fsx.Version(path)
	if held, err := os.ReadFile(path); err != nil || !bytes.Equal(held, written) {
		return ""
	}
	return version
}

// scoped returns the fetched store report and .op.env fills for the profile, fetching if needed.
func (h *Secrets) scoped(c *config.Config) (Report, map[string]string) {
	// A profile a plugin runs elsewhere resolves none of its secret sources on this host: that backend writes the config naming them.
	if c.Away() != nil {
		return Report{}, gaps(c)
	}
	profile := c.Profile()
	for {
		h.mu.Lock()
		if !h.serving {
			// Skip store fetching before Serve is called.
			h.mu.Unlock()
			return Report{}, gaps(c)
		}
		s := h.scopes[profile]
		if s == nil {
			s = &scope{}
			h.scopes[profile] = s
		}
		ctx := h.base
		h.mu.Unlock()
		if ctx == nil {
			ctx = context.Background()
		}
		// Retry if Export or Delete replaced this scope while it was fetching.
		if report, fills, current := s.read(ctx, h, c); current {
			return report, fills
		}
	}
}

// read ensures the scope is populated and up to date, returning false if the scope was replaced.
func (s *scope) read(ctx context.Context, h *Secrets, c *config.Config) (Report, map[string]string, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !h.current(s) {
		return Report{}, nil, false
	}
	// Re-fetch if invalidated locally or if another process updated the stamp marker.
	stale := s.stale.Swap(false)
	path := stampPath(c)
	if stamp, _ := fsx.Settled(path); s.ready && (stale || stamp != s.stamp || !s.settled && markOf(path) != s.marked) {
		s.ready = false
	}
	if !s.ready {
		plain := c.Plain()
		s.stamp, s.settled = fsx.Settled(path)
		s.marked = markOf(path)
		s.fills = gaps(plain)
		env := h.unscoped(plain, s.fills)
		s.report = carried(s.report, h.apply(ctx, plain, env, false))
		s.ready = true
		s.keep(h, c, env)
		h.say(plain, s.report)
	}
	return s.report, s.fills, h.current(s)
}

// current reports whether s is still the active scope for its profile. Called while holding s.mu.
func (h *Secrets) current(s *scope) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return !s.replaced
}

// gaps returns fallback variables from .op.env and the binary-adjacent .env.
func gaps(c *config.Config) map[string]string {
	_, fill := c.Layers()
	return fill
}

// unscoped builds the profile environment without secret stores: process env, fallbacks, and .env.
func (h *Secrets) unscoped(c *config.Config, gaps map[string]string) map[string]string {
	env := c.ProcessEnv()
	for name, value := range gaps {
		if _, set := env[name]; !set {
			env[name] = value
		}
	}
	over, _ := c.Layers()
	maps.Copy(env, over)
	maps.Copy(env, c.Loaded())
	return env
}

// shown returns the active store value and source name for a variable if it is not shadowed by .env.
func (h *Secrets) shown(c *config.Config, report Report, dotenv map[string]string, name string) (string, string, bool) {
	applied, ok := report.Applied[name]
	if !ok {
		return "", "", false
	}
	if local, set := dotenv[name]; set && !applied.Authoritative && !h.Referenced(c, local) {
		return "", "", false
	}
	return report.Values[name], applied.Source, true
}

// Referenced reports whether value starts with an active store's URI scheme (such as op://).
func (h *Secrets) Referenced(c *config.Config, value string) bool {
	_, ok := h.resolver(c, value)
	return ok
}

// resolver returns the store with a URI scheme matching value, if any.
func (h *Secrets) resolver(c *config.Config, value string) (Source, bool) {
	value = strings.TrimLeftFunc(value, unicode.IsSpace)
	if !strings.Contains(value, "://") {
		return nil, false
	}
	for _, source := range h.all(c) {
		if scheme := source.Spec().Scheme; scheme != "" && strings.HasPrefix(value, scheme+"://") {
			return source, true
		}
	}
	return nil, false
}

// Lookup resolves a variable across stores, .env, process env, and fallback files,
// omitting unresolved store references used as header credentials.
func (h *Secrets) Lookup(c *config.Config, name string) (string, bool) {
	report, gaps := h.scoped(c)
	dotenv := c.Loaded()
	if value, _, ok := h.shown(c, report, dotenv, name); ok {
		return h.clean(c, name, value), true
	}
	value, ok := dotenv[name]
	if !ok {
		over, _ := c.Layers()
		value, ok = over[name]
	}
	if !ok {
		value, ok = c.LookupProcess(name)
	}
	if !ok {
		value, ok = gaps[name]
	}
	if !ok {
		return "", false
	}
	if source, referenced := h.resolver(c, value); referenced && h.header(c, name) {
		h.unresolved(c, name, source.Spec())
		return "", false
	}
	return h.clean(c, name, value), true
}

// unresolved warns once per profile and variable when a header credential contains an unresolved store reference.
func (h *Secrets) unresolved(c *config.Config, name string, spec Spec) {
	profile := c.Profile()
	key := profile + "/" + name + "/" + spec.Scheme + "://"
	h.mu.Lock()
	warned := h.warned[key]
	h.warned[key] = true
	h.mu.Unlock()
	if warned {
		return
	}
	store := cmp.Or(spec.Label, spec.Name)
	text := fmt.Sprintf("%s is an unresolved %s reference, so icebath left %s unset instead of sending the reference as a key. Check %s with /secrets status %s, or set %s directly.", name, store, name, store, spec.Name, name)
	log.Warn().Str("profile", profile).Msg(text)
	h.tell(profile, text)
}

// Environ returns the complete resolved environment map for the profile,
// omitting unresolved store references used as header credentials.
func (h *Secrets) Environ(c *config.Config) map[string]string {
	report, gaps := h.scoped(c)
	dotenv := c.Loaded()
	env := h.unscoped(c, gaps)
	applied := map[string]bool{}
	for name := range report.Applied {
		if value, _, ok := h.shown(c, report, dotenv, name); ok {
			env[name] = value
			applied[name] = true
		}
	}
	for name, value := range env {
		if !applied[name] {
			if source, referenced := h.resolver(c, value); referenced && h.header(c, name) {
				h.unresolved(c, name, source.Spec())
				delete(env, name)
				continue
			}
		}
		env[name] = h.clean(c, name, value)
	}
	return env
}

// Origin returns the short store name that supplied a variable, or "" if it came from .env or the process.
func (h *Secrets) Origin(c *config.Config, name string) string {
	report, _ := h.scoped(c)
	_, source, ok := h.shown(c, report, c.Dotenv(), name)
	if !ok {
		return ""
	}
	if found, known := h.Source(c, source); known {
		spec := found.Spec()
		return cmp.Or(spec.Short, spec.Label, source)
	}
	return source
}

// Report returns the latest store fetch report for the profile, fetching if needed.
func (h *Secrets) Report(c *config.Config) Report {
	report, _ := h.scoped(c)
	return report
}

// Serve enables secret store fetching for this process and sets the user notification teller.
func (h *Secrets) Serve(teller Teller) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if !h.serving {
		h.serving, h.teller = true, teller
	}
}

// Within sets the base context for background store fetches, ignoring cancellation.
func (h *Secrets) Within(ctx context.Context) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.base = context.WithoutCancel(ctx)
}

// Delete clears cached secrets, redaction state, and warning flags for profile.
func (h *Secrets) Delete(profile string) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if s := h.scopes[profile]; s != nil {
		s.replaced = true
	}
	delete(h.scopes, profile)
	redact.Publish(profile, redact.SourcesOrigin, map[string]string{}, redact.Least)
	delete(h.told, profile)
	maps.DeleteFunc(h.warned, func(key string, _ bool) bool { return strings.HasPrefix(key, profile+"/") })
	return nil
}

// Stop clears cached secrets for profile before renaming its directory.
func (h *Secrets) Stop(profile string) error {
	return h.Delete(profile)
}

// Reset invalidates the profile's secret cache across processes and runs a fresh fetch.
func (h *Secrets) Reset(c *config.Config) Report {
	h.Refresh(c.Profile())
	mark(c)
	return h.Report(c)
}

// Export applies synced store values onto the profile scope and notifies other processes.
func (h *Secrets) Export(c *config.Config, source string, values map[string]string) {
	// Serialize exports so concurrent syncs build on each other cleanly.
	h.exporting.Lock()
	defer h.exporting.Unlock()
	report, gaps := h.scoped(c)
	// Allocate non-nil maps when copying an empty report.
	pinned := Report{Sources: report.Sources, Conflicts: report.Conflicts, ConflictNames: report.ConflictNames,
		Values: map[string]string{}, Applied: map[string]Applied{}}
	maps.Copy(pinned.Values, report.Values)
	maps.Copy(pinned.Applied, report.Applied)
	for name, value := range values {
		pinned.Values[name] = value
		pinned.Applied[name] = Applied{Source: source, Authoritative: true}
	}
	env := h.unscoped(c.Plain(), gaps)
	// Lock the new scope before publishing it, because scope locks always precede h.mu.
	s := &scope{ready: true, report: pinned, fills: gaps}
	s.mu.Lock()
	defer s.mu.Unlock()
	h.mu.Lock()
	if old := h.scopes[c.Profile()]; old != nil {
		old.replaced = true
	}
	h.scopes[c.Profile()] = s
	h.mu.Unlock()
	// Update the fetch marker after installing the new scope so readers wait on s.mu instead of seeing a stale marker.
	s.stamp = mark(c)
	s.marked = markOf(stampPath(c))
	// Publish redaction sources before releasing s.mu.
	s.keep(h, c, env)
}

// clean strips non-ASCII characters from header credentials and warns the user once per variable.
func (h *Secrets) clean(c *config.Config, name, value string) string {
	if !strings.ContainsFunc(value, outsideASCII) || !h.header(c, name) {
		return value
	}
	var kept strings.Builder
	var odd []string
	stripped := 0
	for _, r := range value {
		if !outsideASCII(r) {
			kept.WriteRune(r)
			continue
		}
		stripped++
		label := fmt.Sprintf("U+%04X", r)
		if unicode.IsPrint(r) {
			label += " “" + string(r) + "”"
		}
		if len(odd) < 3 && !slices.Contains(odd, label) {
			odd = append(odd, label)
		}
	}
	profile := c.Profile()
	h.mu.Lock()
	warned := h.warned[profile+"/"+name]
	h.warned[profile+"/"+name] = true
	h.mu.Unlock()
	if !warned {
		text := fmt.Sprintf("%s contained %s that cannot be sent in HTTP headers: %s. icebath removed them from the key. This happens when a key is copied from a PDF, word processor, or web page that substitutes lookalike characters. If the provider rejects the key, copy it again from the provider website and set it in /providers, or edit the keys file in a plain text editor.", name,
			strs.Count(stripped, "character"), cmp.Or(strings.Join(odd, ", "), "unprintable characters"))
		log.Warn().Str("profile", profile).Msg(text)
		h.tell(profile, text)
	}
	return kept.String()
}

// tell delivers a notification through the configured Teller, if any.
func (h *Secrets) tell(profile, text string) {
	h.mu.Lock()
	teller := h.teller
	h.mu.Unlock()
	if teller != nil {
		teller.TellIn(profile, text)
	}
}

// say logs fetch results, errors, warnings, and conflicts, and notifies the user on the first fetch if any error or warning occurred.
func (h *Secrets) say(cfg *config.Config, report Report) {
	var lines []string
	trouble := len(report.Conflicts) > 0
	for _, source := range report.Sources {
		if n := len(source.Applied); n > 0 {
			lines = append(lines, fmt.Sprintf("%s set %s.", source.Label, strs.Count(n, "variable")))
		}
		if source.Result.Error != "" {
			trouble = true
			line := fmt.Sprintf("%s: %s", source.Label, strs.Sentence(source.Result.Error))
			if found, ok := h.Source(cfg, source.Name); ok {
				if hint := h.Remedy(cfg, found.Spec(), source.Result.Kind); hint != "" {
					line += " " + strs.Sentence(hint)
				}
			}
			lines = append(lines, line)
		}
		for _, warning := range source.Result.Warnings {
			trouble = true
			lines = append(lines, fmt.Sprintf("%s: %s", source.Label, strs.Sentence(warning)))
		}
	}
	lines = append(lines, report.Conflicts...)
	profile := cfg.Profile()
	for _, line := range lines {
		log.Info().Str("profile", profile).Msg(line)
	}
	h.mu.Lock()
	first := !h.told[profile]
	h.told[profile] = true
	h.mu.Unlock()
	if first && trouble {
		h.tell(profile, strings.Join(lines, "\n\n"))
	}
}
