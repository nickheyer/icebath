// Package remote serves profile settings from a Remote Config server instead of local config.yaml files.
// Settings are fetched fail-closed on startup, polled in the background, and patched optimistically with lock and secret checks.
package remote

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"math/rand/v2"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Polling intervals and initial boot retry ceiling.
const (
	pollEvery = 5 * time.Minute
	pollFloor = 30 * time.Second
	// retryCap bounds the delay between initial fetch attempts.
	retryCap = 20 * time.Second
)

// bootRetries lists backoff delays for the second and third initial fetch attempts.
var bootRetries = []time.Duration{10 * time.Second, 20 * time.Second}

// maxPrepare limits retries when concurrent updates invalidate a prepared patch before submission.
const maxPrepare = 3

// profileName matches valid remote profile identifiers.
var profileName = lazyRegexp(`^[a-z0-9][a-z0-9_-]{0,63}$`)

// lazyRegexp compiles expr the first time it is asked for and returns that regexp on every call.
func lazyRegexp(expr string) func() *regexp.Regexp {
	return sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(expr) })
}

// valueRefusal reports whether an HTTP status and error code pair is treated as a value validation error.
func valueRefusal(pair string) bool {
	switch pair {
	case "400 config_secret_literal", "400 config_value_invalid", "400 config_path_invalid", "400 config_path_reserved",
		"413 config_level_too_large", "413 config_body_too_large":
		return true
	}
	return false
}

// UnavailableError reports that Remote Config could not load a profile's settings at startup.
type UnavailableError struct{ Message string }

func (e *UnavailableError) Error() string { return e.Message }

// WriteError reports a rejected or failed remote settings update.
type WriteError struct {
	Message string
	Code    string
}

func (e *WriteError) Error() string { return e.Message }

// LockedError reports a write rejected because a higher config level locks the target key.
type LockedError struct {
	*WriteError
	Path  string
	Level string
}

func (e *LockedError) Unwrap() error { return e.WriteError }

func lockedError(lock Lock) *LockedError {
	path := Encode(lock.Path)
	return &LockedError{WriteError: &WriteError{Message: fmt.Sprintf("%s cannot be changed here because it is locked at the %s level.", path, lock.Level),
		Code: "config_key_locked"}, Path: path, Level: lock.Level}
}

// fetchFailure records a failed fetch attempt along with retry metadata.
type fetchFailure struct {
	detail     string
	retryable  bool
	retryAfter time.Duration
	asked      bool
	status     int
}

func (e *fetchFailure) Error() string { return e.detail }

// Backend manages Remote Config state, polling, and writes across profiles.
type Backend struct {
	mu       sync.Mutex
	profiles map[string]*Profile
	fetching map[string]*sync.Mutex
	grants   map[string]grant
	polling  bool
	stop     chan struct{}
	closed   bool
	// installed is called with the profile name whenever new settings are applied, before readers see them.
	installed atomic.Pointer[func(profile string)]
	// leasing acquires startup watchdog progress leases for blocking requests.
	leasing atomic.Pointer[func(expected time.Duration, phase string)]
}

// OnInstall registers a callback invoked whenever a profile installs new settings.
// The callback runs while the profile mutex is held, so it must return quickly without reading the profile.
func (b *Backend) OnInstall(installed func(profile string)) {
	b.installed.Store(&installed)
}

// leasePhase is the watchdog progress phase name for Remote Config requests.
const leasePhase = "remote_settings"

type leaseKey struct{}

// Leasing registers a callback to extend the startup watchdog deadline during blocking fetches, retries, and writes.
func (b *Backend) Leasing(lease func(expected time.Duration, phase string)) {
	b.leasing.Store(&lease)
}

// leased attaches the backend's progress lease callback to ctx when present.
func (b *Backend) leased(ctx context.Context) context.Context {
	if b == nil {
		return ctx
	}
	if held := b.leasing.Load(); held != nil && *held != nil {
		return context.WithValue(ctx, leaseKey{}, *held)
	}
	return ctx
}

// lease extends the startup watchdog deadline via the callback stored in ctx, if any.
func lease(ctx context.Context, expected time.Duration) {
	if take, ok := ctx.Value(leaseKey{}).(func(expected time.Duration, phase string)); ok {
		take(expected, leasePhase)
	}
}

