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

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/config/credential"
	"github.com/nickheyer/icebath/v2/internal/tools/redact"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Where the user on a profile is told something once: a window on the profile shows it, a command of it prints it as it ends
type Teller interface {
	TellIn(profile, text string)
}

// What the stores supplied one profile, fetched the first time any variable of it is read and again once any process fetched them since
type scope struct {
	mu     sync.Mutex
	ready  bool
	report Report
	// Variables of the profile's .op.env
	fills map[string]string
	// Version of the profile's mark of fetches as this fetch saw it, whether it was settled then (fsx.Settled), and what the mark held: a
	// mark rewritten within the same tick of its times can keep its version, so while it was not settled what it holds tells
	stamp   string
	settled bool
	marked  string
	// Values the stores supplied as the last fetch or sync left them, which tell whether the next one changed them
	held atomic.Pointer[map[string]string]
	// Set when the stores are to be fetched again on the next read, the report of before kept until then, so what a store that fails in
	// that fetch set stays
	stale atomic.Bool
	// Set under the lock of the host once Export or Delete took the scope from its profile: it publishes nothing from then on, and a read of
	// it reads the scope that replaced it
	replaced bool
}

// Keeps the values the stores supplied, has every scrub mask them as the profile's secret source values, and tells the settings, before
// anything reads them, when they are other values than before. What is masked is each value as a program of the profile gets it: a
// credential without the characters outside ASCII that clean takes out, and for a variable a store supplied that env, the variables the
// profile has without its stores, held already, the value env holds. Called under the lock of the scope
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
	// Published before the settings are told, so the logs and every scrub mask the values before anything reads them, and under the lock of
	// the host, as Export and Delete replace a scope, so a scope replaced while it fetched never publishes over what replaced it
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

// The value of the variable as a program of the profile gets it: a credential without the characters outside ASCII, which clean takes out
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

