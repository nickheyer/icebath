package promptcache

import (
	"cmp"
	"encoding/json"
	"math"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/nickheyer/icebath/v2/internal/models"
	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/internal/sessions"
)

// Confidence is how sure the clock is of a window: the reply named the tier, the request asked for it on a route that keeps it, an
// estimate with no guarantee, or nothing known
type Confidence string

const (
	Proven   Confidence = "proven"
	Declared Confidence = "declared"
	Assumed  Confidence = "assumed"
	Unsure   Confidence = "unknown"
)

func (c Confidence) rank() int {
	switch c {
	case Assumed:
		return 1
	case Declared:
		return 2
	case Proven:
		return 3
	}
	return 0
}

// State is what WarmUntil read: nothing known, a cache gone because the next request writes the whole prefix again, or a cache warm until
// a time, which may have passed. Gone is the cold state, named apart from the function Cold
type State int8

const (
	Unknown State = iota
	Gone
	Live
)

func (s State) String() string {
	switch s {
	case Gone:
		return "cold"
	case Live:
		return "live"
	}
	return ""
}

// StorageUnavailable is the generation of a session whose generation could not be read, never equal to a real one
const StorageUnavailable int64 = -1

// ReasonRuntime is the reason of an event that a runtime building its own requests reported, whose window cannot be known
const ReasonRuntime = "unobserved_runtime"

const (
	reasonRotated      = "session_rotated"
	reasonStorage      = "storage_unavailable"
	reasonCompacted    = "compacted"
	reasonRouteChanged = "route_changed"
	restoredReason     = "restored_from_transcript:"
	ceilingReason      = "route_ceiling_"
)

// Route classes: a request with cache markers declares its lifetime and a read restarts it, any other request reaches one automatic
// prefix cache that a read renews for at least half an hour
const (
	classMarked     = "marked"
	classAutomatic  = "automatic"
	classUnobserved = "unobserved"
	automaticFloor  = "30m"
)

// Tiers holds the lifetime of each prompt cache tier a request can ask for
var Tiers = map[string]time.Duration{"5m": 5 * time.Minute, "30m": 30 * time.Minute, "1h": time.Hour, "12h": 12 * time.Hour}

// RouteKey is a route as the clock tells caches apart: the provider, its normalized address and the model
type RouteKey [3]string

// RouteOf returns the clock's key for the route
func RouteOf(route provider.Route) RouteKey {
	return RouteKey{cmp.Or(route.Provider, route.Spec), endpoint(route.Shown()), route.Model}
}

// Event is the cache state after the newest reply that read or wrote the cache: Route is the session's route then and Destination the
// route the request went to, Coverage the deadline of every tier the cached prefix still holds
type Event struct {
	Route, Destination RouteKey
	Class              string
	Requested          string
	Sent               time.Time
	Read, Write        int64
	Tier               string
	Confidence         Confidence
	Reason             string
	Coverage           map[string]time.Time
	Guaranteed         time.Time
	Estimated          time.Time
	Session            string
	Generation         int64
	Upstream           string
	// Ceiling is the longest tier the route keeps, which prices the tier a write went to
	Ceiling string
}

// Window is when a session's cached prefix is warm: certainly before Guaranteed, certainly gone after Estimated, each zero when not known
type Window struct {
	Guaranteed, Estimated, Refreshed time.Time
	Tier                             string
	Confidence                       Confidence
	Reason                           string
	Coverage                         map[string]time.Time
}

// Witness is what identifies the prompt and route of a session's next request: the session, its context generation, the rewrites this
// process saw and the session's route. Profile is the session's profile, whose route store learns from its replies
type Witness struct {
	Session    string
	Generation int64
	Rewrites   int
	Route      RouteKey
	Profile    string
}

// Fold is one reply to fold into the clock
type Fold struct {
	Usage provider.Usage
	// Route is where the request went
	Route provider.Route
	// Sent is the attempt the reply answers, nil when the wire records none
	Sent *provider.Sent
	// Witness is the context a keep-alive was armed with, nil for a reply of the turn itself
	Witness  *Witness
	Upstream string
	// Ceiling is the longest tier the route keeps, empty for none
	Ceiling string
	// Local reports a route on this computer or its network, which drops its cache on memory pressure rather than a clock, and Evicts is
	// how long after its last request its server unloads the model, zero for never
	Local  bool
	Evicts time.Duration
	// Replay reports a keep-alive that sent the prefix again unchanged
	Replay bool
}

