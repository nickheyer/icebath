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

	"github.com/lotekrelay/icebath/v2/internal/models"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
)

// Confidence indicates how reliably a cache window's TTL is known.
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

// State represents the cache status returned by WarmUntil (Unknown, Gone, or Live).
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

// StorageUnavailable is a sentinel generation used when the session store cannot be read.
const StorageUnavailable int64 = -1

// ReasonRuntime is the reason recorded for an unobserved runtime with an unobservable cache window.
const ReasonRuntime = "unobserved_runtime"

const (
	reasonRotated      = "session_rotated"
	reasonStorage      = "storage_unavailable"
	reasonCompacted    = "compacted"
	reasonRouteChanged = "route_changed"
	restoredReason     = "restored_from_transcript:"
	ceilingReason      = "route_ceiling_"
)

// Route classes: marked requests declare a TTL that reads reset, while unmarked requests use an automatic prefix cache renewed for at least 30m on reads.
const (
	classMarked     = "marked"
	classAutomatic  = "automatic"
	classUnobserved = "unobserved"
	automaticFloor  = "30m"
)

// TierLife returns how long the named prompt cache tier lasts, or 0 when name is not a tier.
func TierLife(name string) time.Duration {
	switch name {
	case "5m":
		return 5 * time.Minute
	case "30m":
		return 30 * time.Minute
	case "1h":
		return time.Hour
	case "12h":
		return 12 * time.Hour
	}
	return 0
}

// RouteKey identifies a cache namespace by provider, normalized endpoint URL, and model.
type RouteKey [3]string

// RouteOf returns the RouteKey for route.
func RouteOf(route provider.Route) RouteKey {
	return RouteKey{cmp.Or(route.Provider, route.Spec), endpoint(route.Shown()), route.Model}
}

// Event records cache state after a reply that read or wrote the cache, including Route, Destination, and per-tier expiration Coverage.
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
	// Ceiling is the maximum cache tier supported by the route
	Ceiling string
}

// Window describes when a cached prefix is warm (certain until Guaranteed, expired by Estimated).
type Window struct {
	Guaranteed, Estimated, Refreshed time.Time
	Tier                             string
	Confidence                       Confidence
	Reason                           string
	Coverage                         map[string]time.Time
}

// Witness captures the session ID, context generation, rewrite count, route, and profile for validating cache continuity.
type Witness struct {
	Session    string
	Generation int64
	Rewrites   int
	Route      RouteKey
	Profile    string
}

// Fold contains reply metadata to incorporate into the cache clock.
type Fold struct {
	Usage provider.Usage
	// Route is the destination route for the request
	Route provider.Route
	// Sent is the recorded attempt, or nil if unavailable
	Sent *provider.Sent
	// Witness is the context captured when arming a keep-alive, or nil on a normal turn reply.
	Witness  *Witness
	Upstream string
	// Ceiling is the maximum cache tier supported by the route, or empty if uncapped
	Ceiling string
	// Local indicates a local/LAN route that evicts on memory pressure rather than TTL, and Evicts is the model unload timeout (0 if never).
	Local  bool
	Evicts time.Duration
	// Replay indicates a keep-alive request that resent the unchanged prefix
	Replay bool
}

// Fallback provides route and tier defaults for reconstructing an assumed window when no stored clock exists.
type Fallback struct {
	// Route is the session's route
	Route RouteKey
	// Marked indicates whether requests use cache markers, and Tier is the requested TTL
	Marked  bool
	Tier    string
	Ceiling string
}

// clock tracks the cache state for a Chat (callers must hold the Chat mutex).
type clock struct {
	event *Event
	// restored indicates whether the stored clock was loaded or superseded by a reply
	restored bool
	// answered stores the prompt pieces from the latest answered request
	answered []Piece
	// lesson is the pending route observation to record after releasing the Chat lock
	lesson *Observation
}

// taught returns and clears the pending route observation from the latest fold.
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

// fold updates the clock from a reply and returns the new Event, or nil when the reply reported zero cache read and write tokens.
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

// silentMiss records a cache miss observation when an eligible prompt yields zero cache read and write tokens on a warm route.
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

// unobserved records cache activity from an external runtime with an unobservable TTL and window.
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

// restore initializes the clock once from stored data or falls back to an assumed window from the last assistant timestamp.
// Callers skip restore if reading storage failed so the window stays storage_unavailable.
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

// window returns the current cache Window for live, or nil if no cache has been used.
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

// diverged reports where sent stopped extending the previous answered request, or empty if no body was recorded.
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

// coldAt reports whether rewriting history will not break a live cache (route changed, or proven/declared window expired with no in-flight keep-alive).
func coldAt(w *Window, inFlight, now time.Time) bool {
	if Moved(w) {
		return true
	}
	return inFlight.IsZero() && w != nil && (w.Confidence == Proven || w.Confidence == Declared) && Cold(w, now)
}

// StoredWindow parses a stored clock string and validates it against session, generation, and saved route, returning nil if invalid.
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

// Warm reports whether w is guaranteed warm at now.
func Warm(w *Window, now time.Time) bool {
	return w != nil && !w.Guaranteed.IsZero() && now.Before(w.Guaranteed)
}

