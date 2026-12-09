package runner

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/config"
	runnerconfig "github.com/nickheyer/icebath/v2/internal/runner/config"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Words of an address that name no target: save only, and wherever the run was asked for
const (
	Local      = "local"
	FromOrigin = "origin"
)

// Place a result can be delivered to, by the kind an address starts with: an address is the kind alone, or the kind, a colon and what of
// that kind, such as session:<id> or file:~/digest.md
type Target struct {
	Kind  string
	Title string
	// What a delivery here does, a phrase for a person
	About string
	// What the part of an address after the kind names, for a person, empty for a kind that takes nothing after it
	Rest string
	// Delivers the text to the place the rest of the address names, on the settings of the run's profile
	Deliver func(ctx context.Context, cfg *config.Config, rest string, delivery Delivery) error
	// Says what is wrong with the rest of an address, nil for any
	Check func(cfg *config.Config, rest string) error
	// The rest may be filled in from the event that started a run, such as the pull request a webhook's event is about. The kind never is
	FromEvent bool
	// The place takes the id of a delivery and refuses a result of an id it took already, such as a Bot Session by the id of its message: a
	// result icebath ended in the middle of sending goes again, which the place takes once. One of a place that does not is never sent
	// again, so it never arrives twice
	Keyed bool
}

// What is delivered
type Delivery struct {
	// Id of the result at the place it goes to, the same for every try of it, which a keyed place refuses a second time
	ID string `json:"id,omitempty"`
	// What the result is of, such as the name of a job
	Title string `json:"title,omitempty"`
	Text  string `json:"text"`
	// Source and origin of the run that made it
	Source string `json:"source,omitempty"`
	Origin string `json:"origin,omitempty"`
	// Session the run ran in, empty for a result no session made
	Session string `json:"session,omitempty"`
	// The text tells why the run failed
	Failure bool `json:"failure,omitempty"`
	// The text goes as it is, with no heading naming what it is of. A failure keeps its heading
	Bare bool `json:"bare,omitempty"`
	// The title and the text were masked for egress where the result was made, so a place that masks what it sends takes them as they are
	Masked bool `json:"masked,omitempty"`
}

// Heading of a delivery as a user reads it: what it is of, and that it did not finish when it failed. Empty for a bare result
func (d Delivery) Heading() string {
	what := d.Title
	if what == "" {
		what = "A run"
	}
	switch {
	case d.Failure:
		return what + " did not finish"
	case d.Bare:
		return ""
	}
	return what
}

// Where a run was asked for, so its result can go back there: the session it was made in
type Origin struct {
	Session string `json:"session,omitempty"`
}

// Address of the origin, its session. Empty for an origin of none
func (r *Runner) Address(origin Origin) string {
	if origin.Session != "" {
		return "session:" + origin.Session
	}
	return ""
}

// The addresses, a comma list, with origin in place of the origin's own address. The addresses as they are when it has none
func (r *Runner) Resolve(addresses string, origin Origin) (string, error) {
	var out []string
	for _, address := range Split(addresses) {
		if address == FromOrigin {
			resolved := r.Address(origin)
			if resolved == "" {
				return "", errors.New("This was made where nothing can be delivered back, so origin reaches nothing. Pick another place.")
			}
			address = resolved
		}
		if !slices.Contains(out, address) {
			out = append(out, address)
		}
	}
	return strings.Join(out, ","), nil
}

// Addresses of a comma list, trimmed, empty ones left out
func Split(addresses string) []string {
	var out []string
	for _, address := range strings.Split(addresses, ",") {
		if address = strings.TrimSpace(address); address != "" {
			out = append(out, address)
		}
	}
	return out
}

// Target of the profile of the settings of the kind, nil for none
func (r *Runner) target(cfg *config.Config, kind string) *Target {
	for _, target := range r.Targets(cfg) {
		if strings.EqualFold(target.Kind, kind) {
			return &target
		}
	}
	return nil
}