// Fallback is what a session with no stored clock rebuilds an assumed window from
type Fallback struct {
	// Route is the session's route
	Route RouteKey
	// Marked reports requests with cache markers, and Tier the lifetime they ask
	Marked  bool
	Tier    string
	Ceiling string
}

// clock is the prompt cache clock of one chat. Its owner holds the chat's lock around every call
type clock struct {
	event *Event
	// restored reports that the stored clock was read, or that a reply made it moot
	restored bool
	// answered holds the pieces of the newest answered request
	answered []Piece
	// lesson is what the newest fold teaches the route store, kept for a caller that folded with no store and writes it once its lock is
	// let go
	lesson *Observation
}

// taught takes the lesson of the newest fold, nil when it taught nothing
func (k *clock) taught() *Observation {
	lesson := k.lesson
	k.lesson = nil
	return lesson
}

type verdict struct {
	tiers      []string
	confidence Confidence
	reason     string
}

// fold folds one reply in and returns the new event, nil when the reply touched no cache and the previous window stands. live is the
// session's identity now
func (k *clock) fold(f Fold, live Witness, routes *Routes, now time.Time) *Event {
	read, write := f.Usage.CacheRead, f.Usage.CacheWrite
	if read+write <= 0 {
		k.silentMiss(f, live, routes, now)
		return nil
	}
	armed := live
	if f.Witness != nil {
		armed = *f.Witness
	}
	previous := k.event
	if previous != nil && (previous.Confidence == Unsure || invalid(previous, live.Session, armed.Generation, &live.Route) != "") {
		previous = nil
	}
	attempt, at := attemptOf(f.Sent, now)
	class, requested := classOf(attempt)
	judged, _ := verdictOf(class, requested, f.Usage.Writes, f.Ceiling)
	destination := RouteOf(f.Route)
	if previous != nil && (previous.Destination != destination || previous.Class != class) {
		previous = nil
	}
	k.lesson = learn(routes, previous, f, class == classMarked, read, write, at, armed, now)
	coverage, carried := foldCoverage(previous, judged, class, at, read, write)
	guaranteed, _ := ends(coverage)
	estimated := estimatedEnd(coverage, f, attempt.Retention, at, previous, carried, now)
	if !guaranteed.IsZero() && !estimated.IsZero() && estimated.Before(guaranteed) {
		guaranteed = estimated
	}
	confidence, reason := confidenceOf(judged, previous, carried, write)
	if len(coverage) == 0 {
		confidence = Unsure
	}
	event := &Event{Route: armed.Route, Destination: destination, Class: class, Requested: requested, Sent: at, Read: read, Write: write,
		Tier: earliest(coverage), Confidence: confidence, Reason: reason, Coverage: coverage, Guaranteed: guaranteed, Estimated: estimated,
		Session: armed.Session, Generation: armed.Generation, Upstream: f.Upstream, Ceiling: f.Ceiling}
	k.event, k.restored = event, true
	return event
}

// silentMiss teaches the route store a miss from a reply that read and wrote nothing, when the same prefix, big enough to cache, was
// cached on the same route and is still valid
func (k *clock) silentMiss(f Fold, live Witness, routes *Routes, now time.Time) {
	k.lesson = nil
	previous := k.event
	if previous == nil || previous.Confidence == Unsure || f.Usage.Prompt() < max(MinCacheable, previous.Read) ||
		previous.Destination != RouteOf(f.Route) || invalid(previous, live.Session, live.Generation, &live.Route) != "" {
		return
	}
	attempt, at := attemptOf(f.Sent, now)
	class, _ := classOf(attempt)
	k.lesson = learn(routes, previous, f, class == classMarked, 0, 0, at, live, now)
}

