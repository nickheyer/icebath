package promptcache

import (
	"bytes"
	"cmp"
	"encoding/json"
	"errors"
	"io/fs"
	"maps"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	"github.com/lotekrelay/icebath/v2/internal/transport"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
)

// Learned route behavior rules.
const (
	RuleNoCache    = "no-cache"
	RuleWriteOnHit = "write-on-hit"
	RuleShortLived = "short-lived"
	RuleLifetime   = "lifetime:"
)

const (
	routesFile = "prompt_cache_routes.json"
	// routesKept caps stored routes (evicting oldest updates first); routesExpiry sets route entry TTL
	routesKept   = 500
	routesExpiry = 7 * 24 * time.Hour
	// minSamples is the minimum samples and distinct sessions required to infer a rule
	minSamples = 2
	// minLearnedFire is the minimum keep-alive delay worth scheduling on a learned lifetime
	minLearnedFire = time.Minute
	// samePrefixShare and rewriteShare classify full prefix rewrites vs minor routine writes on cache hits
	samePrefixShare = 0.05
	rewriteShare    = 0.5
	gapsKept        = 8
	routineFresh    = 24 * time.Hour
)

// RouteEntry stores observed cache hit/miss statistics and gap timings (in seconds) for one route.
type RouteEntry struct {
	Reads              int       `json:"reads,omitempty"`
	Attempts           int       `json:"attempts,omitempty"`
	WriteOnHit         int       `json:"write_on_hit,omitempty"`
	Samples            int       `json:"samples,omitempty"`
	LongestHit         float64   `json:"longest_hit,omitempty"`
	HitGaps            []float64 `json:"hit_gaps,omitempty"`
	MissGaps           []float64 `json:"miss_gaps,omitempty"`
	WriteOnHitGaps     []float64 `json:"write_on_hit_gaps,omitempty"`
	MissSessions       []string  `json:"miss_gaps_sessions,omitempty"`
	WriteOnHitSessions []string  `json:"write_on_hit_gaps_sessions,omitempty"`
	Updated            float64   `json:"updated"`
}

// Routes persists and queries per-route cache behavior per profile.
type Routes struct {
	cfg *config.Config
	// knower stores learned per-route facts such as marker preferences
	knower transport.Knower
	// profile overrides the active profile when non-empty
	profile string
	read    *routesRead
}

// routesRead caches validated RouteEntry records keyed by file path and settled version.
type routesRead struct {
	mu            sync.Mutex
	path, version string
	data          map[string]RouteEntry
}

// Observation records a single reply's cache usage, inter-request gap, expected tier, and session metadata for route learning.
type Observation struct {
	Route       provider.Route
	Explicit    bool
	Read, Write int64
	Gap, Tier   time.Duration
	Known       bool
	Replay      bool
	Session     string
	Profile     string
	Now         time.Time
}

func newRoutes(cfg *config.Config) *Routes {
	return &Routes{cfg: cfg, read: &routesRead{}}
}

// In returns a view of Routes scoped to profile.
func (r *Routes) In(profile string) *Routes {
	view := *r
	view.profile = profile
	return &view
}

// KeyOf builds the storage key for route and marker mode.
func KeyOf(route provider.Route, explicit bool) string {
	key := RouteOf(route)
	kind := "implicit"
	if explicit {
		kind = "explicit"
	}
	return strings.Join([]string{key[0], key[1], key[2], kind}, "|")
}

