package secrets

import (
	"bytes"
	"cmp"
	"context"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/config"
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
}

// Keeps the values the stores supplied, has every scrub mask them as the profile's secret source values, and tells the settings, before
// anything reads them, when they are other values than before. What is masked is each value as a program of the profile gets it: a
// credential without the characters outside ASCII that clean takes out, and for a variable a store supplied that env, the variables the
// profile has without its stores, held already, the value env holds. Called under the lock of the scope
func (s *scope) keep(c *config.Config, env map[string]string) {
	values := maps.Clone(s.report.Values)
	was := s.held.Swap(&values)
	masked := map[string]string{}
	for _, source := range s.report.Sources {
		for _, name := range source.Existing {
			if value := env[name]; value != "" {
				masked[name] = readable(name, value)
			}
		}
	}
	for name, value := range values {
		masked[name] = readable(name, value)
	}
	// Published before the settings are told, so the logs and every scrub mask the values before anything reads them
	redact.Publish(c.Profile(), redact.SourcesOrigin, masked, redact.Least)
	if was == nil && len(values) > 0 || was != nil && !maps.Equal(*was, values) {
		c.Freshened(c.Profile())
	}
}

// The value of the variable as a program of the profile gets it: a credential without the characters outside ASCII, which clean takes out
func readable(name, value string) string {
	if !config.Credential(name) {
		return value
	}
	return strings.Map(func(r rune) rune {
		if r > unicode.MaxASCII {
			return -1
		}
		return r
	}, value)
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
	h.mu.Unlock()
	s.mu.Lock()
	defer s.mu.Unlock()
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
		s.report = carried(s.report, h.apply(context.Background(), plain, env, false))
		s.ready = true
		s.keep(c, env)
		h.say(plain, s.report)
	}
	return s.report, s.fills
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
	env := config.Process()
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
// .env, one set only because nothing held it yields to a value the .env gained since
func shown(report Report, dotenv map[string]string, name string) (string, string, bool) {
	applied, ok := report.Applied[name]
	if !ok {
		return "", "", false
	}
	if _, local := dotenv[name]; local && !applied.Authoritative {
		return "", "", false
	}
	return report.Values[name], applied.Source, true
}

// Value of the variable for the profile: what its stores set, otherwise its .env, otherwise the .env beside the icebath program when the
// profile has none, otherwise this process's, otherwise its .op.env and the .env beside the program
func (h *Secrets) Lookup(c *config.Config, name string) (string, bool) {
	report, gaps := h.scoped(c)
	dotenv := c.Dotenv()
	if value, _, ok := shown(report, dotenv, name); ok {
		return h.clean(c, name, value), true
	}
	if value, ok := dotenv[name]; ok {
		return h.clean(c, name, value), true
	}
	over, _ := c.Layers()
	if value, ok := over[name]; ok {
		return h.clean(c, name, value), true
	}
	if value, ok := os.LookupEnv(name); ok {
		return h.clean(c, name, value), true
	}
	value, ok := gaps[name]
	return h.clean(c, name, value), ok
}

// Every variable of the profile
func (h *Secrets) Environ(c *config.Config) map[string]string {
	report, gaps := h.scoped(c)
	dotenv := c.Dotenv()
	env := h.unscoped(c, gaps)
	for name := range report.Applied {
		if value, _, ok := shown(report, dotenv, name); ok {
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
	_, source, ok := shown(report, c.Dotenv(), name)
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

// Forgets what the stores supplied the deleted profile, so no scrub masks those values for it any more, and what it was told
func (h *Secrets) Delete(profile string) error {
	h.mu.Lock()
	defer h.mu.Unlock()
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
	report, gaps := h.scoped(c)
	// A report of no fetch holds no maps, so the copies are made whole
	pinned := Report{Sources: report.Sources, Conflicts: report.Conflicts, Values: map[string]string{}, Applied: map[string]Applied{}}
	maps.Copy(pinned.Values, report.Values)
	maps.Copy(pinned.Applied, report.Applied)
	for name, value := range values {
		pinned.Values[name] = value
		pinned.Applied[name] = Applied{Source: source, Authoritative: true}
	}
	// The other processes fetch the stores again, which now hold what the sync set
	stamp := mark(c)
	env := h.unscoped(c.Plain(), gaps)
	h.mu.Lock()
	defer h.mu.Unlock()
	s := &scope{ready: true, report: pinned, fills: gaps, stamp: stamp, marked: markOf(stampPath(c))}
	h.scopes[c.Profile()] = s
	// Told while no reader can reach the scope yet, so the logs mask the values before anything reads them
	s.keep(c, env)
}

// Credential with the characters outside ASCII taken out, which a header can't carry, the user on the profile told once for each
// variable
func (h *Secrets) clean(c *config.Config, name, value string) string {
	if !config.Credential(name) || !strings.ContainsFunc(value, func(r rune) bool { return r > unicode.MaxASCII }) {
		return value
	}
	var kept strings.Builder
	var odd []string
	stripped := 0
	for _, r := range value {
		if r <= unicode.MaxASCII {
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