// Whether the value of the variable goes into a header of a request, which carries ASCII alone: a name ending in _API_KEY, _TOKEN or
// _SECRET, a variable a setting declared Secret reads before its file, or one whose ${NAME} a setting declared Secret holds. The settings
// are read without the stores, so the environment never asks itself, and alike for every session of the profile, as its scope is one
func (h *Secrets) header(c *config.Config, name string) bool {
	if credential.HeaderEnv(name) {
		return true
	}
	// One reading makes the sections that come and go once for every key asked below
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

// Whether the setting, or a field of its entries, is declared Secret, itself or by a setting it is part of, and reads the variable before
// its file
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

// Whether two names name one variable: alike, or on Windows alike in any case
func sameVariable(a, b string) bool {
	return a == b || runtime.GOOS == "windows" && strings.EqualFold(a, b)
}

// Whether the settings declare the part at the key Secret: a setting at the key or above it, or a part of the entries of a table or of the
// records of a list at the key or above it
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

// The report of a fetch with what each store that failed in it set the time before kept, as an outage of a store is no revocation of what
// it set. A variable a store set in this fetch keeps that store's value, and a store no longer enabled, which is in no report of the fetch,
// keeps nothing of before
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

// File in the profile's folder that every process rewrites as it fetches the profile's stores again or a sync sets their values, so the
// others fetch them again too
func stampPath(c *config.Config) string {
	if name := c.Profile(); name != "" {
		return filepath.Join(c.ProfileDir(name), "cache", "secrets.stamp")
	}
	return ""
}

// The profile's mark of fetches, which a follower of the settings looks at too, as the variables change once another process rewrote it
func (h *Secrets) Marks(c *config.Config) []string {
	if path := stampPath(c); path != "" {
		return []string{path}
	}
	return nil
}

// What the profile's mark of fetches at the path holds, empty when it is not there: each mark writes the moment it was made
func markOf(path string) string {
	held, _ := os.ReadFile(path)
	return string(held)
}

// Rewrites the profile's mark of fetches: its version afterwards, empty when another process marked it again since this write (what the
// file holds is not this write's), so the fetch or sync of that process is taken up here too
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

// What the stores supplied the profile and the variables of its .op.env, read now when they have not been, what the fetch did said as say
// tells it
func (h *Secrets) scoped(c *config.Config) (Report, map[string]string) {
	profile := c.Profile()
	for {
		h.mu.Lock()
		if !h.serving {
			// A process that serves no profiles, such as the app of a backend elsewhere, asks no store. Nor does one before it serves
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
		// A scope Export or Delete replaced is read again from what replaced it, as no scrub masks what it holds
		if report, fills, current := s.read(ctx, h, c); current {
			return report, fills
		}
	}
}

// What the stores supplied the scope and the variables of its .op.env, fetched now when they have not been or another fetch or sync made
// them stale; false when Export or Delete replaced the scope before or while it fetched
func (s *scope) read(ctx context.Context, h *Secrets, c *config.Config) (Report, map[string]string, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !h.current(s) {
		return Report{}, nil, false
	}
	// Another process fetched the stores again or a sync set their values since, or this one was asked to: this one fetches them again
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

// Whether the scope is still the one its profile reads, not one Export or Delete replaced. Taken under the lock of the scope, as the lock of
// the host always is after a scope's and never before it
func (h *Secrets) current(s *scope) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return !s.replaced
}

// Variables that fill in what neither the shell nor the profile's .env sets: its .op.env unless a 1Password service account token is set
// already, then the .env beside the icebath program
func gaps(c *config.Config) map[string]string {
	_, fill := c.Layers()
	return fill
}

// Variables the profile has without any store: its .env over this process's own, which the .env beside the icebath program stands over when
// the profile has none, and the files that fill in what none of them sets
func (h *Secrets) unscoped(c *config.Config, gaps map[string]string) map[string]string {
	env := c.ProcessEnv()
	for name, value := range gaps {
		if _, set := env[name]; !set {
			env[name] = value
		}
	}
	over, _ := c.Layers()
	maps.Copy(env, over)
	maps.Copy(env, c.Dotenv())
	return env
}

// Value a store set for the profile and the store, when it is the one the profile reads: one a store set authoritatively wins over the
// .env, one set only because nothing held it yields to a value the .env gained since, unless that value is a reference a store resolves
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

// Referenced reports whether the value is a reference that a store of the profile resolves, such as op://Private/OpenAI/credential: it
// starts with the scheme of such a store and ://, spaces before it aside. A store's value for the variable stands in for it, so the
// reference never goes out as a key
func (h *Secrets) Referenced(c *config.Config, value string) bool {
	_, ok := h.resolver(c, value)
	return ok
}

// Store of the profile whose references the value is one of, false for a value that is no such reference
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

// Value of the variable for the profile: what its stores set, otherwise its .env, otherwise the .env beside the icebath program when the
// profile has none, otherwise this process's, otherwise its .op.env and the .env beside the program. A credential that is a reference a
// store of the profile resolves, which no store supplied, reads as unset, as the reference is no key
func (h *Secrets) Lookup(c *config.Config, name string) (string, bool) {
	report, gaps := h.scoped(c)
	dotenv := c.Dotenv()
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

// Tells the user on the profile once that the credential is a reference the store did not resolve, so icebath leaves it unset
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
	text := fmt.Sprintf("%s is a reference to %s, which did not supply it, so icebath leaves %s unset rather than send the reference as a "+
		"key. Check %s in /secrets, or set %s to the key itself.", name, store, name, store, name)
	log.Warn().Str("profile", profile).Msg(text)
	h.tell(profile, text)
}

// Every variable of the profile
func (h *Secrets) Environ(c *config.Config) map[string]string {
	report, gaps := h.scoped(c)
	dotenv := c.Dotenv()
	env := h.unscoped(c, gaps)
	for name := range report.Applied {
		if value, _, ok := h.shown(c, report, dotenv, name); ok {
			env[name] = value
		}
	}
	for name, value := range env {
		env[name] = h.clean(c, name, value)
	}
	return env
}

// Store that supplied the variable the profile reads, by its short name, empty for one of the .env or this process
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

// What the stores of the profile last did, fetched now when they have not been
func (h *Secrets) Report(c *config.Config) Report {
	report, _ := h.scoped(c)
	return report
}

// Asks the stores of every profile from now on, for a process that serves its own profiles: each profile's are fetched the first time a
// variable of it is read, and the user on the profile is told through teller what went wrong in that first fetch. Serving again changes
// nothing
func (h *Secrets) Serve(teller Teller) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if !h.serving {
		h.serving, h.teller = true, teller
	}
}

// Within hands over the process context, which the fetches a read starts run under, so a fetch as the process starts leases the startup
// watchdog. The context's end does not cut a fetch short
func (h *Secrets) Within(ctx context.Context) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.base = context.WithoutCancel(ctx)
}