// Observe updates the profile's route store from o and propagates any updated marker preference to knower.
func (r *Routes) Observe(o Observation) {
	hit := o.Read > 0
	if !hit && !(o.Known && o.Tier > 0 && o.Gap < o.Tier) {
		return
	}
	now := o.Now
	if now.IsZero() {
		now = time.Now()
	}
	key, gap, path := KeyOf(o.Route, o.Explicit), o.Gap.Seconds(), r.file(o.Profile)
	if path == "" {
		return
	}
	preference := provider.Unknown
	err := fsx.Update(path, 0o600, func(old []byte) ([]byte, error) {
		data := wellFormed(old)
		entry, _ := fresh(data, key, now)
		if hit && entry.routine(o.Known, gap, o.Read, o.Write, now) {
			preference = markerPreference(data, o.Route, now)
			return old, nil
		}
		if !o.Known {
			gap = 0
		}
		if hit {
			entry.Reads++
			if o.Known {
				entry.HitGaps = append(entry.HitGaps, tenths(gap))
				entry.HitGaps = entry.HitGaps[max(0, len(entry.HitGaps)-gapsKept):]
				entry.LongestHit = max(entry.LongestHit, tenths(gap))
			}
			if o.Replay && math.Abs(float64(o.Write-o.Read)) <= samePrefixShare*float64(o.Read) {
				entry.WriteOnHit++
				entry.WriteOnHitGaps, entry.WriteOnHitSessions = push(entry.WriteOnHitGaps, entry.WriteOnHitSessions, gap, o.Session)
			}
		} else {
			entry.Attempts++
			entry.MissGaps, entry.MissSessions = push(entry.MissGaps, entry.MissSessions, gap, o.Session)
		}
		entry.Samples++
		entry.Updated = epoch(now)
		for name, kept := range data {
			if !kept.live(now) {
				delete(data, name)
			}
		}
		data[key] = entry
		if len(data) > routesKept {
			names := slices.SortedFunc(maps.Keys(data), func(a, b string) int {
				return cmp.Or(cmp.Compare(data[a].Updated, data[b].Updated), strings.Compare(a, b))
			})
			for _, name := range names[:len(names)-routesKept] {
				delete(data, name)
			}
		}
		preference = markerPreference(data, o.Route, now)
		encoded, err := json.MarshalIndent(data, "", "  ")
		if err != nil {
			return nil, err
		}
		return append(encoded, '\n'), nil
	})
	if err != nil {
		log.Debug().Err(err).Str("path", path).Msg("Failed to write prompt cache route store")
		return
	}
	if r.knower == nil {
		return
	}
	// Propagate the learned marker preference to transport facts.
	settings := r.cfg.In(r.profileOf(o.Profile))
	if r.knower.Learned(settings, o.Route).Markers != preference {
		r.knower.Learn(settings, o.Route, func(learned *provider.Facts) { learned.Markers = preference })
	}
}

// Rule returns the learned caching rule for route and marker mode, or empty if none applies.
func (r *Routes) Rule(route provider.Route, explicit bool, tier time.Duration, now time.Time) string {
	entry, ok := fresh(r.store(), KeyOf(route, explicit), now)
	return ruleOf(entry, ok, tier)
}

// WarmingRule returns the effective warming rule for marked or unmarked requests, keeping RuleNoCache until an automatic cache proves hits.
func (r *Routes) WarmingRule(route provider.Route, marked bool, tier time.Duration, now time.Time) string {
	data := r.store()
	explicit, hasExplicit := fresh(data, KeyOf(route, true), now)
	implicit, hasImplicit := fresh(data, KeyOf(route, false), now)
	if marked {
		return ruleOf(explicit, hasExplicit, tier)
	}
	rule := ruleOf(implicit, hasImplicit, tier)
	if rule == "" && implicit.Reads == 0 && ruleOf(explicit, hasExplicit, 0) == RuleNoCache {
		return RuleNoCache
	}
	return rule
}

// MarkerPreference returns No if explicit caching never hits, Yes if implicit caching expires early while explicit hits, or Unknown.
func (r *Routes) MarkerPreference(route provider.Route, now time.Time) provider.Tri {
	return markerPreference(r.store(), route, now)
}

func markerPreference(data map[string]RouteEntry, route provider.Route, now time.Time) provider.Tri {
	explicit, hasExplicit := fresh(data, KeyOf(route, true), now)
	if ruleOf(explicit, hasExplicit, 0) == RuleNoCache {
		return provider.No
	}
	implicit, hasImplicit := fresh(data, KeyOf(route, false), now)
	if explicit.Reads != 0 && hasImplicit {
		if _, ok := Lifetime(implicit, TierLife("30m")); ok {
			return provider.Yes
		}
	}
	return provider.Unknown
}

// Lifetime returns the shortest observed miss gap between the longest hit and tier when at least two sessions confirm it.
func Lifetime(e RouteEntry, tier time.Duration) (time.Duration, bool) {
	life, ok := lifetime(e, tier.Seconds())
	return time.Duration(life * float64(time.Second)), ok
}

// DisplayRule returns the short rule label shown in the context status line.
func DisplayRule(rule string) string {
	if strings.HasPrefix(rule, RuleLifetime) {
		return RuleShortLived
	}
	return rule
}