// Says what is wrong with the addresses, a comma list, nil when each names a place there is. Origin and local are always fine
func (r *Runner) Check(cfg *config.Config, addresses string) error {
	for _, address := range Split(addresses) {
		if address == Local || address == FromOrigin {
			continue
		}
		kind, rest, _ := strings.Cut(address, ":")
		target := r.target(cfg, kind)
		if target == nil {
			return fmt.Errorf("Nothing delivers to %s. Deliver to %s.", kind, strs.Or(r.kinds(cfg)))
		}
		if target.Rest != "" && rest == "" {
			return fmt.Errorf("%s needs %s after it, such as %s:<%s>.", target.Kind, target.Rest, target.Kind, target.Rest)
		}
		if target.Check != nil {
			if err := target.Check(cfg, rest); err != nil {
				return err
			}
		}
	}
	return nil
}

// Kinds of the targets of the profile of the settings and the words every address may be
func (r *Runner) kinds(cfg *config.Config) []string {
	kinds := []string{FromOrigin, Local}
	for _, target := range r.Targets(cfg) {
		kinds = append(kinds, target.Kind)
	}
	return kinds
}

func (r *Runner) deliverOne(ctx context.Context, cfg *config.Config, address string, delivery Delivery) error {
	if address == FromOrigin {
		return Permanent(errors.New("Origin was not resolved to a place before the delivery."))
	}
	kind, rest, _ := strings.Cut(address, ":")
	target := r.target(cfg, kind)
	if target == nil {
		return Permanent(fmt.Errorf("Nothing delivers to %s.", kind))
	}
	return target.Deliver(ctx, cfg, rest, delivery)
}

// Whether the place of the address refuses a result it took already, by the id of the delivery
func (r *Runner) keyed(cfg *config.Config, address string) bool {
	kind, _, _ := strings.Cut(address, ":")
	target := r.target(cfg, kind)
	return target != nil && target.Keyed
}

// Why results for the place of the address wait without being tried: the service the place is reached through, such as the chat apps,
// was taken down by a person. Empty when it was not
func (r *Runner) downed(cfg *config.Config, address string) string {
	kind, _, _ := strings.Cut(address, ":")
	for _, registrant := range r.all() {
		deliverer, ok := registrant.(Deliverer)
		if !ok || !slices.ContainsFunc(deliverer.Targets(cfg), func(t Target) bool { return strings.EqualFold(t.Kind, kind) }) {
			continue
		}
		starter, ok := registrant.(Starter)
		if !ok {
			return ""
		}
		if service := starter.Service(); r.marked(service.Name) {
			return service.Title + " was taken down by a person, so results for " + kind + " wait until it is brought up."
		}
		return ""
	}
	return ""
}

// A failure of a delivery that no try again mends, such as an address naming nothing
type permanent struct{ error }

func (p permanent) Unwrap() error { return p.error }

// The failure as one no try again mends
func Permanent(err error) error {
	if err == nil {
		return nil
	}
	return permanent{err}
}

func isPermanent(err error) bool {
	var p permanent
	return errors.As(err, &p)
}

// A failure of a delivery the place asked to be tried again after a wait of its own, such as an answer of 429 with Retry-After, or a chat
// app's flood wait
type later struct {
	error
	wait time.Duration
}

func (l later) Unwrap() error { return l.error }

// The failure as one the place asks to be tried again after the wait, which the ladder takes in place of its own, up to fifteen minutes
func Later(err error, wait time.Duration) error {
	if err == nil {
		return nil
	}
	return later{err, wait}
}

// The wait the place asked for, false when it asked for none
func laterOf(err error) (time.Duration, bool) {
	asked, ok := errors.AsType[later](err)
	return asked.wait, ok && asked.wait > 0
}

