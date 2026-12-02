package access

import (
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

	"github.com/nickheyer/icebath/v2/internal/config"
	accessconfig "github.com/nickheyer/icebath/v2/internal/gateway/access/config"
	gatewayconfig "github.com/nickheyer/icebath/v2/internal/gateway/config"
	"github.com/nickheyer/icebath/v2/internal/profile"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Letters and digits a pairing code is made of, none that reads as another, and how many of them one has
const (
	alphabet   = "ABCDEFGHJKLMNPQRSTUVWXYZ23456789"
	codeLength = 8
)

// How long a stranger who was declined is not answered again, and the strangers the person was told of that are remembered
const (
	declineEvery = 24 * time.Hour
	toldKept     = 2048
)

// Longest name of a sender said to the person
const nameLimit = 64

// What a stranger is told when no pairing code can be given now
const busy = "Too many people asked for a pairing code just now. Write again in a few minutes."

// How pairing is bounded for a profile
type limits struct {
	lifetime, interval, lockout time.Duration
	pending, failures           int
}

// The bounds the settings of the profile set, each of a value that is no number its default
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

// A pairing code, each of its places drawn evenly from the alphabet, whose length divides the values of a byte
func newCode() string {
	raw := make([]byte, codeLength)
	_, _ = rand.Read(raw)
	for i, b := range raw {
		raw[i] = alphabet[int(b)%len(alphabet)]
	}
	return string(raw)
}

// What is kept of a code in place of it
func hashed(code string, salt []byte) string {
	sum := sha256.Sum256(append(slices.Clone(salt), code...))
	return hex.EncodeToString(sum[:])
}

// A code as it was given, however it was typed: upper case, without the spaces and dashes a person adds
func typed(code string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsSpace(r) || r == '-' {
			return -1
		}
		return unicode.ToUpper(r)
	}, code)
}

// Whether the text is the id of a request as the list of those that wait shows it
func requestID(text string) bool {
	if len(text) != 16 {
		return false
	}
	_, err := hex.DecodeString(text)
	return err == nil
}

// Whether the text reads as a pairing code however it was typed, or as the id of a request as the list of those that wait shows it
func Coded(text string) bool {
	if requestID(strings.ToLower(strings.TrimSpace(text))) {
		return true
	}
	code := typed(text)
	return len(code) == codeLength && strings.Trim(code, alphabet) == ""
}

// Whether the request was given the code
func (r *Asking) proves(code string) bool {
	salt, err := hex.DecodeString(r.Salt)
	if err != nil || r.Hash == "" {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(hashed(code, salt)), []byte(r.Hash)) == 1
}

// Keys a sender is held off under on an app, one for each form they are known by
func marks(app string, who names) []string {
	forms := who.sorted()
	for i, form := range forms {
		forms[i] = app + ":" + form
	}
	return forms
}

// What a stranger gets for writing to the app directly: a pairing code, the decline message or nothing
func (a *Access) stranger(ctx context.Context, p policy, request Request, who names) Decision {
	if !p.cfg.Exists(p.cfg.Profile()) {
		return Decision{Verdict: Ignore, Why: "the profile is gone"}
	}
	switch p.strangers() {
	case accessconfig.Pair:
		return a.pair(ctx, p, request, who)
	case accessconfig.Decline:
		return a.decline(ctx, p, request, who)
	}
	a.notice(ctx, p.cfg, p.app, request.Chat, who, fmt.Sprintf("%s wrote to you on %s and got no answer, because you have not let them in. "+
		"Add them in /pairing to let them in.", called(request.Name, request.User), a.Title(p.cfg, p.app)))
	return Decision{Verdict: Ignore, Why: "the sender is a stranger"}
}

// Gives the stranger a pairing code, which takes the place of the one they were given before. One who was given a code a short while
// ago gets nothing, and one who asks while no code can be given is told so once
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
			Msg("A pairing code could not be kept, so the stranger got none")
		return Decision{Verdict: Ignore, Why: "the pairing code could not be kept"}
	case quiet:
		return Decision{Verdict: Ignore, Why: "the sender was given a pairing code a short while ago"}
	case full:
		return Decision{Verdict: Refuse, Reply: busy, Why: "no pairing code can be given now"}
	}
	a.say(p.cfg, fmt.Sprintf("%s wrote to you on %s and waits to be let in. Approve or deny them in /pairing.",
		called(request.Name, request.User), a.Title(p.cfg, p.app)))
	return Decision{Verdict: Pair, Reply: invitation(code, p.cfg.Profile(), bounds.lifetime), Why: "the sender was given a pairing code"}
}