// Forgets what the stores supplied the deleted profile, so no scrub masks those values for it any more, and what it was told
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

// Forgets what the stores supplied a profile before its folder moves to a new name, its stores read again under that one
func (h *Secrets) Stop(profile string) error {
	return h.Delete(profile)
}

// Fetches the stores of the profile again, in this process and every other one, the report of the fetch coming back
func (h *Secrets) Reset(c *config.Config) Report {
	h.Refresh(c.Profile())
	mark(c)
	return h.Report(c)
}

// Sets the variables for the profile as the store supplied them, over the .env and what was there, until its stores are fetched again:
// what a sync exports
func (h *Secrets) Export(c *config.Config, source string, values map[string]string) {
	// One sync at a time, so a second one starts from what the first set rather than both from what was there before them
	h.exporting.Lock()
	defer h.exporting.Unlock()
	report, gaps := h.scoped(c)
	// A report of no fetch holds no maps, so the copies are made whole
	pinned := Report{Sources: report.Sources, Conflicts: report.Conflicts, Values: map[string]string{}, Applied: map[string]Applied{}}
	maps.Copy(pinned.Values, report.Values)
	maps.Copy(pinned.Applied, report.Applied)
	for name, value := range values {
		pinned.Values[name] = value
		pinned.Applied[name] = Applied{Source: source, Authoritative: true}
	}
	env := h.unscoped(c.Plain(), gaps)
	// Locked before any reader can find it and before the lock of the host, as every scope's lock is
	s := &scope{ready: true, report: pinned, fills: gaps}
	s.mu.Lock()
	defer s.mu.Unlock()
	h.mu.Lock()
	if old := h.scopes[c.Profile()]; old != nil {
		old.replaced = true
	}
	h.scopes[c.Profile()] = s
	h.mu.Unlock()
	// The other processes fetch the stores again, which now hold what the sync set. Marked once the scope is in place, so a read here waits
	// for it rather than finding the scope it replaces stale
	s.stamp = mark(c)
	s.marked = markOf(stampPath(c))
	// Told before any reader gets past the lock of the scope, so the logs mask the values before anything reads them
	s.keep(h, c, env)
}

// Credential with the characters outside ASCII taken out, which a header can't carry, the user on the profile told once for each
// variable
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
		text := fmt.Sprintf("%s had %s that can't be sent in a request: %s. icebath removed them from the key. This happens when a key is copied "+
			"from a PDF, a word processor or a web page that swaps letters for ones that look the same. If the provider refuses the key, copy "+
			"it again from the provider's website and set it again in /providers, or edit the keys file in a plain text editor.", name,
			strs.Count(stripped, "character"), cmp.Or(strings.Join(odd, ", "), "characters that can't be printed"))
		log.Warn().Str("profile", profile).Msg(text)
		h.tell(profile, text)
	}
	return kept.String()
}

// Tells the user on the profile once, through the teller Serve was given, nothing in a process that serves no profiles
func (h *Secrets) tell(profile, text string) {
	h.mu.Lock()
	teller := h.teller
	h.mu.Unlock()
	if teller != nil {
		teller.TellIn(profile, text)
	}
}

// Says what a fetch did in the log: what each store set, why it failed and how to fix that, its warnings, and the variables two stores
// supplied. The user on the profile is told it too the first time its stores are fetched, when anything went wrong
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
