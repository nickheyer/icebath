package access

import (
	"cmp"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/config"
	accessconfig "github.com/lotekrelay/icebath/v2/internal/gateway/access/config"
	gatewayconfig "github.com/lotekrelay/icebath/v2/internal/gateway/config"
	"github.com/lotekrelay/icebath/v2/internal/profile"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Pairing code character set (excluding visually ambiguous glyphs) and length.
const (
	alphabet   = "ABCDEFGHJKLMNPQRSTUVWXYZ23456789"
	codeLength = 8
)

// Decline cooldown duration and in-memory deduplication cache limit for stranger notices.
const (
	declineEvery = 24 * time.Hour
	toldKept     = 2048
)

// busy is sent to strangers when pending pairing capacity is full or locked out.
const busy = "Too many pairing requests right now. Try again in a few minutes."

// limits holds resolved pairing rate and expiration thresholds for a profile.
type limits struct {
	lifetime, interval, lockout time.Duration
	pending, failures           int
}

// limits resolves pairing thresholds from config, applying defaults when unset or non-positive.
func (a *Access) limits(cfg *config.Config) limits {
	positive := func(key string, fallback int) int {
		if n := cfg.GetInt(key); n > 0 {
			return n
		}
		return fallback
	}
	span := func(key string, fallback time.Duration) time.Duration {
		if length := cfg.GetDuration(key); length > 0 {
			return max(length, time.Minute)
		}
		return fallback
	}
	return limits{lifetime: span(accessconfig.CodeLifetime, accessconfig.DefaultLifetime),
		interval: span(accessconfig.CodeInterval, accessconfig.DefaultInterval), lockout: span(accessconfig.Lockout, accessconfig.DefaultLockout),
		pending:  positive(accessconfig.MaxPending, accessconfig.DefaultPending),
		failures: positive(accessconfig.MaxFailures, accessconfig.DefaultFailures)}
}

// newCode generates a random pairing code from alphabet (32 chars divides 256 evenly without modulo bias).
func newCode() string {
	raw := make([]byte, codeLength)
	_, _ = rand.Read(raw)
	for i, b := range raw {
		raw[i] = alphabet[int(b)%len(alphabet)]
	}
	return string(raw)
}

// hashed returns the salted SHA-256 hex digest stored in place of a raw pairing code.
func hashed(code string, salt []byte) string {
	sum := sha256.Sum256(append(slices.Clone(salt), code...))
	return hex.EncodeToString(sum[:])
}

// typed normalizes user-entered pairing codes by stripping whitespace and hyphens and uppercasing.
func typed(code string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsSpace(r) || r == '-' {
			return -1
		}
		return unicode.ToUpper(r)
	}, code)
}

// requestID reports whether text matches a 16-character hex pending request ID.
func requestID(text string) bool {
	if len(text) != 16 {
		return false
	}
	_, err := hex.DecodeString(text)
	return err == nil
}

// Coded reports whether text parses as a valid pairing code or pending request ID.
func Coded(text string) bool {
	if requestID(strings.ToLower(strings.TrimSpace(text))) {
		return true
	}
	code := typed(text)
	return len(code) == codeLength && strings.Trim(code, alphabet) == ""
}

// proves reports whether code matches the salted hash stored for this request.
func (r *Asking) proves(code string) bool {
	salt, err := hex.DecodeString(r.Salt)
	if err != nil || r.Hash == "" {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(hashed(code, salt)), []byte(r.Hash)) == 1
}

// marks returns per-app tracking keys for each normalized form of a sender identity.
func marks(app string, who names) []string {
	forms := who.sorted()
	for i, form := range forms {
		forms[i] = app + ":" + form
	}
	return forms
}