// How a run's result goes to one place
type Sending struct {
	// Id of the result at the place, which a keyed place refuses a second time
	ID      string `json:"id,omitempty"`
	Address string `json:"address"`
	// Tries made so far
	Tries int `json:"tries"`
	// Why the last try failed, empty once it went
	Err string `json:"error,omitempty"`
	// When the next try goes, zero when none is to come
	Next time.Time `json:"next,omitzero"`
	// The result reached the place
	Delivered bool `json:"delivered,omitempty"`
	// Whether it reached the place is not known: icebath ended while it was being sent, and it was not sent again, so it never arrives
	// twice
	Unknown bool `json:"unknown,omitempty"`
	// Why it waits without being tried, such as icebath being paused or the service it goes through taken down. Empty when it does not
	Held string `json:"held,omitempty"`
	// It tells why the run failed
	Failure bool `json:"failure,omitempty"`
}

// Whether no try of it is to come: it went, it was given up, or whether it went is not known
func (s Sending) Settled() bool {
	return s.Delivered || s.Unknown || s.Next.IsZero() && s.Held == ""
}

// One result going to one place, as the queue keeps it and this icebath sends it
type parcel struct {
	// Its id, the call it was delivered in, the run it is of, what started that and what of it, its title and where it goes
	id, batch, run, source, origin, title, address string
	// What goes, and whether the place refuses it a second time
	delivery Delivery
	keyed    bool
	// Tries made of it before this one
	tries int
	// First kept, from which a result is given up after the time the settings give
	created time.Time
	// Try of it going on, as the ledger keeps it
	attempt string
	// The sending as a run of this icebath holds it, nil for one of no run here
	sending *Sending
}

// One call of Deliver whose places are not all settled, with what is told once they are
type batch struct {
	id, profile string
	run         *Run
	parcels     []*parcel
	settled     func(problems string)
}

// Delivers the result to every address of the comma list, recorded on the run when one made it: each place kept on disk before it is tried,
// so a stop of icebath, or its death, never loses it. A place that failed waits on disk and is tried again by the keeper of whichever
// icebath runs the profile's schedules, on the ladder of the settings, until it went or is given up. While icebath is paused, or the
// service the place goes through is taken down, it waits without being tried. settled is told what is left undelivered, empty when
// everything went, once no try is to come, by this icebath alone: an icebath that takes the rest up tells every Follower
func (r *Runner) Deliver(run *Run, cfg *config.Config, addresses string, delivery Delivery, settled func(problems string)) {
	call := &batch{id: strs.Random(12), profile: cfg.Profile(), run: run, settled: settled}
	held, now := r.Held(call.profile), time.Now()
	for _, address := range Split(addresses) {
		if address == Local {
			continue
		}
		p := &parcel{id: strs.Random(16), batch: call.id, source: delivery.Source, origin: delivery.Origin, title: delivery.Title, address: address,
			delivery: delivery, keyed: r.keyed(cfg, address), created: now}
		if run != nil {
			p.run = run.ID
		}
		p.delivery.ID = p.id
		p.sending = &Sending{ID: p.id, Address: address, Failure: delivery.Failure}
		if why := cmp.Or(held, r.downed(cfg, address)); why != "" {
			p.sending.Held, p.sending.Next = why, now
		}
		call.parcels = append(call.parcels, p)
	}
	if len(call.parcels) == 0 {
		if settled != nil {
			settled("")
		}
		return
	}
	r.mu.Lock()
	if run != nil {
		for _, p := range call.parcels {
			run.Sent = append(run.Sent, p.sending)
		}
	}
	r.mu.Unlock()
	if err := r.enqueue(cfg, call); err != nil {
		log.Warn().Str("profile", call.profile).Err(err).Msg("A result's deliveries could not be saved to disk, so only this icebath retries them")
		r.loose(cfg, call)
		return
	}
	ctx := context.Background()
	if run != nil {
		ctx = context.WithoutCancel(run.ctx)
	}
	for _, p := range call.parcels {
		if p.sending.Held == "" {
			r.tried(cfg, p, r.deliverOne(ctx, cfg, p.address, p.delivery))
		}
	}
	r.settleBatch(call)
	r.nudge()
}