// Held reports whether settings for profile name are already cached in memory.
func (b *Backend) Held(name string) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.profiles[name] != nil
}

func New() *Backend {
	return &Backend{profiles: map[string]*Profile{}, fetching: map[string]*sync.Mutex{}, grants: map[string]grant{}, stop: make(chan struct{})}
}

// Profile holds the resolved remote settings and upper-level locks for a single profile.
type Profile struct {
	backend *Backend
	name    string
	env     Env
	// judge reports whether a path holds a secret, set via Judge.
	judge atomic.Pointer[func(path []string) bool]

	mu        sync.Mutex
	doc       map[string]any
	etag      string
	version   int
	locks     []Lock
	fetched   time.Time
	failure   string
	next      time.Time
	installed int
}

// Profile returns the cached Profile or fetches it on first access (retrying twice on transient errors), returning *UnavailableError on failure.
func (b *Backend) Profile(ctx context.Context, name string, env Env) (*Profile, error) {
	b.mu.Lock()
	if p := b.profiles[name]; p != nil {
		b.mu.Unlock()
		return p, nil
	}
	lock := b.fetching[name]
	if lock == nil {
		lock = &sync.Mutex{}
		b.fetching[name] = lock
	}
	b.mu.Unlock()
	p, err := b.boot(b.leased(ctx), name, env, lock)
	if err != nil {
		return nil, err
	}
	b.poll()
	return p, nil
}

func (b *Backend) boot(ctx context.Context, name string, env Env, lock *sync.Mutex) (*Profile, error) {
	if !profileName().MatchString(name) {
		return nil, &UnavailableError{Message: fmt.Sprintf("%q is not a valid remote profile name. Use lowercase letters, digits, "+
			"dashes, and underscores.", name)}
	}
	if strings.TrimSpace(env(InstanceEnv)) == "" {
		return nil, &UnavailableError{Message: InstanceEnv + " is not set, so the remote config server cannot identify this icebath instance. " +
			"icebath cannot start without its remote settings."}
	}
	delays := append([]time.Duration(nil), bootRetries...)
	for {
		p, err := func() (*Profile, error) {
			token, err := b.fetchBearer(ctx, env)
			if err != nil {
				return nil, err
			}
			lock.Lock()
			defer lock.Unlock()
			b.mu.Lock()
			p := b.profiles[name]
			b.mu.Unlock()
			if p != nil {
				return p, nil
			}
			p = &Profile{backend: b, name: name, env: env, doc: map[string]any{}}
			if _, err := p.fetch(ctx, false, token, false); err != nil {
				return nil, err
			}
			b.mu.Lock()
			b.profiles[name] = p
			b.mu.Unlock()
			// Notify again after registering p so callers checking Held see the profile before any reads occur.
			if installed := b.installed.Load(); installed != nil {
				(*installed)(name)
			}
			return p, nil
		}()
		if err == nil {
			return p, nil
		}
		failed, ok := errors.AsType[*fetchFailure](err)
		if !ok {
			return nil, err
		}
		if failed.retryable && len(delays) > 0 {
			wait := delays[0]
			if failed.asked && failed.retryAfter > wait {
				wait = failed.retryAfter
			}
			wait, delays = min(wait, retryCap), delays[1:]
			log.Warn().Msgf("Remote Config: fetch for profile %s failed (%s), retrying in %.0fs", strconv.Quote(name), failed,
				wait.Seconds())
			lease(ctx, wait)
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(wait):
			}
			continue
		}
		return nil, &UnavailableError{Message: fmt.Sprintf("Failed to load remote settings for profile %s from %s: %s. icebath cannot "+
			"start without remote settings while ICEBATH_CONFIG_BACKEND is remote.", strconv.Quote(name), shownURL(env), failed)}
	}
}

// fetchBearer retrieves an access token, wrapping CredentialError values into fetchFailure.
func (b *Backend) fetchBearer(ctx context.Context, env Env) (string, error) {
	token, err := b.bearer(ctx, env)
	if credential, ok := errors.AsType[*CredentialError](err); ok {
		return "", &fetchFailure{detail: err.Error(), retryable: credential.Retryable}
	}
	return token, err
}