// stranger handles an unapproved direct-message sender by issuing a pairing code, declining, or ignoring and notifying.
func (a *Access) stranger(ctx context.Context, p policy, request Request, who names) Decision {
	if !p.cfg.Exists(p.cfg.Profile()) {
		return Decision{Verdict: Ignore, Why: "profile missing"}
	}
	switch p.strangers() {
	case accessconfig.Pair:
		return a.pair(ctx, p, request, who)
	case accessconfig.Decline:
		return a.decline(ctx, p, request, who)
	}
	// Nothing goes to the sender, so the owner, who can fix a mistyped allowlist, learns who was dropped and how to let them in.
	hint := fmt.Sprintf("%s messaged you on %s and received no reply because they are not approved. To let them in, run /pairing add %s %s, "+
		"or set /settings %s to %s so unknown users get a pairing code.", called(request.Name, request.User), a.Title(p.cfg, p.app), p.app,
		strings.TrimSpace(request.User), accessconfig.Of(gatewayconfig.Platform(p.app), accessconfig.AppStrangers), accessconfig.Pair)
	log.Warn().Str("profile", p.cfg.Profile()).Str("app", p.app).Str("user", request.User).Msg(hint)
	a.notice(ctx, p.cfg, p.app, request.Chat, who, hint)
	return Decision{Verdict: Ignore, Why: "sender is not approved"}
}

// pair issues or replaces a pending pairing code for an unapproved sender, throttling repeat prompts and capacity lockouts.
func (a *Access) pair(ctx context.Context, p policy, request Request, who names) Decision {
	bounds, now := a.limits(p.cfg), a.now()
	var code string
	var quiet, full bool
	err := a.store(p.cfg).change(ctx, func(_ *people, w *waiting) error {
		w.prune(now, bounds.lifetime, bounds.interval, declineEvery)
		keys := marks(p.app, who)
		if slices.ContainsFunc(keys, func(key string) bool { _, asked := w.Asked[key]; return asked }) {
			quiet = true
			return nil
		}
		for _, key := range keys {
			w.Asked[key] = now
		}
		requests := w.Requests[p.app]
		if requests == nil {
			requests = map[string]*Asking{}
			w.Requests[p.app] = requests
		}
		others := 0
		for _, earlier := range requests {
			if !who.is(earlier.User) {
				others++
			}
		}
		if now.Before(w.Locked) || others >= bounds.pending {
			full = true
			return nil
		}
		for id, earlier := range requests {
			if who.is(earlier.User) {
				delete(requests, id)
			}
		}
		salt := make([]byte, 16)
		_, _ = rand.Read(salt)
		code = newCode()
		requests[strs.Random(8)] = &Asking{Hash: hashed(code, salt), Salt: hex.EncodeToString(salt), User: strings.TrimSpace(request.User),
			Name: tidy(request.Name), Aliases: strs.Unique(request.Aliases), Chat: request.Chat, At: now}
		return nil
	})
	switch {
	case err != nil:
		log.Warn().Str("profile", p.cfg.Profile()).Str("app", p.app).Err(err).
			Msg("Failed to persist pairing code; ignoring sender")
		return Decision{Verdict: Ignore, Why: "pairing code save failed"}
	case quiet:
		return Decision{Verdict: Ignore, Why: "pairing code already sent recently"}
	case full:
		return Decision{Verdict: Refuse, Reply: busy, Why: "pairing queue full or locked"}
	}
	a.say(p.cfg, fmt.Sprintf("%s messaged you on %s and is awaiting approval. Approve or deny them in /pairing.",
		called(request.Name, request.User), a.Title(p.cfg, p.app)))
	return Decision{Verdict: Pair, Reply: invitation(code, p.cfg.Profile(), bounds.lifetime), Why: "issued pairing code"}
}

// invitation formats the pairing message sent to an unapproved user, omitting the profile prefix for the default profile.
func invitation(code, owner string, lifetime time.Duration) string {
	if owner == profile.Default {
		owner = ""
	}
	return "Hi! I do not recognize you yet, so I cannot reply until my owner approves you.\n\n" +
		"Your pairing code is " + code + ". It is valid for " + strs.About(lifetime) + ".\n\n" +
		"If you own this bot, open icebath and run /pairing " + profile.Join(owner, code) + " to approve it. Otherwise, send them " +
		"that command, then message me again."
}