// Records how a try of the place went, in the queue, in the ledger and on the run of this icebath it is of: delivered. Waiting for its next
// try on the ladder. Or given up, for a refusal no try mends, for its tries run out, or past the time the settings give from its first
// try, which the profile's windows are told. Every Follower is told of a place settled
func (r *Runner) tried(cfg *config.Config, p *parcel, err error) Sending {
	now := time.Now()
	sending := Sending{ID: p.id, Address: p.address, Tries: p.tries + 1, Delivered: err == nil, Failure: p.delivery.Failure}
	state, status, outcome := DeliveryDelivered, AttemptCompleted, "delivered"
	if err != nil {
		sending.Err = strs.Full(err.Error())
		state, status, outcome = DeliveryFailed, AttemptFailed, "given up"
		wait := backoff(cfg, sending.Tries, err)
		giveUp := cfg.GetDuration(runnerconfig.DeliveryGiveUp)
		switch {
		case isPermanent(err):
		case sending.Tries >= cfg.GetInt(runnerconfig.DeliveryTries):
			sending.Err += " It was given up after " + strs.Count(sending.Tries, "try") + "."
		case giveUp > 0 && now.Add(wait).Sub(p.created) > giveUp:
			sending.Err += " It was abandoned because it was not delivered within " + strs.Span(giveUp) + " from its first try."
		default:
			state, outcome, sending.Next = DeliveryWaiting, "waiting", now.Add(wait)
		}
	}
	r.ledgered(cfg.Profile(), "delivery", func(tx *sql.Tx) error {
		if _, err := tx.Exec(`UPDATE deliveries SET state = ?, tries = ?, next_at = ?, error = ?, updated_at = ?, owner = '', pid = 0
			WHERE id = ? AND state = ?`, state, sending.Tries, stamp(sending.Next), sending.Err, stamp(now), p.id, DeliverySending); err != nil {
			return err
		}
		if _, err := tx.Exec("UPDATE attempts SET status = ?, finished_at = ?, error = ?, outcome = ? WHERE id = ?", status, stamp(now),
			sending.Err, outcome, p.attempt); err != nil {
			return err
		}
		return summarize(tx, p.run)
	})
	r.mu.Lock()
	if p.sending != nil {
		*p.sending = sending
	}
	r.mu.Unlock()
	if sending.Settled() {
		r.followed(func(follower Follower) { follower.Delivered(p.source, sending) })
	}
	if state == DeliveryFailed {
		r.Tell(cfg, "A result of "+strs.Filled(p.title, "a run")+" was given up. "+Problem(p.address, sending.Err))
	}
	return sending
}

// Tells what the batch's call was handed once each of its places settled, the run of it kept as it stands. A batch with places left is
// kept for the keeper of this icebath to tell once they settle
func (r *Runner) settleBatch(call *batch) {
	r.mu.Lock()
	open := slices.ContainsFunc(call.parcels, func(p *parcel) bool { return !p.sending.Settled() })
	if open {
		r.batches[call.id] = call
	} else {
		delete(r.batches, call.id)
	}
	var sendings []*Sending
	for _, p := range call.parcels {
		sendings = append(sendings, p.sending)
	}
	r.mu.Unlock()
	if call.run != nil {
		r.save(call.run)
	}
	if !open && call.settled != nil {
		call.settled(r.undelivered(sendings))
	}
}

// Longest a delivery waits on the ladder before it is tried again, and the longest wait a place may ask for, with the time given over it
// so the place's own wait has passed
const (
	longestBackoff = time.Hour
	longestAsked   = 15 * time.Minute
	askedSlack     = 2 * time.Second
)

// Wait before the try that follows so many tries: as long as the place asked when it asked, up to fifteen minutes. Otherwise the profile's
// backoff after the first, each next four times the one before, never past an hour
func backoff(cfg *config.Config, tries int, err error) time.Duration {
	if asked, ok := laterOf(err); ok {
		return min(asked, longestAsked) + askedSlack
	}
	wait := cfg.GetDuration(runnerconfig.DeliveryBackoff)
	for ; tries > 1 && wait < longestBackoff; tries-- {
		wait *= 4
	}
	return min(wait, longestBackoff)
}