// fetch performs a GET for the profile settings (optionally conditional) and reports whether new settings were installed.
// When held is true, the caller already holds p.mu.
func (p *Profile) fetch(ctx context.Context, conditional bool, token string, held bool) (bool, error) {
	lock := func() func() {
		if held {
			return func() {}
		}
		p.mu.Lock()
		return p.mu.Unlock
	}
	unlock := lock()
	started, etag := p.installed, ""
	if conditional {
		etag = p.etag
	}
	unlock()
	if token == "" {
		var err error
		if token, err = p.backend.fetchBearer(ctx, p.env); err != nil {
			return false, err
		}
	}
	resp, err := request(ctx, p.env, "GET", p.name, etag, nil, token)
	if err != nil {
		if credential, ok := errors.AsType[*CredentialError](err); ok {
			return false, &fetchFailure{detail: err.Error(), retryable: credential.Retryable}
		}
		if _, ok := errors.AsType[*TransportError](err); ok {
			return false, &fetchFailure{detail: err.Error(), retryable: true}
		}
		return false, err
	}
	if resp.status == 304 && conditional {
		unlock := lock()
		p.fetched, p.failure = time.Now(), ""
		unlock()
		return false, nil
	}
	if resp.status == 200 {
		if problem := effectiveProblem(resp.body); problem != "" {
			return false, &fetchFailure{detail: "the remote config server returned a malformed response: " + problem, retryable: true}
		}
		unlock := lock()
		defer unlock()
		if p.installed != started {
			log.Debug().Msgf("Remote Config: discarded stale fetch for profile %s superseded by a write", strconv.Quote(p.name))
			return false, nil
		}
		p.install(resp.body, resp.etag)
		return true, nil
	}
	return false, &fetchFailure{detail: fmt.Sprintf("HTTP %d %s: %s", resp.status, resp.code(), resp.message()),
		retryable: resp.status >= 500 || resp.status == 429, retryAfter: resp.retryAfter, asked: resp.hasRetryAfter, status: resp.status}
}

// versionOf parses an integer version number from v.
func versionOf(v any) (int, bool) {
	if n, ok := v.(int); ok {
		return n, true
	}
	f, ok := v.(float64)
	if !ok || f != math.Trunc(f) || f < math.MinInt64 || f >= math.MaxInt64 {
		return 0, false
	}
	return int(f), true
}

// effectiveProblem validates that body contains a config map, integer profileVersion, and locks slice.
func effectiveProblem(body map[string]any) string {
	if _, ok := body["config"].(map[string]any); !ok {
		return fmt.Sprintf("config is %s instead of a map", kind(body["config"]))
	}
	if _, ok := versionOf(body["profileVersion"]); !ok {
		return fmt.Sprintf("profileVersion is %s instead of an integer", kind(body["profileVersion"]))
	}
	if _, ok := body["locks"].([]any); !ok {
		return fmt.Sprintf("locks is %s instead of a list", kind(body["locks"]))
	}
	return ""
}

func kind(v any) string {
	switch v.(type) {
	case nil:
		return "null"
	case map[string]any:
		return "a map"
	case []any:
		return "a list"
	case string:
		return "a string"
	case bool:
		return "a boolean"
	case int, float64:
		return "a number"
	}
	return "an unknown type"
}

// install updates the profile's document, version, locks, and poll schedule under p.mu, ignoring malformed lock entries.
func (p *Profile) install(body map[string]any, etag string) {
	// Notify before modifying fields so logs initialized by the callback capture subsequent updates.
	if p.backend != nil {
		if installed := p.backend.installed.Load(); installed != nil {
			(*installed)(p.name)
		}
	}
	var locks []Lock
	raw, _ := body["locks"].([]any)
	for _, entry := range raw {
		lock, ok := decodeLock(entry)
		if !ok {
			shown, _ := json.Marshal(entry)
			log.Warn().Str("profile", p.name).Msg("Remote Config: ignoring malformed lock entry " + string(shown))
			continue
		}
		locks = append(locks, lock)
	}
	p.doc = cloneDoc(body["config"].(map[string]any))
	p.etag = etag
	if p.etag == "" {
		p.etag, _ = body["etag"].(string)
	}
	p.version, _ = versionOf(body["profileVersion"])
	p.locks = locks
	p.installed++
	p.fetched, p.failure = time.Now(), ""
	p.next = time.Now().Add(time.Duration(float64(max(pollEvery, pollFloor)) * (0.9 + 0.2*rand.Float64())))
}