// What a stranger is told with the pairing code: the line that approves it in icebath, which names the profile the code is of unless that
// is the default one
func invitation(code, owner string, lifetime time.Duration) string {
	if owner == profile.Default {
		owner = ""
	}
	return "Hi! I don't know you yet, so I can't answer until the person who runs me lets you in.\n\n" +
		"Your pairing code is " + code + ". It is good for " + strs.About(lifetime) + ".\n\n" +
		"If you run me, open icebath and type /pairing " + profile.Join(owner, code) + " to approve it. If someone else does, send them " +
		"that line. Then write to me again."
}

// Tells the stranger once a day that they are not answered, in the words the profile set or the usual ones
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
			Msg("A declined stranger could not be kept, so they got no answer")
		return Decision{Verdict: Ignore, Why: "the decline could not be kept"}
	case !fresh:
		return Decision{Verdict: Ignore, Why: "the sender was declined within the last day"}
	}
	a.notice(ctx, p.cfg, p.app, request.Chat, who, fmt.Sprintf("%s wrote to you on %s and was declined, because you have not let them in. "+
		"Add them in /pairing to let them in.", called(request.Name, request.User), a.Title(p.cfg, p.app)))
	return Decision{Verdict: Refuse, Reply: strs.Filled(p.cfg.GetString(accessconfig.DeclineMessage), accessconfig.DefaultDecline),
		Why: "the sender is a stranger and was declined"}
}

// A sender's name as it is kept and said: one line without the marks that would make a mention, a link or markup of it, cut to a length
func tidy(name string) string {
	name = strings.Map(func(r rune) rune {
		switch {
		case unicode.IsSpace(r):
			return ' '
		case unicode.IsControl(r), strings.ContainsRune("@<>[]()`*_~#", r):
			return -1
		}
		return r
	}, name)
	return strs.Clip(strings.Join(strings.Fields(name), " "), nameLimit)
}

// A sender as the person is told of them: their name with their id, or the id alone
func called(name, user string) string {
	name, user = tidy(name), strings.TrimSpace(user)
	switch {
	case name == "" && user == "":
		return "Someone"
	case name == "":
		return "Someone with the id " + user
	case user == "" || strings.EqualFold(name, user):
		return name
	}
	return name + " with the id " + user
}

// Tells the person on the profile something in icebath, unless the profile turned that off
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

// Tells the person of a stranger who got no code, once for each stranger while icebath runs: in icebath, and in the home chat of the app
// unless that is the chat the stranger wrote in, where the profile did not turn telling off
func (a *Access) notice(ctx context.Context, cfg *config.Config, app, chat string, who names, text string) {
	key := cfg.Profile() + "\x00" + app + "\x00" + strings.Join(who.sorted(), "\x00")
	a.mu.Lock()
	seen := slices.Contains(a.told, key)
	if !seen {
		if a.told = append(a.told, key); len(a.told) > toldKept {
			a.told = a.told[len(a.told)-toldKept:]
		}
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
		log.Debug().Str("profile", cfg.Profile()).Str("app", app).Err(err).Msg("A stranger was not told of in the home chat of the app")
	}
}

// Why nothing of the profile can be kept, nil when it can: the profile is gone
func usable(cfg *config.Config) error {
	if !cfg.Exists(cfg.Profile()) {
		return fmt.Errorf("There is no profile named %s. Your profiles are in /profiles.", cfg.Profile())
	}
	return nil
}

// Pairing codes of the profile that wait to be approved, by app and then the oldest first, those that ran out left out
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

// How long a pairing code of the profile is good for
func (a *Access) Lifetime(cfg *config.Config) time.Duration {
	return a.limits(cfg).lifetime
}

// When a pairing code that waits runs out
func (a *Access) Expires(cfg *config.Config, asking Asking) time.Time {
	return asking.At.Add(a.Lifetime(cfg))
}

// How long the pairing code that waits is still good for
func (a *Access) Until(cfg *config.Config, asking Asking) time.Duration {
	return a.Expires(cfg, asking).Sub(a.now())
}

// The people the profile approved and those it shut out, each by app and then by name
func (a *Access) People(cfg *config.Config) (approved, blocked []Person, err error) {
	held, err := a.store(cfg).people()
	if err != nil {
		return nil, nil, err
	}
	return flat(held.Approved), flat(held.Blocked), nil
}