// unobserved records a reply of a runtime that builds its own requests: the cache moved but its window cannot be known, so no older
// window outlives it
func (k *clock) unobserved(usage provider.Usage, live Witness, reason string, now time.Time) *Event {
	if usage.CacheRead+usage.CacheWrite <= 0 {
		return nil
	}
	event := &Event{Route: live.Route, Destination: live.Route, Class: classUnobserved, Sent: now, Read: usage.CacheRead,
		Write: usage.CacheWrite, Confidence: Unsure, Reason: reason, Coverage: map[string]time.Time{}, Session: live.Session,
		Generation: live.Generation}
	k.event, k.restored = event, true
	return event
}

// restore takes the session's stored clock once per chat: its event, or with none an assumed window from the newest assistant reply. nil
// stored means the session has no stored clock. A caller whose read failed does not call it, and the window stays storage_unavailable
func (k *clock) restore(stored *sessions.CacheClock, fallback Fallback, session string) {
	if k.restored {
		return
	}
	k.restored = true
	if stored == nil {
		return
	}
	if event, ok := ParseEvent(stored.Text); ok {
		event.Session = cmp.Or(event.Session, session)
		k.event = event
		return
	}
	if !stored.LastAssistant.IsZero() {
		k.event = fallbackEvent(stored, fallback, session)
	}
}

// window returns the window of the session's next request, nil when the session never touched a cache
func (k *clock) window(live Witness) *Window {
	if k.event == nil {
		if k.restored {
			return nil
		}
		return unknownWindow(reasonStorage, nil)
	}
	if reason := invalid(k.event, live.Session, live.Generation, &live.Route); reason != "" {
		return unknownWindow(reason, k.event)
	}
	return windowOf(k.event)
}

// diverged returns where the sent request stopped extending the newest answered one, empty when the wire records no body
func (k *clock) diverged(sent *provider.Sent) string {
	var current []Piece
	if sent != nil {
		current = Pieces(sent.Body)
	}
	if current == nil {
		k.answered = nil
		return ""
	}
	kind := Diverged(k.answered, current)
	k.answered = current
	return kind
}

// coldAt reports whether a rewrite of the history breaks no cache: the route changed, or a proven or declared window is past its
// estimated end while no keep-alive awaits its reply
func coldAt(w *Window, inFlight, now time.Time) bool {
	if Moved(w) {
		return true
	}
	return inFlight.IsZero() && w != nil && (w.Confidence == Proven || w.Confidence == Declared) && Cold(w, now)
}

// StoredWindow returns the window of a session no chat holds, from its stored clock, checked against the session's generation and its
// saved route. It is nil when the text holds no event
func StoredWindow(text, session string, generation int64, saved provider.Route) *Window {
	event, ok := ParseEvent(text)
	if !ok {
		return nil
	}
	reason := invalid(event, session, generation, nil)
	if reason == "" && savedRouteChanged(event, RouteOf(saved)) {
		reason = reasonRouteChanged
	}
	if reason != "" {
		return unknownWindow(reason, event)
	}
	return windowOf(event)
}

// Warm reports a window certainly warm at now: before its guaranteed end
func Warm(w *Window, now time.Time) bool {
	return w != nil && !w.Guaranteed.IsZero() && now.Before(w.Guaranteed)
}

// Cold reports a window certainly gone at now: past its estimated end, never for an unknown window or one with no estimate
func Cold(w *Window, now time.Time) bool {
	return w != nil && w.Confidence != Unsure && !w.Estimated.IsZero() && !now.Before(w.Estimated)
}

// Moved reports a window that is unknown because the session's route changed since the newest reply that read or wrote the cache: the
// route has never seen the prefix, so its first request writes it whole
func Moved(w *Window) bool {
	return w != nil && w.Reason == reasonRouteChanged
}

// WarmUntil returns when the session's cache goes cold: the window's estimated end, pushed on by a keep-alive sent at inFlight that
// awaits its reply
func WarmUntil(w *Window, inFlight time.Time) (time.Time, State) {
	if w == nil {
		return time.Time{}, Unknown
	}
	if w.Confidence == Unsure {
		if w.Reason == reasonCompacted || w.Reason == reasonRouteChanged || w.Reason == reasonRotated {
			return time.Time{}, Gone
		}
		return time.Time{}, Unknown
	}
	if w.Estimated.IsZero() {
		return time.Time{}, Unknown
	}
	end := w.Estimated
	if !inFlight.IsZero() {
		end = later(end, inFlight.Add(Tiers[w.Tier]))
	}
	return end, Live
}