// decodeLock parses a lock entry from the server payload, defaulting nil levels to "upper".
func decodeLock(entry any) (Lock, bool) {
	m, ok := entry.(map[string]any)
	if !ok {
		return Lock{}, false
	}
	raw, ok := m["path"].(string)
	if !ok {
		return Lock{}, false
	}
	level, ok := m["level"]
	if !ok {
		return Lock{}, false
	}
	path, err := Decode(raw)
	if err != nil {
		return Lock{}, false
	}
	name := "upper"
	if level != nil {
		name = fmt.Sprint(level)
	}
	return Lock{Path: path, Level: name}, true
}

// Installed returns the number of settings snapshots installed on this profile.
func (p *Profile) Installed() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.installed
}

// Doc returns a deep copy of the profile's resolved settings.
func (p *Profile) Doc() map[string]any {
	p.mu.Lock()
	defer p.mu.Unlock()
	return cloneDoc(p.doc)
}

// Locks returns a copy of the profile's active upper-level locks.
func (p *Profile) Locks() []Lock {
	p.mu.Lock()
	defer p.mu.Unlock()
	return slices.Clone(p.locks)
}

// Refresh fetches updated settings if changed, recording any error while preserving current settings.
func (p *Profile) Refresh(ctx context.Context) error {
	_, err := p.fetch(p.backend.leased(ctx), true, "", false)
	if err != nil {
		p.mu.Lock()
		p.failure = err.Error()
		p.mu.Unlock()
	}
	return err
}

// Change represents a single key update or removal at the profile level.
// Writing nil masks an inherited scalar value (maps merge by key), whereas Unset deletes the profile override.
type Change struct {
	Key   string
	Value any
	Unset bool
}

// step holds a parsed Change path and its wire-encoded value.
type step struct {
	path  Path
	value any
	unset bool
}

// edit captures the normalized sets, unsets, and explicitly pinned leaf paths for retryable patch application.
type edit struct {
	sets   *pathMap
	unsets []Path
	pinned []Path
}

// Apply atomically applies changes at the profile level with optimistic concurrency and lock/secret validation.
// A map value replaces any existing map at that key. Patch intent is fixed on first preparation so retries preserve concurrent sibling edits.
func (p *Profile) Apply(ctx context.Context, changes []Change) error {
	if len(changes) == 0 {
		return nil
	}
	steps := make([]step, len(changes))
	for i, change := range changes {
		steps[i] = step{path: FromDotted(change.Key), unset: change.Unset}
		if change.Unset {
			continue
		}
		wire, err := toWire(change.Value, steps[i].path)
		if err != nil {
			return err
		}
		steps[i].value = wire
	}
	var fixed *edit
	return p.send(ctx, func() (*pathMap, []Path, error) {
		if fixed == nil {
			fixed = p.intent(steps)
		}
		return p.prepare(fixed)
	})
}

// Set updates key at the profile level, or unsets it when value is nil.
func (p *Profile) Set(ctx context.Context, key string, value any) error {
	return p.Apply(ctx, []Change{{Key: key, Value: value, Unset: value == nil}})
}

// Move atomically renames key from to to at the profile level, failing if to already exists and doing nothing if from is absent.
func (p *Profile) Move(ctx context.Context, from, to string) error {
	source, target := FromDotted(from), FromDotted(to)
	return p.send(ctx, func() (*pathMap, []Path, error) {
		value, held := lookup(p.doc, source)
		if !held {
			return nil, nil, nil
		}
		if _, taken := lookup(p.doc, target); taken {
			return nil, nil, &WriteError{Message: Encode(target) + " already exists in remote settings, so " + Encode(source) +
				" was not renamed.", Code: "config_key_taken"}
		}
		return p.prepare(p.intent([]step{{path: source, unset: true}, {path: target, value: clone(value)}}))
	})
}