// Entries of the app's own lists of the settings that let people in, as they are written, every ${NAME} kept, each once and a star left out
func (a *Access) Listed(cfg *config.Config, platform string) []string {
	view := cfg.View(gatewayconfig.Platform(normal(platform)))
	return distinct(entries(view.Written(accessconfig.AllowFrom)), entries(view.Written(accessconfig.GroupAllowFrom)))
}

// Entries of the list of the settings that lets people in on every app, as they are written, every ${NAME} kept, each once and a star
// left out
func (a *Access) Shared(cfg *config.Config) []string {
	return distinct(entries(cfg.Written(accessconfig.AllowedUsers)))
}

// The entries of the lists that name someone, each once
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

// The people of every app in one list, each naming its app, by app and then by what they are called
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

// Puts the person among those approved on their app, in the place of whoever was there under the same id, and takes them out of those
// shut out
func (p *people) approve(person Person) {
	who := known(person.User)
	keep := func(other Person) bool { return who.is(other.User) }
	p.Approved[person.Platform] = append(slices.DeleteFunc(p.Approved[person.Platform], keep), person)
	p.Blocked[person.Platform] = slices.DeleteFunc(p.Blocked[person.Platform], keep)
}

// Approves the pairing request listed under the id on the app, and tells the person approved in the chat their code was given in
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
			return fmt.Errorf("No pairing request %s waits on %s. It may have run out. Open /pairing to see those that wait.", id,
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

// Approves the pairing request a code proves, on whichever app the code was given. The id of a request as the list shows it is taken in
// place of a code. A wrong code counts toward the number after which no code is taken for a while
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
		return Person{}, fmt.Errorf("No pairing request %s waits. It may have run out. Open /pairing to see those that wait.", id)
	}
	code = typed(code)
	if code == "" {
		return Person{}, errors.New("Type the pairing code the person was given, such as ABCD2345.")
	}
	bounds, now := a.limits(cfg), a.now()
	var person Person
	var refusal error
	err := a.store(cfg).change(ctx, func(p *people, w *waiting) error {
		w.prune(now, bounds.lifetime, bounds.interval, declineEvery)
		if now.Before(w.Locked) {
			refusal = fmt.Errorf("Too many wrong codes were typed, so no code is taken for %s. Approve the request in the list of "+
				"/pairing instead.", strs.About(w.Locked.Sub(now)))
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
		refusal = errors.New("No pairing request has that code. It may have run out, so ask the person to write again for a new one.")
		if w.Failures++; w.Failures >= bounds.failures {
			w.Failures, w.Locked = 0, now.Add(bounds.lockout)
			refusal = fmt.Errorf("That was the last of too many wrong codes, so no code is taken for %s. Approve the request in the "+
				"list of /pairing instead.", strs.About(bounds.lockout))
		}
		return nil
	})
	if err = errors.Join(err, refusal); err != nil {
		return Person{}, err
	}
	a.Greet(ctx, cfg)
	return person, nil
}

// What someone just approved is told in the chat their pairing code was given in
const welcomed = "You were let in. Write to me again and I will answer."

// Has someone just approved told so in the chat their code was given in, by whichever icebath holds the profile's connections
func (w *waiting) welcome(app, chat string, now time.Time) {
	if chat != "" {
		w.Welcomes = append(w.Welcomes, welcome{Platform: app, Chat: chat, At: now})
	}
}

// Tells the people of the profile who were just approved so, each in the chat their code was given in. Only the icebath that holds the
// profile's connections can post there, so the one that approved leaves the line for it when it holds none: the host of the chat apps
// calls this every little while for the profiles it connects. A line nobody could post within the hour is let go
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
			log.Debug().Str("profile", cfg.Profile()).Str("app", due.Platform).Err(err).Msg("Someone approved is not told so yet")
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
			Msg("The people told that they were let in could not be kept, so they may be told again")
	}
}

// Takes the pairing request listed under the id on the app out of those that wait, and shuts its sender out for good when asked to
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
			return fmt.Errorf("No pairing request %s waits on %s. It may have run out.", id, a.Title(cfg, app))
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

// Puts the person among those shut out on their app, and takes them out of those approved
func (p *people) block(person Person) {
	who := known(person.User)
	same := func(other Person) bool { return who.is(other.User) }
	p.Blocked[person.Platform] = append(slices.DeleteFunc(p.Blocked[person.Platform], same), person)
	p.Approved[person.Platform] = slices.DeleteFunc(p.Approved[person.Platform], same)
}