// DeclaredTier returns the tier the event's writes went to when the route declares it and the reply named no split, empty otherwise
func DeclaredTier(e *Event) string {
	if e == nil {
		return ""
	}
	return declaredTier(e.Class, e.Requested, e.Write, e.Ceiling)
}

// RequestTier returns the tier writes of the sent request go to under its route's rule and ceiling, before or without its reply. Pass
// writes 1 for the tier a request in flight asks
func RequestTier(sent *provider.Sent, ceiling string, writes int64) string {
	if sent == nil {
		return ""
	}
	class, requested := classOf(sent.Attempt)
	return declaredTier(class, requested, writes, ceiling)
}

func declaredTier(class, requested string, writes int64, ceiling string) string {
	if writes <= 0 {
		return ""
	}
	judged, ok := verdictOf(class, requested, provider.Writes{}, ceiling)
	if !ok || judged.confidence != Declared || len(judged.tiers) == 0 {
		return ""
	}
	return judged.tiers[len(judged.tiers)-1]
}

// JSON returns the event as the session stores it
func (e *Event) JSON() string {
	if e == nil {
		return ""
	}
	wire := eventWire{Route: e.Route[:], Destination: e.Destination[:], Class: e.Class, Requested: text(e.Requested), Sent: epoch(e.Sent),
		Read: e.Read, Write: e.Write, Tier: text(e.Tier), Confidence: e.Confidence, Reason: e.Reason, Coverage: map[string]float64{},
		Guaranteed: moment(e.Guaranteed), Estimated: moment(e.Estimated), Session: e.Session, Generation: &e.Generation,
		Upstream: text(e.Upstream), Ceiling: e.Ceiling}
	for tier, deadline := range e.Coverage {
		wire.Coverage[tier] = epoch(deadline)
	}
	data, err := json.Marshal(wire)
	if err != nil {
		return ""
	}
	return string(data)
}

// ParseEvent reads an event as JSON returns it, false for any other text
func ParseEvent(text string) (*Event, bool) {
	var fields map[string]json.RawMessage
	if json.Unmarshal([]byte(text), &fields) != nil || fields == nil {
		return nil, false
	}
	for _, name := range [...]string{"route", "destination", "route_class", "requested_ttl", "sent_at", "read_tokens", "write_tokens",
		"tier", "confidence", "reason", "generation"} {
		if _, ok := fields[name]; !ok {
			return nil, false
		}
	}
	decoder := json.NewDecoder(strings.NewReader(text))
	decoder.DisallowUnknownFields()
	var wire eventWire
	if decoder.Decode(&wire) != nil || len(wire.Route) != 3 || len(wire.Destination) != 3 || wire.Generation == nil ||
		wire.Confidence != Unsure && wire.Confidence.rank() == 0 || !instant(wire.Sent) {
		return nil, false
	}
	event := &Event{Route: RouteKey(wire.Route), Destination: RouteKey(wire.Destination), Class: wire.Class, Requested: deref(wire.Requested),
		Sent: fromEpoch(wire.Sent), Read: wire.Read, Write: wire.Write, Tier: deref(wire.Tier), Confidence: wire.Confidence,
		Reason: wire.Reason, Coverage: make(map[string]time.Time, len(wire.Coverage)), Session: wire.Session, Generation: *wire.Generation,
		Upstream: deref(wire.Upstream), Ceiling: wire.Ceiling}
	for tier, deadline := range wire.Coverage {
		if !instant(deadline) {
			return nil, false
		}
		event.Coverage[tier] = fromEpoch(deadline)
	}
	for _, end := range []struct {
		value *float64
		into  *time.Time
	}{{wire.Guaranteed, &event.Guaranteed}, {wire.Estimated, &event.Estimated}} {
		if end.value != nil {
			if !instant(*end.value) {
				return nil, false
			}
			*end.into = fromEpoch(*end.value)
		}
	}
	return event, true
}