// Judge registers the predicate used to detect secret literals before sending writes.
// When nil, paths are classified by name via credential.Secret.
func (p *Profile) Judge(secret func(path []string) bool) {
	p.judge.Store(&secret)
}

// intent computes the diff and pinned leaf paths for steps against the current document under p.mu.
func (p *Profile) intent(steps []step) *edit {
	base := cloneDoc(p.doc)
	next := cloneDoc(base)
	var named []Path
	for _, s := range steps {
		if s.unset {
			pop(next, s.path)
			continue
		}
		put(next, s.path, clone(s.value))
		named = append(named, s.path)
	}
	sets, unsets := intentDiff(base, next, nil)
	// Keep explicitly written keys at the profile level even if an upper level already matches them.
	pinned := &pathMap{}
	for _, path := range named {
		value, found := lookup(next, path)
		if !found {
			// Removed by a subsequent step in the same batch.
			continue
		}
		written := &pathMap{}
		if table, ok := value.(map[string]any); ok && len(table) > 0 {
			leaves(table, path, written)
		} else {
			written.set(path, value)
		}
		for _, leaf := range written.entries {
			if !sets.has(leaf.path) {
				sets.set(leaf.path, leaf.value)
			}
			pinned.set(leaf.path, nil)
		}
	}
	made := &edit{sets: sets, unsets: unsets}
	for _, leaf := range pinned.entries {
		made.pinned = append(made.pinned, leaf.path)
	}
	return made
}

// intentDiff computes sets and unsets turning base into next, expanding newly introduced non-empty maps into leaf sets to preserve concurrent sibling writes on retry.
func intentDiff(base, next map[string]any, prefix Path) (*pathMap, []Path) {
	sets := &pathMap{}
	var unsets []Path
	for _, key := range sorted(next) {
		value := next[key]
		path := extend(prefix, key)
		old, inBase := base[key]
		oldTable, oldIsTable := old.(map[string]any)
		table, isTable := value.(map[string]any)
		switch {
		case isTable && len(table) > 0 && !oldIsTable:
			leaves(table, path, sets)
		case !inBase:
			sets.set(path, value)
		case oldIsTable && isTable:
			inner, removed := intentDiff(oldTable, table, path)
			sets.update(inner)
			unsets = append(unsets, removed...)
		case !jsonEqual(old, value):
			sets.set(path, value)
		}
	}
	for _, key := range sorted(base) {
		if _, ok := next[key]; !ok {
			unsets = append(unsets, extend(prefix, key))
		}
	}
	return sets, unsets
}

// prepare applies made onto the latest profile document, restores pinned paths, and checks locks under p.mu.
func (p *Profile) prepare(made *edit) (*pathMap, []Path, error) {
	base := cloneDoc(p.doc)
	next := cloneDoc(base)
	apply(next, made.sets, made.unsets)
	sets, unsets := diff(base, next, nil)
	for _, path := range made.pinned {
		value, _ := made.sets.get(path)
		if table, ok := value.(map[string]any); ok && len(table) == 0 {
			// Empty maps only ensure the map exists, which the diff above already handles when absent.
			continue
		}
		// Locked keys always resolve from the upper level and do not need profile-level pinning.
		if _, locked := covering(p.locks, path); sets.has(path) || locked {
			continue
		}
		if !slices.ContainsFunc(sets.entries, func(set pathValue) bool { return Covers(set.path, path) }) {
			sets.set(path, clone(value))
		}
	}
	if lock, refused := writeCheck(sets, unsets, p.locks); refused {
		return nil, nil, lockedError(lock)
	}
	return sets, unsets, nil
}