// decline sends the configured decline reply at most once per day for an unapproved sender.
func (a *Access) decline(ctx context.Context, p policy, request Request, who names) Decision {
	bounds, now := a.limits(p.cfg), a.now()
	fresh := false
	err := a.store(p.cfg).change(ctx, func(_ *people, w *waiting) error {
		w.prune(now, bounds.lifetime, bounds.interval, declineEvery)
		keys := marks(p.app, who)
		if slices.ContainsFunc(keys, func(key string) bool { _, declined := w.Declined[key]; return declined }) {
			return nil
		}
		for _, key := range keys {
			w.Declined[key] = now
		}
		fresh = true
		return nil
	})
	switch {
	case err != nil:
		log.Warn().Str("profile", p.cfg.Profile()).Str("app", p.app).Err(err).
			Msg("Failed to persist decline state; ignoring sender")
		return Decision{Verdict: Ignore, Why: "decline save failed"}
	case !fresh:
		return Decision{Verdict: Ignore, Why: "sender already declined within 24h"}
	}
	a.notice(ctx, p.cfg, p.app, request.Chat, who, fmt.Sprintf("%s messaged you on %s and was declined because they are not approved. "+
		"Approve them in /pairing.", called(request.Name, request.User), a.Title(p.cfg, p.app)))
	// A decline message cleared to nothing still sends the default, since the decline is already recorded and would otherwise be silent.
	return Decision{Verdict: Refuse, Reply: cmp.Or(strings.TrimSpace(p.cfg.GetString(accessconfig.DeclineMessage)), accessconfig.DefaultDecline),
		Why: "declined unapproved sender"}
}

// nameLimit bounds a sender display name shown to the owner: the name comes from the stranger, so it never grows a notice without end.
const nameLimit = 64

// tidy normalizes a sender display name onto a single line of at most nameLimit characters, stripping characters that could render
// as mentions, links, or markup.
func tidy(name string) string {
	name = strings.Map(func(r rune) rune {
		switch {
		case unicode.IsSpace(r):
			return ' '
		case unicode.IsControl(r), unicode.Is(unicode.Cf, r), strings.ContainsRune("@<>[]()`*_~#", r):
			return -1
		}
		return r
	}, name)
	name = strings.Join(strings.Fields(name), " ")
	if runes := []rune(name); len(runes) > nameLimit {
		name = strings.TrimSpace(string(runes[:nameLimit]))
	}
	return name
}

// called formats a sender's display name and ID for user notifications.
func called(name, user string) string {
	name, user = tidy(name), strings.TrimSpace(user)
	switch {
	case name == "" && user == "":
		return "An unknown user"
	case name == "":
		return "User " + user
	case user == "" || strings.EqualFold(name, user):
		return name
	}
	return name + " (" + user + ")"
}

// say forwards an in-app notification for the profile unless pairing notifications are disabled.
func (a *Access) say(cfg *config.Config, text string) {
	a.mu.Lock()
	tell := a.tell
	a.mu.Unlock()
	if tell == nil {
		return
	}
	if held := cfg.Get(accessconfig.Notify); held != nil && !on(held) {
		return
	}
	tell(cfg.Profile(), text)
}

// notice alerts the user once per unknown sender per process in icebath and optionally in the app's home channel
// (unless the sender wrote in that home channel). The senders told are kept most recent last, so a sender who keeps writing stays
// known while a bot rotating its IDs evicts only the senders heard from least recently.
func (a *Access) notice(ctx context.Context, cfg *config.Config, app, chat string, who names, text string) {
	key := cfg.Profile() + "\x00" + app + "\x00" + strings.Join(who.sorted(), "\x00")
	a.mu.Lock()
	at := slices.Index(a.told, key)
	seen := at >= 0
	if seen {
		a.told = append(slices.Delete(a.told, at, at+1), key)
	} else if a.told = append(a.told, key); len(a.told) > toldKept {
		a.told = slices.Delete(a.told, 0, len(a.told)-toldKept)
	}
	post := a.post
	a.mu.Unlock()
	if seen {
		return
	}
	a.say(cfg, text)
	if held := cfg.Get(accessconfig.Notify); post == nil || held != nil && !on(held) {
		return
	}
	home := strings.TrimSpace(cfg.GetString(gatewayconfig.Home(app)))
	if home == "" || home == chat || strings.HasPrefix(home, chat+":") {
		return
	}
	if err := post(ctx, cfg, app, home, text); err != nil {
		log.Debug().Str("profile", cfg.Profile()).Str("app", app).Err(err).Msg("Failed to post stranger notice in app home channel")
	}
}