// eventWire is the stored shape of an event, times in seconds since the epoch and null for what is not known
type eventWire struct {
	Route       []string           `json:"route"`
	Destination []string           `json:"destination"`
	Class       string             `json:"route_class"`
	Requested   *string            `json:"requested_ttl"`
	Sent        float64            `json:"sent_at"`
	Read        int64              `json:"read_tokens"`
	Write       int64              `json:"write_tokens"`
	Tier        *string            `json:"tier"`
	Confidence  Confidence         `json:"confidence"`
	Reason      string             `json:"reason"`
	Coverage    map[string]float64 `json:"coverage"`
	Guaranteed  *float64           `json:"guaranteed_until"`
	Estimated   *float64           `json:"estimated_until"`
	Session     string             `json:"session_id"`
	Generation  *int64             `json:"generation"`
	Upstream    *string            `json:"upstream"`
	Ceiling     string             `json:"ceiling,omitempty"`
}

// invalid returns why the event no longer describes the cache the next request reaches, empty while it does. A nil route skips the route
func invalid(e *Event, session string, generation int64, route *RouteKey) string {
	switch {
	case e.Session != "" && e.Session != session:
		return reasonRotated
	case generation == StorageUnavailable || e.Generation == StorageUnavailable:
		return reasonStorage
	case e.Generation != generation:
		return reasonCompacted
	case route != nil && e.Route != *route:
		return reasonRouteChanged
	}
	return ""
}

// savedRouteChanged reports a saved route that differs from the event's in a part the session saved
func savedRouteChanged(e *Event, saved RouteKey) bool {
	for i, part := range saved {
		if part != "" && part != e.Route[i] {
			return true
		}
	}
	return false
}

func unknownWindow(reason string, e *Event) *Window {
	w := &Window{Confidence: Unsure, Reason: reason}
	if e != nil {
		w.Refreshed = e.Sent
	}
	return w
}

func windowOf(e *Event) *Window {
	if e.Confidence == Unsure || e.Estimated.IsZero() && e.Guaranteed.IsZero() {
		return unknownWindow(e.Reason, e)
	}
	coverage := make(map[string]time.Time, len(e.Coverage))
	for tier, deadline := range e.Coverage {
		coverage[tier] = deadline
	}
	return &Window{Guaranteed: e.Guaranteed, Estimated: e.Estimated, Refreshed: e.Sent, Tier: e.Tier, Confidence: e.Confidence,
		Reason: e.Reason, Coverage: coverage}
}

func fallbackEvent(stored *sessions.CacheClock, fallback Fallback, session string) *Event {
	class, requested := classAutomatic, ""
	if fallback.Marked {
		class, requested = classMarked, fallback.Tier
	}
	judged, _ := verdictOf(class, requested, provider.Writes{}, fallback.Ceiling)
	var longest time.Duration
	for _, tier := range judged.tiers {
		longest = max(longest, Tiers[tier])
	}
	event := &Event{Route: fallback.Route, Destination: fallback.Route, Class: class, Requested: requested, Sent: stored.LastAssistant,
		Confidence: Unsure, Reason: restoredReason + judged.reason, Coverage: map[string]time.Time{}, Session: session,
		Generation: stored.Generation, Ceiling: fallback.Ceiling}
	if len(judged.tiers) > 0 {
		event.Tier = judged.tiers[len(judged.tiers)-1]
	}
	if longest > 0 {
		event.Confidence, event.Estimated = Assumed, stored.LastAssistant.Add(longest)
	}
	return event
}

func attemptOf(sent *provider.Sent, now time.Time) (provider.Attempt, time.Time) {
	if sent == nil {
		return provider.Attempt{}, now
	}
	if sent.At.IsZero() {
		return sent.Attempt, now
	}
	return sent.Attempt, sent.At
}

// classOf returns the route class an attempt was sent under and the lifetime it asked for
func classOf(attempt provider.Attempt) (string, string) {
	requested := cmp.Or(attempt.Marker, attempt.Tier)
	if attempt.Marked || attempt.Marker != "" {
		return classMarked, requested
	}
	return classAutomatic, requested
}