// What the places still lack, each with why, empty when each went
func (r *Runner) undelivered(sendings []*Sending) string {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []string
	for _, sending := range sendings {
		if !sending.Delivered {
			out = append(out, Problem(sending.Address, sending.Err))
		}
	}
	return strings.Join(out, " ")
}

// What went wrong delivering to the address, as a sentence a user reads
func Problem(address, why string) string {
	return "Not delivered to " + address + ". " + strs.Full(why)
}

// Delivers the call's results with this icebath alone, where its ledger can't be written: each place tried once no stop holds the profile,
// a failed one again in the background on the ladder until it went, its tries ran out, or icebath stops or the profile's folder moves
func (r *Runner) loose(cfg *config.Config, call *batch) {
	r.scoped(call.profile, func(stopping context.Context) {
		defer r.settleBatch(call)
		if !r.unheld(stopping, call.profile) {
			r.lost(call.parcels, "icebath stopped, or the profile moved, while icebath was paused.")
			return
		}
		pending := call.parcels
		for len(pending) > 0 {
			var left []*parcel
			for _, p := range pending {
				r.mu.Lock()
				due := !p.sending.Next.After(time.Now())
				r.mu.Unlock()
				if !due {
					left = append(left, p)
					continue
				}
				sending := r.looseTry(cfg, p, r.deliverOne(context.WithoutCancel(stopping), cfg, p.address, p.delivery))
				if !sending.Settled() {
					left = append(left, p)
				}
			}
			pending = left
			if len(pending) == 0 {
				return
			}
			r.mu.Lock()
			next := pending[0].sending.Next
			for _, p := range pending {
				if p.sending.Next.Before(next) {
					next = p.sending.Next
				}
			}
			r.mu.Unlock()
			select {
			case <-stopping.Done():
				why := "icebath stopped before it could try again."
				if r.ctx.Err() == nil {
					why = "The profile was renamed or deleted before it could try again."
				}
				r.lost(pending, why)
				return
			case <-time.After(time.Until(next)):
			}
		}
	})
}

// Records a try of a place delivered with this icebath alone, on the ladder as tried does, with nothing kept on disk. A result given up is
// told to the profile's windows, as tried tells it
func (r *Runner) looseTry(cfg *config.Config, p *parcel, err error) Sending {
	r.mu.Lock()
	sending := Sending{ID: p.id, Address: p.address, Tries: p.sending.Tries + 1, Delivered: err == nil, Failure: p.delivery.Failure}
	if err != nil {
		sending.Err = strs.Full(err.Error())
		switch {
		case isPermanent(err):
		case sending.Tries >= cfg.GetInt(runnerconfig.DeliveryTries):
			sending.Err += " It was given up after " + strs.Count(sending.Tries, "try") + "."
		default:
			sending.Next = time.Now().Add(backoff(cfg, sending.Tries, err))
		}
	}
	*p.sending = sending
	r.mu.Unlock()
	if sending.Settled() {
		r.followed(func(follower Follower) { follower.Delivered(p.source, sending) })
	}
	if err != nil && sending.Next.IsZero() {
		r.Tell(cfg, "A result of "+strs.Filled(p.title, "a run")+" was given up. "+Problem(p.address, sending.Err))
	}
	return sending
}

// Gives up the places with why, nothing more to be tried in this icebath
func (r *Runner) lost(parcels []*parcel, why string) {
	var given []Sending
	r.mu.Lock()
	for _, p := range parcels {
		p.sending.Next, p.sending.Held = time.Time{}, ""
		p.sending.Err = strings.TrimSpace(p.sending.Err + " " + why)
		given = append(given, *p.sending)
	}
	r.mu.Unlock()
	for i, sending := range given {
		source := parcels[i].source
		r.followed(func(follower Follower) { follower.Delivered(source, sending) })
	}
}