// Cold reports whether w is known to be expired at now.
func Cold(w *Window, now time.Time) bool {
	return w != nil && w.Confidence != Unsure && !w.Estimated.IsZero() && !now.Before(w.Estimated)
}

// Moved reports whether w is unknown because the session route changed since the last cached reply.
func Moved(w *Window) bool {
	return w != nil && w.Reason == reasonRouteChanged
}

// WarmUntil returns the estimated expiry time and State of w, extended by any in-flight keep-alive.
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
		end = later(end, inFlight.Add(TierLife(w.Tier)))
	}
	return end, Live
}

// DeclaredTier returns the inferred write tier for e when declared by the route and no split was reported.
func DeclaredTier(e *Event) string {
	if e == nil {
		return ""
	}
	return declaredTier(e.Class, e.Requested, e.Write, e.Ceiling)
}

// RequestTier returns the declared write tier for sent under ceiling, or empty if writes <= 0.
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

// JSON serializes the Event for session persistence.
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

// ParseEvent decodes a persisted Event from JSON.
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

// eventWire is the JSON persistence schema for Event, with Unix timestamps in seconds.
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

// invalid returns the invalidation reason if e no longer applies to the current session, generation, or route.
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

// savedRouteChanged reports whether any non-empty field of saved differs from e.Route.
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
		longest = max(longest, TierLife(tier))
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

// classOf returns the cache class (marked or automatic) and requested TTL for attempt.
func classOf(attempt provider.Attempt) (string, string) {
	requested := cmp.Or(attempt.Marker, attempt.Tier)
	if attempt.Marked || attempt.Marker != "" {
		return classMarked, requested
	}
	return classAutomatic, requested
}

// verdictOf determines the cache tiers and confidence from the class, requested TTL, reported write splits, and route ceiling.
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
		limit := TierLife(ceiling)
		if limit == 0 {
			return judged, true
		}
		if !slices.ContainsFunc(judged.tiers, func(tier string) bool { return TierLife(tier) > limit }) {
			if len(proven) == 0 {
				judged.reason = ceilingReason + ceiling
			}
			return judged, true
		}
		var clamped []string
		for _, tier := range judged.tiers {
			if TierLife(tier) > limit {
				tier = ceiling
			}
			if !slices.Contains(clamped, tier) {
				clamped = append(clamped, tier)
			}
		}
		slices.SortStableFunc(clamped, func(a, b string) int { return cmp.Compare(TierLife(a), TierLife(b)) })
		return verdict{tiers: clamped, confidence: Declared, reason: ceilingReason + ceiling}, true
	}
	return verdict{}, false
}

// foldCoverage updates per-tier deadlines after a reply and reports whether prior coverage carried over.
func foldCoverage(previous *Event, judged verdict, class string, at time.Time, read, write int64) (map[string]time.Time, bool) {
	var refresh func(deadline time.Time, tier string) time.Time
	switch class {
	case classMarked:
		refresh = func(_ time.Time, tier string) time.Time { return at.Add(TierLife(tier)) }
	case classAutomatic:
		refresh = func(deadline time.Time, _ string) time.Time { return later(deadline, at.Add(TierLife(automaticFloor))) }
	default:
		return map[string]time.Time{}, false
	}
	coverage := map[string]time.Time{}
	if read > 0 && previous != nil {
		for tier, deadline := range previous.Coverage {
			if TierLife(tier) > 0 && deadline.After(at) {
				coverage[tier] = refresh(deadline, tier)
			}
		}
	}
	carried := len(coverage) > 0
	if write > 0 || !carried {
		for _, tier := range judged.tiers {
			life := TierLife(tier)
			if life == 0 {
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

// earliest returns the tier with the earliest deadline, breaking ties by shorter duration.
func earliest(coverage map[string]time.Time) string {
	var found string
	for tier, deadline := range coverage {
		if found == "" || deadline.Before(coverage[found]) ||
			deadline.Equal(coverage[found]) && (TierLife(tier) < TierLife(found) || TierLife(tier) == TierLife(found) && tier < found) {
			found = tier
		}
	}
	return found
}

// estimatedEnd computes the estimated expiry time from coverage, local eviction timeout, 24h retention, and prior carried estimates.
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

// confidenceOf combines the judged verdict confidence with any carried prior confidence.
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

// learn records a route observation from the reply gap, or returns it if routes is nil, skipping mismatched upstreams.
func learn(routes *Routes, previous *Event, f Fold, explicit bool, read, write int64, at time.Time, witness Witness, now time.Time) *Observation {
	if previous != nil && previous.Upstream != "" && f.Upstream != "" && previous.Upstream != f.Upstream {
		return nil
	}
	observation := Observation{Route: f.Route, Explicit: explicit, Read: read, Write: write, Replay: f.Replay, Session: witness.Session,
		Profile: witness.Profile, Now: now}
	if previous != nil {
		observation.Gap, observation.Known, observation.Tier = at.Sub(previous.Sent), true, TierLife(previous.Tier)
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

// endpoint normalizes an endpoint URL (lowercase scheme/host, drop default ports, trailing slashes, fragments, and passwords).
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

// instant reports whether seconds is a valid finite Unix timestamp.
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