// usable verifies the active profile exists before mutating its access store.
func usable(cfg *config.Config) error {
	if !cfg.Exists(cfg.Profile()) {
		return fmt.Errorf("Profile %q not found. See /profiles.", cfg.Profile())
	}
	return nil
}

// Pending returns active unexpired pairing requests for the profile, sorted by platform, creation time, and ID.
func (a *Access) Pending(cfg *config.Config) ([]Asking, error) {
	held, err := load[waiting](a.store(cfg), waitingFile)
	if err != nil {
		return nil, err
	}
	bounds, now := a.limits(cfg), a.now()
	var out []Asking
	for app, requests := range held.Requests {
		for id, asking := range requests {
			if asking == nil || now.Sub(asking.At) > bounds.lifetime {
				continue
			}
			listed := *asking
			listed.ID, listed.Platform = id, app
			out = append(out, listed)
		}
	}
	slices.SortFunc(out, func(x, y Asking) int {
		if c := strings.Compare(x.Platform, y.Platform); c != 0 {
			return c
		}
		if c := x.At.Compare(y.At); c != 0 {
			return c
		}
		return strings.Compare(x.ID, y.ID)
	})
	return out, nil
}

// Lifetime returns how long pairing codes remain valid for the profile.
func (a *Access) Lifetime(cfg *config.Config) time.Duration {
	return a.limits(cfg).lifetime
}

// Expires returns the expiration timestamp for asking.
func (a *Access) Expires(cfg *config.Config, asking Asking) time.Time {
	return asking.At.Add(a.Lifetime(cfg))
}

// Until returns the remaining lifetime for asking.
func (a *Access) Until(cfg *config.Config, asking Asking) time.Duration {
	return a.Expires(cfg, asking).Sub(a.now())
}

// People returns approved and blocked users for the profile, sorted by platform and name.
func (a *Access) People(cfg *config.Config) (approved, blocked []Person, err error) {
	held, err := a.store(cfg).people()
	if err != nil {
		return nil, nil, err
	}
	return flat(held.Approved), flat(held.Blocked), nil
}

// Listed returns raw config allowlist entries for platform (preserving ${ENV} placeholders, excluding "*").
func (a *Access) Listed(cfg *config.Config, platform string) []string {
	view := cfg.View(gatewayconfig.Platform(normal(platform)))
	return distinct(entries(view.Written(accessconfig.AllowFrom)), entries(view.Written(accessconfig.GroupAllowFrom)))
}

// Shared returns raw global allowlist entries across all apps (preserving ${ENV} placeholders, excluding "*").
func (a *Access) Shared(cfg *config.Config) []string {
	return distinct(entries(cfg.Written(accessconfig.AllowedUsers)))
}

// distinct deduplicates entries across lists while omitting wildcard "*".
func distinct(lists ...[]string) []string {
	out := []string{}
	for _, list := range lists {
		for _, entry := range list {
			if entry != "*" && !slices.Contains(out, entry) {
				out = append(out, entry)
			}
		}
	}
	return out
}

// flat flattens per-platform Person slices and sorts by platform, display name, and user ID.
func flat(lists map[string][]Person) []Person {
	var out []Person
	for app, list := range lists {
		for _, person := range list {
			person.Platform = app
			out = append(out, person)
		}
	}
	slices.SortFunc(out, func(x, y Person) int {
		if c := strings.Compare(x.Platform, y.Platform); c != 0 {
			return c
		}
		if c := strings.Compare(strings.ToLower(strs.Filled(x.Name, x.User)), strings.ToLower(strs.Filled(y.Name, y.User))); c != 0 {
			return c
		}
		return strings.Compare(x.User, y.User)
	})
	return out
}

