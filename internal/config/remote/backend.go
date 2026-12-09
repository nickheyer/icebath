// Package remote serves each profile's settings from a config plane instead of its config.yaml: fetched once as the profile is first read,
// failing closed when the plane can't be reached, polled while icebath runs, and written back against the version read, every key of one
// write in one change, with the keys a level above the profile locks refused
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

	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// How often a profile is polled, never more often than the floor
const (
	pollEvery = 5 * time.Minute
	pollFloor = 30 * time.Second
	// Longest wait between the tries of a first fetch
	retryCap = 20 * time.Second
)

// Waits before the second and third try of a first fetch that failed for a reason worth retrying
var bootRetries = []time.Duration{10 * time.Second, 20 * time.Second}

// Most times a write is made ready within one try, when settings another write brought were taken while it was checked
const maxPrepare = 3

// Name the plane takes for a profile
var profileName = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,63}$`)

// Codes of the plane that refuse a value, kept as the refusal's code
var valueRefusals = map[string]bool{
	"400 config_secret_literal": true, "400 config_value_invalid": true, "400 config_path_invalid": true, "400 config_path_reserved": true,
	"413 config_level_too_large": true, "413 config_body_too_large": true,
}

// The plane can't serve a profile's settings, which icebath does not start without
type UnavailableError struct{ Message string }

func (e *UnavailableError) Error() string { return e.Message }

// Write the plane refused or that could not be sent, nothing changed
type WriteError struct {
	Message string
	Code    string
}

func (e *WriteError) Error() string { return e.Message }

// Write touching a key a level above the profile locks
type LockedError struct {
	*WriteError
	Path  string
	Level string
}

func (e *LockedError) Unwrap() error { return e.WriteError }

func lockedError(lock Lock) *LockedError {
	path := Encode(lock.Path)
	return &LockedError{WriteError: &WriteError{Message: fmt.Sprintf("%s can't be changed here. The %s level of the remote settings locks it.", path, lock.Level),
		Code: "config_key_locked"}, Path: path, Level: lock.Level}
}

// One fetch that failed, whether another try may help and how long the plane asked to wait
type fetchFailure struct {
	detail     string
	retryable  bool
	retryAfter time.Duration
	asked      bool
	status     int
}

func (e *fetchFailure) Error() string { return e.detail }

// Remote Config of every profile this process reads
type Backend struct {
	mu       sync.Mutex
	profiles map[string]*Profile
	fetching map[string]*sync.Mutex
	grants   map[string]grant
	polling  bool
	stop     chan struct{}
	closed   bool
	// Called with the name of a profile each time it takes new settings, before any reader sees them. nil for none
	installed atomic.Pointer[func(profile string)]
	// Progress lease of the startup watchdog, which every call to the plane that holds up a caller takes. nil for none
	leasing atomic.Pointer[func(expected time.Duration, phase string)]
}

// Has the function called with the name of a profile each time the profile takes new settings, before any reader sees them. It runs while
// the profile is locked, so it returns at once and reads nothing of the profile
func (b *Backend) OnInstall(installed func(profile string)) {
	b.installed.Store(&installed)
}

// Phase of the startup watchdog's progress lease that a call to the plane takes
const leasePhase = "remote_settings"

type leaseKey struct{}

// Has every call to the plane that holds up a caller, a first fetch, a refresh or a write, take the progress lease of the startup watchdog
// for as long as it may wait, and each wait between the tries of a first fetch too. A poll holds up no caller, so it takes none
func (b *Backend) Leasing(lease func(expected time.Duration, phase string)) {
	b.leasing.Store(&lease)
}

// The context with the progress lease Leasing handed over, which every request sent under it takes
func (b *Backend) leased(ctx context.Context) context.Context {
	if b == nil {
		return ctx
	}
	if held := b.leasing.Load(); held != nil && *held != nil {
		return context.WithValue(ctx, leaseKey{}, *held)
	}
	return ctx
}

// Takes the progress lease the context carries for as long as the wait may take, nothing when it carries none
func lease(ctx context.Context, expected time.Duration) {
	if take, ok := ctx.Value(leaseKey{}).(func(expected time.Duration, phase string)); ok {
		take(expected, leasePhase)
	}
}

// Whether the settings of the profile were fetched in this process, so reading them asks the plane nothing
func (b *Backend) Held(name string) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.profiles[name] != nil
}

func New() *Backend {
	return &Backend{profiles: map[string]*Profile{}, fetching: map[string]*sync.Mutex{}, grants: map[string]grant{}, stop: make(chan struct{})}
}

// What the plane holds for one profile: its settings as every level resolves them, and the keys an upper level locks
type Profile struct {
	backend *Backend
	name    string
	env     Env
	// Test of which parts of the settings hold a secret, as Judge handed it. nil until it hands one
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

// Settings of the profile, fetched the first time it is asked for: tried again twice for a failure worth it, an UnavailableError when they
// can't be had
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
	if !profileName.MatchString(name) {
		return nil, &UnavailableError{Message: fmt.Sprintf("%q can't be the name of a profile that keeps its settings on a server. Use lower case letters, digits, "+
			"dashes and underscores.", name)}
	}
	if strings.TrimSpace(env(InstanceEnv)) == "" {
		return nil, &UnavailableError{Message: InstanceEnv + " is not set, so the server that keeps your remote settings can't tell which icebath this is. " +
			"icebath does not start without its remote settings."}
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
			// Told again now that Held says so, before anything reads the profile, as what learned of the first telling read none of it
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
		return nil, &UnavailableError{Message: fmt.Sprintf("Remote settings for the profile %s could not be loaded from %s: %s. icebath does not "+
			"start without them while ICEBATH_CONFIG_BACKEND is remote.", strconv.Quote(name), shownURL(env), failed)}
	}
}

// Bearer of a fetch, a credential failure counted as a fetch that failed
func (b *Backend) fetchBearer(ctx context.Context, env Env) (string, error) {
	token, err := b.bearer(ctx, env)
	if credential, ok := errors.AsType[*CredentialError](err); ok {
		return "", &fetchFailure{detail: err.Error(), retryable: credential.Retryable}
	}
	return token, err
}

// GET of the profile's route, only when changed for a conditional one: whether the settings changed. held when the caller holds p.mu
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
			return false, &fetchFailure{detail: "the plane returned a malformed response: " + problem, retryable: true}
		}
		unlock := lock()
		defer unlock()
		if p.installed != started {
			log.Debug().Msgf("Remote Config: dropped a fetch for profile %s that a write overtook", strconv.Quote(p.name))
			return false, nil
		}
		p.install(resp.body, resp.etag)
		return true, nil
	}
	return false, &fetchFailure{detail: fmt.Sprintf("HTTP %d %s: %s", resp.status, resp.code(), resp.message()),
		retryable: resp.status >= 500 || resp.status == 429, retryAfter: resp.retryAfter, asked: resp.hasRetryAfter, status: resp.status}
}

// Version an answer carries: a whole number, false for anything else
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

// What makes an answer unusable, empty when it holds a config mapping, a whole number profileVersion and a list of locks
func effectiveProblem(body map[string]any) string {
	if _, ok := body["config"].(map[string]any); !ok {
		return fmt.Sprintf("its config is %s, not a set of named values", kind(body["config"]))
	}
	if _, ok := versionOf(body["profileVersion"]); !ok {
		return fmt.Sprintf("its profileVersion is %s, not a whole number", kind(body["profileVersion"]))
	}
	if _, ok := body["locks"].([]any); !ok {
		return fmt.Sprintf("its locks are %s, not a list", kind(body["locks"]))
	}
	return ""
}

func kind(v any) string {
	switch v.(type) {
	case nil:
		return "nothing"
	case map[string]any:
		return "a set of named values"
	case []any:
		return "a list"
	case string:
		return "text"
	case bool:
		return "true or false"
	case int, float64:
		return "a number"
	}
	return "something else"
}

// Takes an answer as the profile's settings, under p.mu, its malformed locks told and left out
func (p *Profile) install(body map[string]any, etag string) {
	// Told before anything of the answer is read or written to the log, so a record that holds a value of it waits for the logs to learn it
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

// Lock one entry of the plane's list names, false without a text path or a level. A null level reads as the upper level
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

// How many answers the profile took as its settings so far, which grows each time a fetch brings settings that changed
func (p *Profile) Installed() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.installed
}

// Settings of the profile as the plane resolves them, a copy
func (p *Profile) Doc() map[string]any {
	p.mu.Lock()
	defer p.mu.Unlock()
	return cloneDoc(p.doc)
}

// Keys the levels above the profile lock, a copy
func (p *Profile) Locks() []Lock {
	p.mu.Lock()
	defer p.mu.Unlock()
	return slices.Clone(p.locks)
}

// Fetches the settings again when they changed, an error leaving them as they were
func (p *Profile) Refresh(ctx context.Context) error {
	_, err := p.fetch(p.backend.leased(ctx), true, "", false)
	if err != nil {
		p.mu.Lock()
		p.failure = err.Error()
		p.mu.Unlock()
	}
	return err
}

// One change of a profile's level by key: the value under the dotted key, null for a nil Value, or with Unset the key taken out. A null
// hides what a level above gives the key, unless that is a table, which the levels merge name by name; a key taken out leaves what a level
// above gives it in effect. The key is spelled as the plane writes keys, a dot inside a part written \., and is split on every dot when it
// does not parse that way
type Change struct {
	Key   string
	Value any
	Unset bool
}

// One change of a write with its key in parts and its value as the plane keeps it
type step struct {
	path  Path
	value any
	unset bool
}

// What a write changes, fixed against the settings as read when it is first made ready and made again on settings another write brought:
// the values it sets by key, the keys it takes out, and the keys its sets name, which are sent even when a level above already gives the
// value
type edit struct {
	sets   *pathMap
	unsets []Path
	pinned []Path
}

// Saves every change at the profile's level as one change against the version read, made in the order given: refused whole, with nothing
// written, for a lock, a secret sent as itself or a value the plane refuses, and read again and sent once more when another write came
// first. A table set under a key replaces what the settings hold there, as it does in a config.yaml. What the changes do is fixed against
// the settings first read, so a second try keeps what another write put beside the keys they name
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

// Saves the value under the dotted key at the profile's level, nil taking the key out, as Apply saves one change
func (p *Profile) Set(ctx context.Context, key string, value any) error {
	return p.Apply(ctx, []Change{{Key: key, Value: value, Unset: value == nil}})
}

// Moves what the profile's level holds under the dotted key from to the dotted key to, in one change against the version read that sets
// the new key and unsets the old one, so no reader ever finds it under both or under neither. Made from the settings as read on each try,
// so a second try moves what the other write left there. Nothing for a key the settings hold nothing under
func (p *Profile) Move(ctx context.Context, from, to string) error {
	source, target := FromDotted(from), FromDotted(to)
	return p.send(ctx, func() (*pathMap, []Path, error) {
		value, held := lookup(p.doc, source)
		if !held {
			return nil, nil, nil
		}
		if _, taken := lookup(p.doc, target); taken {
			return nil, nil, &WriteError{Message: "The remote settings hold " + Encode(target) + " already, so " + Encode(source) +
				" was not renamed.", Code: "config_key_taken"}
		}
		return p.prepare(p.intent([]step{{path: source, unset: true}, {path: target, value: clone(value)}}))
	})
}

// Hands the profile the test of which parts of its settings hold a secret, which a write sends only as a ${NAME} reference to a variable
// and never as itself: the registry's declarations, and the name of a part nothing declares. The test is handed the parts of the key of a
// part, an item of a list under the key of its list, and is called while nothing of the profile is held, so it may read the settings. nil
// judges every part by its name, as credential.Secret does
func (p *Profile) Judge(secret func(path []string) bool) {
	p.judge.Store(&secret)
}

// What the steps change in the settings as read, each made in order. Under p.mu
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
	// A key a set names is kept at the profile's level even when a level above already gives it the same value, so a change up there
	// leaves it as written
	pinned := &pathMap{}
	for _, path := range named {
		value, found := lookup(next, path)
		if !found {
			// A later step of the write took it out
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

// Sets and unsets that turn base into next as a change made again on settings read again: a table next holds where base holds none is set
// by its leaves, so what another write put beside them stays, and only an empty table is set whole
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

// Sets and unsets that make the change on the settings as read: what it changes, and each key its sets name that a level above already
// gives the same value. Refused for a lock that covers one of them. Under p.mu
func (p *Profile) prepare(made *edit) (*pathMap, []Path, error) {
	base := cloneDoc(p.doc)
	next := cloneDoc(base)
	apply(next, made.sets, made.unsets)
	sets, unsets := diff(base, next, nil)
	for _, path := range made.pinned {
		value, _ := made.sets.get(path)
		if table, ok := value.(map[string]any); ok && len(table) == 0 {
			// An empty table only makes sure a table is there, which the change above sends when none is
			continue
		}
		// A key a lock covers keeps what the level above gives it, so it holds nothing to keep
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

// Sends a change made ready against the settings as read, made ready again from settings another write brought: within the try when they
// came while it was checked, and in a second try when the plane answers that another write came first. A change that comes to nothing
// sends nothing
func (p *Profile) send(ctx context.Context, build func() (*pathMap, []Path, error)) error {
	ctx = p.backend.leased(ctx)
	token, err := p.backend.bearer(ctx, p.env)
	if err != nil {
		if _, ok := errors.AsType[*CredentialError](err); ok {
			return &WriteError{Message: "The change did not reach the remote settings: " + err.Error(), Code: "config_plane_unreachable"}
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
				return &WriteError{Message: "The change did not reach the remote settings: " + err.Error(), Code: "config_plane_unreachable"}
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
				log.Warn().Msg("Remote Config: " + Encode(u) + " is still set by a level above the profile, so taking it out of the profile " +
					"leaves that value in effect. A null written to it at the profile's level hides that value")
			}
			return nil
		}
		if resp.status == 409 && attempt == 1 {
			_, err := p.fetch(ctx, false, token, true)
			p.mu.Unlock()
			if err != nil {
				if _, failed := errors.AsType[*fetchFailure](err); failed {
					return &WriteError{Message: "Someone else changed the remote settings at the same time, and reading them again failed: " + err.Error(), Code: "config_version_conflict"}
				}
				return err
			}
			continue
		}
		p.mu.Unlock()
		return writeError(resp)
	}
}

// Sets and unsets of a change made ready against the settings as read and checked for a secret sent as itself, returned with p.mu held so
// they go out against the version they were made on. The check runs while nothing of the profile is held, as the test Judge handed may read
// the settings, and a change is made ready again when settings another write brought were taken meanwhile. Nil sets, with p.mu let go, for
// a change that comes to nothing or is refused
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
	return nil, nil, &WriteError{Message: "The remote settings kept changing while the change was made ready, so it was not sent. Try again.",
		Code: "config_version_conflict"}
}

// Refusal of a change that sends a secret as itself rather than as a reference to a variable, nil when it sends none
func (p *Profile) literal(sets *pathMap) error {
	var secret func(path []string) bool
	if judged := p.judge.Load(); judged != nil {
		secret = *judged
	}
	for _, e := range sets.entries {
		if bad, ok := secretLiteral(e.path, e.value, secret); ok {
			return &WriteError{Message: Encode(bad) + " holds a secret, and the remote settings never keep the secret itself. Put the value in the keys file and " +
				"set " + Encode(bad) + " to a ${VAR} reference to it.", Code: "config_secret_literal"}
		}
	}
	return nil
}

// Body of the change of the sets and unsets against the version read. Under p.mu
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

// Refusal of a write as the plane answered it, a lock or a value keeping the plane's code
func writeError(resp response) error {
	if resp.status == 403 && resp.code() == "config_key_locked" {
		path, _ := resp.body["path"].(string)
		level, _ := resp.body["lockedBy"].(string)
		if level == "" {
			level = "upper"
		}
		return &LockedError{WriteError: &WriteError{Message: "The remote settings refused the change: " + resp.message(), Code: "config_key_locked"}, Path: path,
			Level: level}
	}
	if valueRefusals[strconv.Itoa(resp.status)+" "+resp.code()] {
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
		return &WriteError{Message: "The remote settings refused the change: " + detail, Code: resp.code()}
	}
	return &WriteError{Message: fmt.Sprintf("The remote settings refused the change with HTTP %d %s: %s", resp.status, resp.code(), resp.message()), Code: resp.code()}
}

// Where the profile's writes go, as a user reads it
func (p *Profile) Destination() string {
	return "remote settings for the profile " + p.name
}

// The plane, this agent and how the profile stands with it
func (p *Profile) Describe() string {
	instance := strings.TrimSpace(p.env(InstanceEnv))
	if instance == "" {
		instance = "an instance that is not set"
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	tail := ""
	if p.failure != "" {
		tail = " The last check for changes failed: " + strings.TrimSuffix(p.failure, ".") + "."
	}
	return fmt.Sprintf("Remote settings at %s for %s: the profile %s at version %d with %s, read %s ago.%s", shownURL(p.env), instance,
		p.name, p.version, strs.Count(len(p.locks), "lock"), strs.Span(time.Since(p.fetched).Truncate(time.Second)), tail)
}

// Starts the goroutine that polls every profile, unless one runs or the backend is closed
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

// Polls every profile that is due and says when the next one is, a panic trying again after the floor
func (b *Backend) tick() (wake time.Time) {
	defer func() {
		if r := recover(); r != nil {
			log.Warn().Str("error", fmt.Sprint(r)).Msg("Remote Config: poll loop error; retrying")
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

// One conditional GET that never fails, an error keeping the settings loaded until the next one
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
		log.Info().Msgf("Remote Config: profile %s changed (profile level v%d)", strconv.Quote(p.name), version)
	}
}

// Forgets a profile, its settings fetched again the next time they are asked for
func (b *Backend) Forget(name string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	delete(b.profiles, name)
}

// Stops polling
func (b *Backend) Close() {
	b.mu.Lock()
	defer b.mu.Unlock()
	if !b.closed {
		b.closed = true
		close(b.stop)
	}
}