// send builds and submits a PATCH request, retrying once on a 409 version conflict after refreshing.
func (p *Profile) send(ctx context.Context, build func() (*pathMap, []Path, error)) error {
	ctx = p.backend.leased(ctx)
	token, err := p.backend.bearer(ctx, p.env)
	if err != nil {
		if _, ok := errors.AsType[*CredentialError](err); ok {
			return &WriteError{Message: "Failed to reach remote settings: " + err.Error(), Code: "config_plane_unreachable"}
		}
		return err
	}
	for attempt := 1; ; attempt++ {
		sets, unsets, err := p.ready(build)
		if err != nil || sets == nil {
			return err
		}
		resp, err := request(ctx, p.env, "PATCH", p.name, "", p.body(sets, unsets), token)
		if err != nil {
			p.mu.Unlock()
			_, credential := errors.AsType[*CredentialError](err)
			if _, transport := errors.AsType[*TransportError](err); credential || transport {
				return &WriteError{Message: "Failed to reach remote settings: " + err.Error(), Code: "config_plane_unreachable"}
			}
			return err
		}
		if resp.status == 200 && effectiveProblem(resp.body) == "" {
			p.install(resp.body, resp.etag)
			var inherited []Path
			for _, u := range unsets {
				if _, still := lookup(p.doc, u); still {
					inherited = append(inherited, u)
				}
			}
			p.mu.Unlock()
			for _, u := range inherited {
				log.Warn().Msg("Remote Config: " + Encode(u) + " is still set by a higher level, so unsetting it on the profile " +
					"leaves that value active. Write null at the profile level to override it.")
			}
			return nil
		}
		if resp.status == 409 && attempt == 1 {
			_, err := p.fetch(ctx, false, token, true)
			p.mu.Unlock()
			if err != nil {
				if _, failed := errors.AsType[*fetchFailure](err); failed {
					return &WriteError{Message: "Remote settings changed concurrently and refreshing failed: " + err.Error(), Code: "config_version_conflict"}
				}
				return err
			}
			continue
		}
		p.mu.Unlock()
		return writeError(resp)
	}
}

// ready prepares the patch and checks for literal secrets with p.mu unlocked, returning with p.mu held if no concurrent install occurred.
// Returns nil sets with p.mu unlocked for no-op or rejected changes.
func (p *Profile) ready(build func() (*pathMap, []Path, error)) (*pathMap, []Path, error) {
	for range maxPrepare {
		p.mu.Lock()
		seen := p.installed
		sets, unsets, err := build()
		p.mu.Unlock()
		if err != nil {
			return nil, nil, err
		}
		if sets == nil || len(sets.entries) == 0 && len(unsets) == 0 {
			return nil, nil, nil
		}
		if err := p.literal(sets); err != nil {
			return nil, nil, err
		}
		p.mu.Lock()
		if p.installed == seen {
			return sets, unsets, nil
		}
		p.mu.Unlock()
	}
	return nil, nil, &WriteError{Message: "Remote settings changed repeatedly while preparing the update, so it was not sent. Try again.",
		Code: "config_version_conflict"}
}

// literal rejects any write containing a literal secret instead of a ${VAR} reference.
func (p *Profile) literal(sets *pathMap) error {
	var secret func(path []string) bool
	if judged := p.judge.Load(); judged != nil {
		secret = *judged
	}
	for _, e := range sets.entries {
		if bad, ok := secretLiteral(e.path, e.value, secret); ok {
			return &WriteError{Message: Encode(bad) + " is a secret, and remote settings never store raw secrets. Put the value in the keys file and " +
				"set " + Encode(bad) + " to a ${VAR} reference.", Code: "config_secret_literal"}
		}
	}
	return nil
}

// body constructs the PATCH payload with expectedVersion, set, and unset under p.mu.
func (p *Profile) body(sets *pathMap, unsets []Path) map[string]any {
	setBody, unsetBody := encodeChanges(sets, unsets)
	body := map[string]any{"expectedVersion": p.version}
	if len(setBody) > 0 {
		body["set"] = setBody
	}
	if len(unsetBody) > 0 {
		body["unset"] = unsetBody
	}
	return body
}