// approve adds person to the app's approved list (replacing any prior matching entry) and removes any block.
func (p *people) approve(person Person) {
	who := known(person.User)
	keep := func(other Person) bool { return who.is(other.User) }
	p.Approved[person.Platform] = append(slices.DeleteFunc(p.Approved[person.Platform], keep), person)
	p.Blocked[person.Platform] = slices.DeleteFunc(p.Blocked[person.Platform], keep)
}

// Approve approves the pending pairing request by ID on platform and notifies the user if connected.
func (a *Access) Approve(ctx context.Context, cfg *config.Config, platform, id string) (Person, error) {
	if err := usable(cfg); err != nil {
		return Person{}, err
	}
	app, id := normal(platform), strings.ToLower(strings.TrimSpace(id))
	bounds, now := a.limits(cfg), a.now()
	var person Person
	err := a.store(cfg).change(ctx, func(p *people, w *waiting) error {
		w.prune(now, bounds.lifetime, bounds.interval, declineEvery)
		asking := w.Requests[app][id]
		if asking == nil {
			return fmt.Errorf("No pending pairing request %s on %s; it may have expired. Check /pairing for active requests.", id,
				a.Title(cfg, app))
		}
		person = Person{Platform: app, User: asking.User, Name: asking.Name, Aliases: asking.Aliases, At: now}
		delete(w.Requests[app], id)
		w.Failures = 0
		w.welcome(app, asking.Chat, now)
		p.approve(person)
		return nil
	})
	if err != nil {
		return Person{}, err
	}
	a.Greet(ctx, cfg)
	return person, nil
}

// Redeem approves a pending pairing request matching the given pairing code or request ID across any app.
// Repeated invalid codes trigger a temporary code-entry lockout.
func (a *Access) Redeem(ctx context.Context, cfg *config.Config, code string) (Person, error) {
	if err := usable(cfg); err != nil {
		return Person{}, err
	}
	if id := strings.ToLower(strings.TrimSpace(code)); requestID(id) {
		pending, err := a.Pending(cfg)
		if err != nil {
			return Person{}, err
		}
		for _, asking := range pending {
			if asking.ID == id {
				return a.Approve(ctx, cfg, asking.Platform, id)
			}
		}
		return Person{}, fmt.Errorf("No pending pairing request %s; it may have expired. Check /pairing for active requests.", id)
	}
	code = typed(code)
	if code == "" {
		return Person{}, errors.New("Enter the pairing code the user received, such as ABCD2345.")
	}
	bounds, now := a.limits(cfg), a.now()
	var person Person
	var refusal error
	err := a.store(cfg).change(ctx, func(p *people, w *waiting) error {
		w.prune(now, bounds.lifetime, bounds.interval, declineEvery)
		if now.Before(w.Locked) {
			refusal = fmt.Errorf("Code entry is locked for %s after too many invalid attempts. Approve requests from the /pairing "+
				"list instead.", strs.About(w.Locked.Sub(now)))
			return nil
		}
		for _, app := range slices.Sorted(maps.Keys(w.Requests)) {
			for id, asking := range w.Requests[app] {
				if !asking.proves(code) {
					continue
				}
				person = Person{Platform: app, User: asking.User, Name: asking.Name, Aliases: asking.Aliases, At: now}
				delete(w.Requests[app], id)
				w.Failures = 0
				w.welcome(app, asking.Chat, now)
				p.approve(person)
				return nil
			}
		}
		refusal = errors.New("No pairing request matches that code. It may have expired; ask them to message again for a new code.")
		if w.Failures++; w.Failures >= bounds.failures {
			w.Failures, w.Locked = 0, now.Add(bounds.lockout)
			refusal = fmt.Errorf("Too many invalid codes; code entry is locked for %s. Approve requests from the /pairing list "+
				"instead.", strs.About(bounds.lockout))
		}
		return nil
	})
	if err = errors.Join(err, refusal); err != nil {
		return Person{}, err
	}
	a.Greet(ctx, cfg)
	return person, nil
}