// verdictOf returns the tiers a reply guarantees for what it wrote, under its class's rule, false for a class with no rule. A marked
// request declares the tier it asked for, clamped to the route's ceiling, and an automatic one declares half an hour; tiers the reply
// names are proven
func verdictOf(class, requested string, writes provider.Writes, ceiling string) (verdict, bool) {
	var proven []string
	for i, tier := range provider.WriteTiers {
		if writes[i] > 0 {
			proven = append(proven, tier)
		}
	}
	switch class {
	case classAutomatic:
		if len(proven) > 0 {
			return verdict{tiers: proven, confidence: Proven, reason: "write_tier"}, true
		}
		return verdict{tiers: []string{automaticFloor}, confidence: Declared, reason: "automatic_30m"}, true
	case classMarked:
		judged := verdict{tiers: proven, confidence: Proven, reason: "usage_split"}
		if len(proven) == 0 {
			judged = verdict{tiers: []string{cmp.Or(requested, "5m")}, confidence: Declared, reason: "requested"}
		}
		limit, capped := Tiers[ceiling]
		if !capped {
			return judged, true
		}
		if !slices.ContainsFunc(judged.tiers, func(tier string) bool { return Tiers[tier] > limit }) {
			if len(proven) == 0 {
				judged.reason = ceilingReason + ceiling
			}
			return judged, true
		}
		var clamped []string
		for _, tier := range judged.tiers {
			if Tiers[tier] > limit {
				tier = ceiling
			}
			if !slices.Contains(clamped, tier) {
				clamped = append(clamped, tier)
			}
		}
		slices.SortStableFunc(clamped, func(a, b string) int { return cmp.Compare(Tiers[a], Tiers[b]) })
		return verdict{tiers: clamped, confidence: Declared, reason: ceilingReason + ceiling}, true
	}
	return verdict{}, false
}

// foldCoverage returns the coverage after a reply and whether earlier coverage carried over. A read refreshes every live tier by the
// class's rule, and a write, or a read with nothing carried, adds the tiers it guarantees; a tier present twice keeps the earlier deadline
func foldCoverage(previous *Event, judged verdict, class string, at time.Time, read, write int64) (map[string]time.Time, bool) {
	var refresh func(deadline time.Time, tier string) time.Time
	switch class {
	case classMarked:
		refresh = func(_ time.Time, tier string) time.Time { return at.Add(Tiers[tier]) }
	case classAutomatic:
		refresh = func(deadline time.Time, _ string) time.Time { return later(deadline, at.Add(Tiers[automaticFloor])) }
	default:
		return map[string]time.Time{}, false
	}
	coverage := map[string]time.Time{}
	if read > 0 && previous != nil {
		for tier, deadline := range previous.Coverage {
			if _, known := Tiers[tier]; known && deadline.After(at) {
				coverage[tier] = refresh(deadline, tier)
			}
		}
	}
	carried := len(coverage) > 0
	if write > 0 || !carried {
		for _, tier := range judged.tiers {
			life, known := Tiers[tier]
			if !known {
				continue
			}
			deadline := at.Add(life)
			if kept, ok := coverage[tier]; !ok || deadline.Before(kept) {
				coverage[tier] = deadline
			}
		}
	}
	return coverage, carried
}

func ends(coverage map[string]time.Time) (time.Time, time.Time) {
	var first, last time.Time
	for _, deadline := range coverage {
		if first.IsZero() || deadline.Before(first) {
			first = deadline
		}
		if last.IsZero() || deadline.After(last) {
			last = deadline
		}
	}
	return first, last
}

// earliest returns the tier of the earliest deadline, the shorter tier on a tie
func earliest(coverage map[string]time.Time) string {
	var found string
	for tier, deadline := range coverage {
		if found == "" || deadline.Before(coverage[found]) ||
			deadline.Equal(coverage[found]) && (Tiers[tier] < Tiers[found] || Tiers[tier] == Tiers[found] && tier < found) {
			found = tier
		}
	}
	return found
}

// estimatedEnd returns when the entry is treated as gone: on a local route its server's unload counted from idle, when the reply ended,
// or no end; otherwise the latest deadline, stretched by a longer retention the request asked for and never below a carried estimate
func estimatedEnd(coverage map[string]time.Time, f Fold, retention string, at time.Time, previous *Event, carried bool, idle time.Time) time.Time {
	if len(coverage) == 0 {
		return time.Time{}
	}
	if f.Local || models.Local(f.Route.BaseURL) {
		if f.Evicts > 0 {
			return later(at, idle).Add(f.Evicts)
		}
		return time.Time{}
	}
	_, estimated := ends(coverage)
	if retention == "24h" {
		estimated = later(estimated, at.Add(24*time.Hour))
	}
	if carried && previous != nil && !previous.Estimated.IsZero() {
		estimated = later(estimated, previous.Estimated)
	}
	return estimated
}