// The app and the id of a person as they are kept, or why they can't be: the name is no app's, or the id is missing
func (a *Access) named(cfg *config.Config, platform, user string) (app, id string, err error) {
	app, id = normal(platform), strings.TrimSpace(user)
	apps := a.Apps(cfg)
	switch {
	case app == "" || !config.Named(app):
		return "", "", errors.New("Name the chat app the person is on, such as telegram.")
	case len(apps) > 0 && !slices.ContainsFunc(apps, func(known App) bool { return known.Name == app }):
		return "", "", fmt.Errorf("There is no chat app named %s. Open /pairing to see the apps there are.", app)
	case id == "" || id == "*":
		return "", "", errors.New("Give the id of the person on the app, as the app shows it.")
	}
	return app, id, nil
}

// Lets a person in on an app by their id there, without a pairing code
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
		// A code the person waits on is no longer needed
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

// What a revoke did
type Revoked struct {
	// The person as they were approved, the id alone when they were let in by a list of the settings only
	Person Person
	// Titles of the settings the person was taken out of
	Settings []string
	// Why the person is still let in after all, as a sentence, empty when no list names them any more: a list the revoke could not
	// change, such as one an environment variable sets, or the list every app shares
	Still string
}

// Takes a person's leave to write on an app away: they go from the people approved and from the app's own lists of people in the
// settings. What still lets them in after that, such as a list every app shares, is said and left as it is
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
			// Everything else the app knew them by then names them in the lists too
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
		// A list that could not be changed still names them, which lingers says to the person
		if err := cfg.Set(key, kept); err != nil {
			log.Warn().Str("profile", cfg.Profile()).Str("app", app).Str("setting", key).Err(err).
				Msg("A person revoked on a chat app could not be taken out of a list of the settings")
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
		return Revoked{}, fmt.Errorf("%s is not among the people let in on %s.", id, a.Title(cfg, app))
	}
	return revoked, nil
}

// Why a person is still let in on an app once they were revoked, as a sentence for the person who revoked them: a list of the settings
// that still names them, which the revoke could not change or which more than this app goes by, or the approvers naming them. Empty when
// nothing names them
func (a *Access) lingers(p policy, who names) string {
	title := a.Title(p.cfg, p.app)
	switch {
	case len(who.among(p.list(accessconfig.AllowFrom))) > 0, len(who.among(p.list(accessconfig.GroupAllowFrom))) > 0:
		return "The settings of " + title + " still list them, in a way that could not be changed from here, such as an environment " +
			"variable. Take them out there."
	case len(who.among(entries(p.cfg.Get(accessconfig.AllowedUsers)))) > 0:
		return "The list of people allowed on every chat app still names them. Take them out in Settings to shut them out of " + title + " too."
	case p.approver(who):
		return "They are one of the approvers, who are always let in. Take them out of Approvers in Settings to shut them out of " + title + "."
	}
	return ""
}

// Shuts a person out on an app by their id there: no chat of the app answers them, whatever else lets them in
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

// Takes a person out of those shut out on an app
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
			return fmt.Errorf("%s is not among the people blocked on %s.", id, a.Title(cfg, app))
		}
		person = p.Blocked[app][at]
		person.Platform = app
		p.Blocked[app] = slices.Delete(p.Blocked[app], at, at+1)
		return nil
	})
	return person, err
}

// Lets every pairing code of the app that waits go, those of every app for no name: how many went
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

// Whether the person may approve, deny and revoke others from a chat of their own with the bot on the app: the profile lists them as an
// approver there, by the name of the app, a colon and their id. An entry that names no app counts on none, since one id may be two people
// on two apps
func (a *Access) Approver(cfg *config.Config, platform, user string) bool {
	return policy{cfg: cfg, app: normal(platform)}.approver(known(user))
}

// Who may write to the app directly, as one sentence for the person
func (a *Access) Summary(cfg *config.Config, platform string) string {
	p := policy{cfg: cfg, app: normal(platform), view: cfg.View(gatewayconfig.Platform(normal(platform)))}
	direct := p.choice(accessconfig.DirectPolicy, accessconfig.Auto)
	switch {
	case direct == accessconfig.Disabled:
		return "Direct chats are off."
	case p.on(accessconfig.AllowEveryone) || on(cfg.Get(accessconfig.AllowAll)) || direct == accessconfig.Open:
		return "Anyone may write."
	}
	switch p.strangers() {
	case accessconfig.Pair:
		return "Strangers get a pairing code."
	case accessconfig.Decline:
		return "Strangers are declined."
	}
	return "Only the people let in are answered."
}