// welcomed is sent in the chat where a user's pairing code was issued once approved.
const welcomed = "You have been approved. Message me again and I will reply."

// welcome queues an approval confirmation message for delivery by an active gateway connection.
func (w *waiting) welcome(app, chat string, now time.Time) {
	if chat != "" {
		w.Welcomes = append(w.Welcomes, welcome{Platform: app, Chat: chat, At: now})
	}
}

// Greet delivers pending approval confirmations in the chats where pairing codes were issued.
// Unconnected processes leave notices queued for the connected gateway host; notices expire after one hour.
func (a *Access) Greet(ctx context.Context, cfg *config.Config) {
	a.mu.Lock()
	post := a.post
	a.mu.Unlock()
	if post == nil || !cfg.Exists(cfg.Profile()) {
		return
	}
	held, err := load[waiting](a.store(cfg), waitingFile)
	if err != nil || len(held.Welcomes) == 0 {
		return
	}
	now := a.now()
	var told []welcome
	for _, due := range held.Welcomes {
		if now.Sub(due.At) > welcomeLife {
			told = append(told, due)
			continue
		}
		if err := post(ctx, cfg, due.Platform, due.Chat, welcomed); err != nil {
			log.Debug().Str("profile", cfg.Profile()).Str("app", due.Platform).Err(err).Msg("Failed to deliver approval confirmation")
			continue
		}
		told = append(told, due)
	}
	if len(told) == 0 {
		return
	}
	err = a.store(cfg).change(ctx, func(_ *people, w *waiting) error {
		w.Welcomes = slices.DeleteFunc(w.Welcomes, func(due welcome) bool {
			return slices.ContainsFunc(told, func(done welcome) bool {
				return done.Platform == due.Platform && done.Chat == due.Chat && done.At.Equal(due.At)
			})
		})
		return nil
	})
	if err != nil {
		log.Warn().Str("profile", cfg.Profile()).Err(err).
			Msg("Failed to clear sent approval notices; users may receive duplicates")
	}
}

// Deny removes the pending pairing request by ID and optionally blocks the sender permanently.
func (a *Access) Deny(ctx context.Context, cfg *config.Config, platform, id string, block bool) (Asking, error) {
	if err := usable(cfg); err != nil {
		return Asking{}, err
	}
	app, id := normal(platform), strings.ToLower(strings.TrimSpace(id))
	now := a.now()
	var denied Asking
	err := a.store(cfg).change(ctx, func(p *people, w *waiting) error {
		asking := w.Requests[app][id]
		if asking == nil {
			return fmt.Errorf("No pending pairing request %s on %s; it may have expired.", id, a.Title(cfg, app))
		}
		denied = *asking
		denied.ID, denied.Platform = id, app
		delete(w.Requests[app], id)
		if block {
			p.block(Person{Platform: app, User: asking.User, Name: asking.Name, Aliases: asking.Aliases, At: now})
		}
		return nil
	})
	return denied, err
}

// block adds person to the app's blocked list and removes them from the approved list.
func (p *people) block(person Person) {
	who := known(person.User)
	same := func(other Person) bool { return who.is(other.User) }
	p.Blocked[person.Platform] = append(slices.DeleteFunc(p.Blocked[person.Platform], same), person)
	p.Approved[person.Platform] = slices.DeleteFunc(p.Approved[person.Platform], same)
}

// named validates and normalizes platform and user ID inputs for pairing management methods.
func (a *Access) named(cfg *config.Config, platform, user string) (app, id string, err error) {
	app, id = normal(platform), strings.TrimSpace(user)
	apps := a.Apps(cfg)
	switch {
	case app == "" || !config.Named(app):
		return "", "", errors.New("Specify a chat app such as telegram.")
	case len(apps) > 0 && !slices.ContainsFunc(apps, func(known App) bool { return known.Name == app }):
		return "", "", fmt.Errorf("Unknown chat app %q. Open /pairing to see available apps.", app)
	case id == "" || id == "*":
		return "", "", errors.New("Specify the user ID in the app.")
	}
	return app, id, nil
}