// writeError translates a non-200 PATCH response into a LockedError or WriteError.
func writeError(resp response) error {
	if resp.status == 403 && resp.code() == "config_key_locked" {
		path, _ := resp.body["path"].(string)
		level, _ := resp.body["lockedBy"].(string)
		if level == "" {
			level = "upper"
		}
		return &LockedError{WriteError: &WriteError{Message: "Remote settings rejected the change: " + resp.message(), Code: "config_key_locked"}, Path: path,
			Level: level}
	}
	if valueRefusal(strconv.Itoa(resp.status) + " " + resp.code()) {
		detail := resp.message()
		var extras []string
		for _, name := range []string{"path", "reason"} {
			if v, ok := resp.body[name].(string); ok && v != "" && !strings.Contains(detail, v) {
				extras = append(extras, name+" "+v)
			}
		}
		if len(extras) > 0 {
			detail = detail + ", " + strings.Join(extras, ", ")
		}
		return &WriteError{Message: "Remote settings rejected the change: " + detail, Code: resp.code()}
	}
	return &WriteError{Message: fmt.Sprintf("Remote settings rejected the change with HTTP %d %s: %s", resp.status, resp.code(), resp.message()), Code: resp.code()}
}

// Destination returns a user-facing description of where profile writes are stored.
func (p *Profile) Destination() string {
	return "remote settings for profile " + p.name
}

// Describe returns a human-readable summary of the profile's remote endpoint, version, locks, and sync state.
func (p *Profile) Describe() string {
	instance := strings.TrimSpace(p.env(InstanceEnv))
	if instance == "" {
		instance = "an unset instance"
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	tail := ""
	if p.failure != "" {
		tail = " Last refresh failed: " + strings.TrimSuffix(p.failure, ".") + "."
	}
	return fmt.Sprintf("Remote settings at %s for %s: profile %s at version %d with %s, read %s ago.%s", shownURL(p.env), instance,
		p.name, p.version, strs.Count(len(p.locks), "lock"), strs.Span(time.Since(p.fetched).Truncate(time.Second)), tail)
}

// poll starts the background polling goroutine if not already running or closed.
func (b *Backend) poll() {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.polling || b.closed {
		return
	}
	b.polling = true
	go func() {
		for {
			wake := b.tick()
			timer := time.NewTimer(max(time.Second, time.Until(wake)))
			select {
			case <-b.stop:
				timer.Stop()
				return
			case <-timer.C:
			}
		}
	}()
}

// tick polls every due profile and returns the next wake time, recovering from panics with a pollFloor backoff.
func (b *Backend) tick() (wake time.Time) {
	defer func() {
		if r := recover(); r != nil {
			log.Warn().Str("error", fmt.Sprint(r)).Msg("Remote Config: the poll loop failed and starts again")
			wake = time.Now().Add(pollFloor)
		}
	}()
	now := time.Now()
	b.mu.Lock()
	all := make([]*Profile, 0, len(b.profiles))
	for _, p := range b.profiles {
		all = append(all, p)
	}
	b.mu.Unlock()
	wake = now.Add(max(pollEvery, pollFloor))
	for _, p := range all {
		p.mu.Lock()
		due := !p.next.After(now)
		p.mu.Unlock()
		if due {
			p.pollOnce()
		}
		p.mu.Lock()
		if p.next.Before(wake) {
			wake = p.next
		}
		p.mu.Unlock()
	}
	return wake
}

// pollOnce performs a single conditional GET for p, preserving loaded settings on failure.
func (p *Profile) pollOnce() {
	changed, err := p.fetch(context.Background(), true, "", false)
	if err != nil {
		p.mu.Lock()
		p.failure = err.Error()
		p.mu.Unlock()
		msg := fmt.Sprintf("Remote Config: poll for profile %s failed (%s), keeping the loaded config", strconv.Quote(p.name), err)
		if failed, ok := errors.AsType[*fetchFailure](err); ok && (failed.status == 401 || failed.status == 403) {
			log.Error().Msg(msg)
		} else {
			log.Warn().Msg(msg)
		}
	}
	p.mu.Lock()
	p.next = time.Now().Add(time.Duration(float64(max(pollEvery, pollFloor)) * (0.9 + 0.2*rand.Float64())))
	version := p.version
	p.mu.Unlock()
	if changed {
		log.Info().Msgf("Remote Config: profile %s updated (profile level v%d)", strconv.Quote(p.name), version)
	}
}

// Forget removes a cached profile so it will be fetched again on next access.
func (b *Backend) Forget(name string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	delete(b.profiles, name)
}

// Close stops background polling.
func (b *Backend) Close() {
	b.mu.Lock()
	defer b.mu.Unlock()
	if !b.closed {
		b.closed = true
		close(b.stop)
	}
}