// confidenceOf returns the confidence and reason of a folded reply: a pure read keeps the carried proof, and a write over carried coverage
// is as sure as the weaker of the two
func confidenceOf(judged verdict, previous *Event, carried bool, write int64) (Confidence, string) {
	if !carried || previous == nil {
		return judged.confidence, judged.reason
	}
	if write == 0 {
		return previous.Confidence, previous.Reason
	}
	if previous.Confidence.rank() < judged.confidence.rank() {
		return previous.Confidence, judged.reason
	}
	return judged.confidence, judged.reason
}

// learn feeds the route store the reply's gap since the same prefix was last touched, against the tier the clock held for it, and with no
// store returns that observation for the caller to write. A reply of another upstream than the one that cached the prefix teaches nothing
func learn(routes *Routes, previous *Event, f Fold, explicit bool, read, write int64, at time.Time, witness Witness, now time.Time) *Observation {
	if previous != nil && previous.Upstream != "" && f.Upstream != "" && previous.Upstream != f.Upstream {
		return nil
	}
	observation := Observation{Route: f.Route, Explicit: explicit, Read: read, Write: write, Replay: f.Replay, Session: witness.Session,
		Profile: witness.Profile, Now: now}
	if previous != nil {
		observation.Gap, observation.Known, observation.Tier = at.Sub(previous.Sent), true, Tiers[previous.Tier]
	}
	if routes == nil {
		return &observation
	}
	routes.Observe(observation)
	return nil
}

func later(a, b time.Time) time.Time {
	if b.After(a) {
		return b
	}
	return a
}

// endpoint returns the address with only its proven equivalent parts made canonical: the scheme and host in lower case, a default port
// and a final slash dropped, no fragment, and no password
func endpoint(address string) string {
	if address == "" || strings.ContainsFunc(address, func(r rune) bool { return r <= 0x20 }) {
		return address
	}
	before, _, _ := strings.Cut(address, "#")
	query := strings.Contains(before, "?")
	parsed, err := url.Parse(address)
	if err != nil || parsed.Scheme == "" || parsed.Hostname() == "" {
		return address
	}
	scheme := strings.ToLower(parsed.Scheme)
	host := strings.ToLower(parsed.Hostname())
	if bare, zone, zoned := strings.Cut(parsed.Hostname(), "%"); zoned {
		host = strings.ToLower(bare) + "%" + zone
	}
	if strings.HasPrefix(parsed.Host, "[") || strings.Contains(host, ":") {
		host = "[" + host + "]"
	}
	if text := parsed.Port(); text != "" {
		port, err := strconv.Atoi(text)
		if err != nil || port > 65535 {
			return address
		}
		if !(scheme == "http" && port == 80 || scheme == "https" && port == 443) {
			host += ":" + strconv.Itoa(port)
		}
	}
	if parsed.User != nil {
		host = url.User(parsed.User.Username()).String() + "@" + host
	}
	path := parsed.EscapedPath()
	if !query {
		path = strings.TrimSuffix(path, "/")
	}
	normalized := scheme + "://" + host + path
	if query {
		normalized += "?" + parsed.RawQuery
	}
	return normalized
}

func epoch(t time.Time) float64 {
	return float64(t.UnixNano()) / float64(time.Second)
}

func fromEpoch(seconds float64) time.Time {
	whole, fraction := math.Modf(seconds)
	return time.Unix(int64(whole), int64(math.Round(fraction*float64(time.Second))))
}

// instant reports seconds since the epoch that a time holds
func instant(seconds float64) bool {
	return !math.IsNaN(seconds) && math.Abs(seconds) < 1e11
}

func moment(t time.Time) *float64 {
	if t.IsZero() {
		return nil
	}
	seconds := epoch(t)
	return &seconds
}

func text(value string) *string {
	if value == "" {
		return nil
	}
	return &value
}

func deref(value *string) string {
	if value == nil {
		return ""
	}
	return *value
}