// Add directly approves a user by platform and user ID without requiring a pairing code.
func (a *Access) Add(ctx context.Context, cfg *config.Config, platform, user, name string) (Person, error) {
	if err := usable(cfg); err != nil {
		return Person{}, err
	}
	app, id, err := a.named(cfg, platform, user)
	if err != nil {
		return Person{}, err
	}
	person := Person{Platform: app, User: id, Name: tidy(name), At: a.now()}
	err = a.store(cfg).change(ctx, func(p *people, w *waiting) error {
		// Remove any superseded pending pairing request for this user.
		who := known(id)
		for request, asking := range w.Requests[app] {
			if who.is(asking.User) {
				person.Name, person.Aliases = strs.Filled(person.Name, asking.Name), asking.Aliases
				delete(w.Requests[app], request)
			}
		}
		p.approve(person)
		return nil
	})
	return person, err
}

// Revoked describes the outcome of revoking a user's access on a chat app.
type Revoked struct {
	// Person is the removed user record (only User and Platform when removed solely from config lists).
	Person Person
	// Settings lists the titles of config allowlist settings from which the user was removed.
	Settings []string
	// Still explains any remaining read-only, global, or approver entry that continues to grant access.
	Still string
}

// Revoke removes a user's access from stored approvals and writable app allowlists, reporting any remaining access sources.
func (a *Access) Revoke(ctx context.Context, cfg *config.Config, platform, user string) (Revoked, error) {
	if err := usable(cfg); err != nil {
		return Revoked{}, err
	}
	app, id, err := a.named(cfg, platform, user)
	if err != nil {
		return Revoked{}, err
	}
	who := known(id)
	revoked := Revoked{Person: Person{Platform: app, User: id}}
	found := false
	err = a.store(cfg).change(ctx, func(p *people, _ *waiting) error {
		if at := among(p.Approved[app], who); at >= 0 {
			revoked.Person, found = p.Approved[app][at], true
			revoked.Person.Platform = app
			// Include recorded aliases when matching user entries in config lists.
			who = known(append([]string{id, revoked.Person.User}, revoked.Person.Aliases...)...)
			p.Approved[app] = slices.DeleteFunc(p.Approved[app], func(other Person) bool { return who.is(other.User) })
		}
		return nil
	})
	if err != nil {
		return Revoked{}, err
	}
	section := gatewayconfig.Platform(app)
	for _, name := range []string{accessconfig.AllowFrom, accessconfig.GroupAllowFrom} {
		key := accessconfig.Of(section, name)
		listed := entries(cfg.Stored(key))
		theirs := who.among(listed)
		if len(theirs) == 0 {
			continue
		}
		kept := slices.DeleteFunc(slices.Clone(listed), func(entry string) bool { return slices.Contains(theirs, entry) })
		// Read-only config sources fail to update here and are surfaced by lingers below.
		if err := cfg.Set(key, kept); err != nil {
			log.Warn().Str("profile", cfg.Profile()).Str("app", app).Str("setting", key).Err(err).
				Msg("Failed to remove revoked user from settings list")
			continue
		}
		title := name
		if _, setting, ok := cfg.Setting(key); ok {
			title = setting.Title
		}
		revoked.Settings, found = append(revoked.Settings, title), true
	}
	revoked.Still = a.lingers(policy{cfg: cfg, app: app, view: cfg.View(section)}, who)
	if !found && revoked.Still == "" {
		return Revoked{}, fmt.Errorf("%s is not an approved user on %s.", id, a.Title(cfg, app))
	}
	return revoked, nil
}

// lingers reports whether read-only app allowlists, global allowlists, or approver entries still authorize who.
func (a *Access) lingers(p policy, who names) string {
	title := a.Title(p.cfg, p.app)
	switch {
	case len(who.among(p.list(accessconfig.AllowFrom))) > 0, len(who.among(p.list(accessconfig.GroupAllowFrom))) > 0:
		return "The " + title + " settings still list them in a read-only source, such as an environment variable. Remove them there."
	case len(who.among(entries(p.cfg.Get(accessconfig.AllowedUsers)))) > 0:
		return "They remain on the global allowlist for all chat apps. Remove them with /settings " + accessconfig.AllowedUsers +
			" to revoke access on " + title + "."
	case p.approver(who):
		return "They are an approver and retain access. Remove them with /settings " + accessconfig.Admins + " to revoke access on " +
			title + "."
	}
	return ""
}

