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

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/internal/transport"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
)

// The rules the route store learns: a cache that never reads back, one that writes the whole prefix again on every hit, a lifetime too
// short to warm, and a learned lifetime in seconds after the prefix
const (
	RuleNoCache    = "no-cache"
	RuleWriteOnHit = "write-on-hit"
	RuleShortLived = "short-lived"
	RuleLifetime   = "lifetime:"
)

const (
	routesFile = "prompt_cache_routes.json"
	// routesKept is the most routes the store keeps, the least recently updated dropped first, and routesExpiry how long a route's facts
	// last after their last update
	routesKept   = 500
	routesExpiry = 7 * 24 * time.Hour
	// minSamples is how many samples, from as many sessions, a rule needs
	minSamples = 2
	// minLearnedFire is the soonest a keep-alive on a learned lifetime is worth sending
	minLearnedFire = time.Minute
	// samePrefixShare is how close a hit's write is to its read when it wrote the same prefix again, and rewriteShare the most of its read
	// a routine hit writes
	samePrefixShare = 0.05
	rewriteShare    = 0.5
	gapsKept        = 8
	routineFresh    = 24 * time.Hour
)

// RouteEntry is what the store learned about one route, gaps in seconds since the prefix was last touched and Updated in seconds since
// the epoch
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

// Routes is a profile's store of how each route really caches, learned across sessions from the usage replies report, one file in each
// profile's cache folder. The host's own store is of the profile in use, In gives another profile's
type Routes struct {
	cfg *config.Config
	// knower keeps the facts the requests read, whose Markers takes the store's learned marker choice
	knower transport.Knower
	// profile is the profile the store is of, empty for the profile in use
	profile string
	read    *routesRead
}

// routesRead holds the well formed entries of a store's file as last read, by its path and version, kept while the file was settled
type routesRead struct {
	mu            sync.Mutex
	path, version string
	data          map[string]RouteEntry
}

// Observation is one reply's cache usage for the store of the session's profile, the store's own profile when Profile is empty. Gap is the
// time since the same prefix was last touched and Known whether the clock knew such a touch, Tier the lifetime the clock held for it, and
// Replay a request that sent the prefix again unchanged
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

// In returns the store of the profile, which the sessions of that profile learn into and read
func (r *Routes) In(profile string) *Routes {
	view := *r
	view.profile = profile
	return &view
}

// KeyOf returns the store's key for the route: its provider, normalized address, model and whether its requests carry cache markers
func KeyOf(route provider.Route, explicit bool) string {
	key := RouteOf(route)
	kind := "implicit"
	if explicit {
		kind = "explicit"
	}
	return strings.Join([]string{key[0], key[1], key[2], kind}, "|")
}

// Observe folds one reply into the store of its session's profile, then gives the route's model the marker choice the store holds now. A
// first write teaches nothing, a routine hit is not written, and a store that cannot be written learns nothing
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
		log.Debug().Err(err).Str("path", path).Msg("The prompt cache route store was not written")
		return
	}
	if r.knower == nil {
		return
	}
	// The chat completions wire reads the choice as the model's learned Markers, before what its listing tells
	settings := r.cfg.In(r.profileOf(o.Profile))
	if r.knower.Learned(settings, o.Route).Markers != preference {
		r.knower.Learn(settings, o.Route, func(learned *provider.Facts) { learned.Markers = preference })
	}
}

// Rule returns the learned rule in effect for the route, empty when none: RuleNoCache, RuleWriteOnHit, RuleShortLived, or RuleLifetime
// with the lifetime to warm on in place of tier
func (r *Routes) Rule(route provider.Route, explicit bool, tier time.Duration, now time.Time) string {
	entry, ok := fresh(r.store(), KeyOf(route, explicit), now)
	return ruleOf(entry, ok, tier)
}

// WarmingRule returns the rule for a request's own cache, from one read of the store. An unmarked request whose markers were dropped
// because the explicit cache never read back stays RuleNoCache until its automatic cache reads back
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

// MarkerPreference returns the learned marker choice for the route's model: No when its explicit cache never reads back, Yes when its
// automatic cache dies early while the explicit one reads, Unknown otherwise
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
		if _, ok := Lifetime(implicit, Tiers["30m"]); ok {
			return provider.Yes
		}
	}
	return provider.Unknown
}

// Lifetime returns the shortest miss gap past the longest hit ever seen and under tier, when misses from two sessions agree
func Lifetime(e RouteEntry, tier time.Duration) (time.Duration, bool) {
	life, ok := lifetime(e, tier.Seconds())
	return time.Duration(life * float64(time.Second)), ok
}

// DisplayRule returns the one word the context line shows for a learned rule
func DisplayRule(rule string) string {
	if strings.HasPrefix(rule, RuleLifetime) {
		return RuleShortLived
	}
	return rule
}

// RuleLife returns the lifetime a RuleLifetime rule warms on, false for any other rule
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

// routine reports a hit that teaches nothing new: enough reads, no rewrite, no longer gap than seen and a fresh entry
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

// push appends a gap and the session it came from, keeping the last gapsKept. A full list drops the oldest sample of a session that has
// another one, so one session that keeps missing cannot push out the only sample of the second session a rule needs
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

// sessionsOf counts the sessions among the samples that keep marks, every sample when keep is nil
func sessionsOf(samples int, sessions []string, keep []bool) int {
	seen := map[string]bool{}
	for i, tag := range aligned(sessions, samples) {
		if keep == nil || keep[i] {
			seen[tag] = true
		}
	}
	return len(seen)
}

// aligned returns one session tag for each of n samples: an untagged older sample counts as the empty tag, and extra tags drop from the front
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

// profileOf returns the profile a store call is of: the one named, else the store's own, else the profile in use
func (r *Routes) profileOf(profile string) string {
	if profile != "" {
		return profile
	}
	if r.profile != "" {
		return r.profile
	}
	return r.cfg.Profile()
}

// file returns the path of the profile's store under its cache folder, read on each call, empty for no profile
func (r *Routes) file(profile string) string {
	if r.cfg == nil {
		return ""
	}
	if profile = r.profileOf(profile); !config.Named(profile) {
		return ""
	}
	return filepath.Join(r.cfg.ProfileDir(profile), "cache", routesFile)
}

// store returns the well formed entries of the store, read again whenever the file changed, nil for no profile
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
		log.Debug().Err(err).Str("path", path).Msg("The prompt cache route store could not be read")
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

// wellFormed returns the entries of the file that every reader can trust; a bad entry, or a file that is not a JSON object, is dropped
// and rewritten away on the next save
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

// number returns a JSON number, false for anything else, null and booleans included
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