// RuleLife parses the duration from a RuleLifetime rule string.
func RuleLife(rule string) (time.Duration, bool) {
	text, ok := strings.CutPrefix(rule, RuleLifetime)
	if !ok {
		return 0, false
	}
	seconds, err := strconv.ParseFloat(text, 64)
	if err != nil || seconds <= 0 || math.IsInf(seconds, 0) {
		return 0, false
	}
	return time.Duration(seconds * float64(time.Second)), true
}

func lifetime(e RouteEntry, tier float64) (float64, bool) {
	longest := e.LongestHit
	for _, gap := range e.HitGaps {
		longest = max(longest, gap)
	}
	keep := make([]bool, len(e.MissGaps))
	var early []float64
	for i, gap := range e.MissGaps {
		if longest < gap && gap < tier {
			keep[i] = true
			early = append(early, gap)
		}
	}
	if len(early) < minSamples || sessionsOf(len(e.MissGaps), e.MissSessions, keep) < minSamples {
		return 0, false
	}
	return slices.Min(early), true
}

func ruleOf(e RouteEntry, present bool, tier time.Duration) string {
	if !present {
		return ""
	}
	if e.Reads == 0 && e.Attempts >= minSamples && sessionsOf(len(e.MissGaps), e.MissSessions, nil) >= minSamples {
		return RuleNoCache
	}
	if e.WriteOnHit >= minSamples && sessionsOf(len(e.WriteOnHitGaps), e.WriteOnHitSessions, nil) >= minSamples {
		return RuleWriteOnHit
	}
	if tier > 0 {
		if life, ok := lifetime(e, tier.Seconds()); ok {
			if delay, ok := Delay(time.Duration(life * float64(time.Second))); !ok || delay < minLearnedFire {
				return RuleShortLived
			}
			return RuleLifetime + strconv.Itoa(int(life))
		}
	}
	return ""
}

// routine reports whether a hit adds no new timing information to an already fresh entry.
func (e RouteEntry) routine(known bool, gap float64, read, write int64, now time.Time) bool {
	longest := 0.0
	if len(e.HitGaps) > 0 {
		longest = slices.Max(e.HitGaps)
	}
	return e.Reads >= minSamples && float64(write) < rewriteShare*float64(read) && (!known || gap <= longest) &&
		epoch(now)-e.Updated < routineFresh.Seconds()
}

func (e RouteEntry) live(now time.Time) bool {
	return epoch(now)-e.Updated < routesExpiry.Seconds()
}

// push appends a gap and session tag up to gapsKept, preferring to evict duplicate sessions so multi-session diversity is preserved.
func push(gaps []float64, sessions []string, gap float64, session string) ([]float64, []string) {
	gaps = append(slices.Clone(gaps), tenths(gap))
	sessions = aligned(append(slices.Clone(sessions), session), len(gaps))
	for len(gaps) > gapsKept {
		drop := 0
		for i, tag := range sessions {
			if count(sessions, tag) > 1 {
				drop = i
				break
			}
		}
		gaps, sessions = slices.Delete(gaps, drop, drop+1), slices.Delete(sessions, drop, drop+1)
	}
	return gaps, sessions
}

// sessionsOf counts distinct sessions among samples selected by keep (or all samples if keep is nil).
func sessionsOf(samples int, sessions []string, keep []bool) int {
	seen := map[string]bool{}
	for i, tag := range aligned(sessions, samples) {
		if keep == nil || keep[i] {
			seen[tag] = true
		}
	}
	return len(seen)
}

// aligned pads or trims session tags to match n samples.
func aligned(sessions []string, n int) []string {
	if len(sessions) >= n {
		return sessions[len(sessions)-n:]
	}
	return append(make([]string, n-len(sessions)), sessions...)
}

func count(tags []string, tag string) int {
	n := 0
	for _, each := range tags {
		if each == tag {
			n++
		}
	}
	return n
}

func tenths(seconds float64) float64 {
	return math.RoundToEven(seconds*10) / 10
}

// profileOf resolves the target profile from the argument, store view, or active config.
func (r *Routes) profileOf(profile string) string {
	if profile != "" {
		return profile
	}
	if r.profile != "" {
		return r.profile
	}
	return r.cfg.Profile()
}

// file returns the route store JSON path for profile, or empty if unconfigured.
func (r *Routes) file(profile string) string {
	if r.cfg == nil {
		return ""
	}
	if profile = r.profileOf(profile); !config.Named(profile) {
		return ""
	}
	return filepath.Join(r.cfg.ProfileDir(profile), "cache", routesFile)
}