// Block adds a user to the app's blocklist, canceling any approval or pending pairing request.
func (a *Access) Block(ctx context.Context, cfg *config.Config, platform, user, name string) (Person, error) {
	if err := usable(cfg); err != nil {
		return Person{}, err
	}
	app, id, err := a.named(cfg, platform, user)
	if err != nil {
		return Person{}, err
	}
	person := Person{Platform: app, User: id, Name: tidy(name), At: a.now()}
	err = a.store(cfg).change(ctx, func(p *people, w *waiting) error {
		who := known(id)
		if at := among(p.Approved[app], who); at >= 0 {
			person.Name, person.Aliases = strs.Filled(person.Name, p.Approved[app][at].Name), p.Approved[app][at].Aliases
		}
		for request, asking := range w.Requests[app] {
			if who.is(asking.User) {
				person.Name = strs.Filled(person.Name, asking.Name)
				delete(w.Requests[app], request)
			}
		}
		p.block(person)
		return nil
	})
	return person, err
}

// Unblock removes a user from the app's blocklist.
func (a *Access) Unblock(ctx context.Context, cfg *config.Config, platform, user string) (Person, error) {
	if err := usable(cfg); err != nil {
		return Person{}, err
	}
	app, id, err := a.named(cfg, platform, user)
	if err != nil {
		return Person{}, err
	}
	var person Person
	err = a.store(cfg).change(ctx, func(p *people, _ *waiting) error {
		at := among(p.Blocked[app], known(id))
		if at < 0 {
			return fmt.Errorf("%s is not blocked on %s.", id, a.Title(cfg, app))
		}
		person = p.Blocked[app][at]
		person.Platform = app
		p.Blocked[app] = slices.Delete(p.Blocked[app], at, at+1)
		return nil
	})
	return person, err
}

// Clear removes pending pairing requests for platform, or all platforms when empty, returning the count removed.
func (a *Access) Clear(ctx context.Context, cfg *config.Config, platform string) (int, error) {
	if err := usable(cfg); err != nil {
		return 0, err
	}
	app, bounds, now, cleared := normal(platform), a.limits(cfg), a.now(), 0
	err := a.store(cfg).change(ctx, func(_ *people, w *waiting) error {
		w.prune(now, bounds.lifetime, bounds.interval, declineEvery)
		for name, requests := range w.Requests {
			if app == "" || name == app {
				cleared += len(requests)
				delete(w.Requests, name)
			}
		}
		return nil
	})
	return cleared, err
}

// Approver reports whether user is listed as an "<app>:<id>" approver for platform in the profile config.
// Entries without an app prefix are ignored so IDs from one app cannot elevate permissions on another.
func (a *Access) Approver(cfg *config.Config, platform, user string) bool {
	return policy{cfg: cfg, app: normal(platform)}.approver(known(user))
}

// Summary returns a single-sentence summary of direct-message access rules for platform.
func (a *Access) Summary(cfg *config.Config, platform string) string {
	p := policy{cfg: cfg, app: normal(platform), view: cfg.View(gatewayconfig.Platform(normal(platform)))}
	direct := p.choice(accessconfig.DirectPolicy, accessconfig.Auto)
	switch {
	case direct == accessconfig.Disabled:
		return "Direct chats are disabled."
	case p.on(accessconfig.AllowEveryone) || on(cfg.Get(accessconfig.AllowAll)) || direct == accessconfig.Open:
		return "Anyone can message."
	}
	switch p.strangers() {
	case accessconfig.Pair:
		return "Unknown senders get a pairing code."
	case accessconfig.Decline:
		return "Unknown senders are declined."
	}
	return "Only approved users receive replies."
}