// store loads and caches validated route entries for the store's profile.
func (r *Routes) store() map[string]RouteEntry {
	path := r.file("")
	if path == "" {
		return nil
	}
	version, settled := fsx.Settled(path)
	r.read.mu.Lock()
	if settled && r.read.data != nil && r.read.path == path && r.read.version == version {
		data := r.read.data
		r.read.mu.Unlock()
		return data
	}
	r.read.mu.Unlock()
	raw, err := os.ReadFile(path)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		log.Debug().Err(err).Str("path", path).Msg("Failed to read prompt cache route store")
		return nil
	}
	data := wellFormed(raw)
	if settled {
		r.read.mu.Lock()
		r.read.path, r.read.version, r.read.data = path, version, data
		r.read.mu.Unlock()
	}
	return data
}

func fresh(data map[string]RouteEntry, key string, now time.Time) (RouteEntry, bool) {
	entry, ok := data[key]
	if !ok || !entry.live(now) {
		return RouteEntry{}, false
	}
	return entry, true
}

// wellFormed parses valid RouteEntry records from raw JSON, discarding malformed entries.
func wellFormed(raw []byte) map[string]RouteEntry {
	data := map[string]RouteEntry{}
	var entries map[string]json.RawMessage
	if json.Unmarshal(raw, &entries) != nil {
		return data
	}
	for key, value := range entries {
		if entry, ok := entryOf(value); ok {
			data[key] = entry
		}
	}
	return data
}

func entryOf(raw json.RawMessage) (RouteEntry, bool) {
	var fields map[string]json.RawMessage
	if json.Unmarshal(raw, &fields) != nil || fields == nil {
		return RouteEntry{}, false
	}
	var entry RouteEntry
	updated, ok := number(fields["updated"])
	if !ok {
		return RouteEntry{}, false
	}
	entry.Updated = updated
	for name, into := range map[string]*int{"reads": &entry.Reads, "attempts": &entry.Attempts, "write_on_hit": &entry.WriteOnHit,
		"samples": &entry.Samples} {
		if value, present := fields[name]; present {
			counted, ok := number(value)
			if !ok {
				return RouteEntry{}, false
			}
			*into = int(max(min(counted, 1<<53), -(1 << 53)))
		}
	}
	if value, present := fields["longest_hit"]; present {
		if entry.LongestHit, ok = number(value); !ok {
			return RouteEntry{}, false
		}
	}
	for name, into := range map[string]*[]float64{"hit_gaps": &entry.HitGaps, "miss_gaps": &entry.MissGaps,
		"write_on_hit_gaps": &entry.WriteOnHitGaps} {
		if value, present := fields[name]; present {
			if *into, ok = numbers(value); !ok {
				return RouteEntry{}, false
			}
		}
	}
	for name, into := range map[string]*[]string{"miss_gaps_sessions": &entry.MissSessions,
		"write_on_hit_gaps_sessions": &entry.WriteOnHitSessions} {
		if value, present := fields[name]; present {
			if *into, ok = texts(value); !ok {
				return RouteEntry{}, false
			}
		}
	}
	return entry, true
}

// number decodes a JSON numeric value, rejecting non-numeric types.
func number(raw json.RawMessage) (float64, bool) {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || raw[0] != '-' && (raw[0] < '0' || raw[0] > '9') {
		return 0, false
	}
	var value float64
	if json.Unmarshal(raw, &value) != nil {
		return 0, false
	}
	return value, true
}

func numbers(raw json.RawMessage) ([]float64, bool) {
	var items []json.RawMessage
	if !isArray(raw) || json.Unmarshal(raw, &items) != nil {
		return nil, false
	}
	values := make([]float64, 0, len(items))
	for _, item := range items {
		value, ok := number(item)
		if !ok {
			return nil, false
		}
		values = append(values, value)
	}
	return values, true
}

func texts(raw json.RawMessage) ([]string, bool) {
	var items []json.RawMessage
	if !isArray(raw) || json.Unmarshal(raw, &items) != nil {
		return nil, false
	}
	values := make([]string, 0, len(items))
	for _, item := range items {
		var value string
		if item = bytes.TrimSpace(item); len(item) == 0 || item[0] != '"' || json.Unmarshal(item, &value) != nil {
			return nil, false
		}
		values = append(values, value)
	}
	return values, true
}

func isArray(raw json.RawMessage) bool {
	raw = bytes.TrimSpace(raw)
	return len(raw) > 0 && raw[0] == '['
}
