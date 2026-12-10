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

// Reserved delivery address keywords for local-only retention and reply-to-origin routing.
const (
	Local      = "local"
	FromOrigin = "origin"
)

// Target defines a delivery destination type identified by the prefix of an address (e.g., session:<id> or file:~/digest.md).
type Target struct {
	Kind  string
	Title string
	// About describes the target action for UI display.
	About string
	// Rest labels the suffix after "<kind>:", or empty if the target does not take a suffix.
	Rest string
	// Deliver sends delivery to the resolved target using the run's profile config.
	Deliver func(ctx context.Context, cfg *config.Config, rest string, delivery Delivery) error
	// Check validates the address suffix for this target, returning nil if valid.
	Check func(cfg *config.Config, rest string) error
	// FromEvent indicates the address suffix can be populated from the triggering event payload.
	FromEvent bool
	// Keyed indicates the target deduplicates deliveries by Delivery.ID, allowing safe retries after an interrupted send. Non-keyed targets
	// are not retried automatically if a send is interrupted mid-flight.
	Keyed bool
}

// Delivery is a run output payload queued for delivery.
type Delivery struct {
	// ID uniquely identifies this delivery across retries so keyed targets can deduplicate it.
	ID string `json:"id,omitempty"`
	// Title is the originating job or run label.
	Title string `json:"title,omitempty"`
	Text  string `json:"text"`
	// Source and Origin identify the run that produced this delivery.
	Source string `json:"source,omitempty"`
	Origin string `json:"origin,omitempty"`
	// Session is the originating session ID, if any.
	Session string `json:"session,omitempty"`
	// Failure reports that Text describes a run failure.
	Failure bool `json:"failure,omitempty"`
	// Bare omits the title heading on delivery. Failure deliveries always include their heading.
	Bare bool `json:"bare,omitempty"`
	// Masked indicates Title and Text were already egress-masked at creation time.
	Masked bool `json:"masked,omitempty"`
}

// Heading returns the user-facing heading for this delivery, or empty for non-failure bare deliveries.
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

// Origin identifies where a run was requested so replies can route back to that session.
type Origin struct {
	Session string `json:"session,omitempty"`
}

// Address returns the delivery address for origin, or empty if origin has no session.
func (r *Runner) Address(origin Origin) string {
	if origin.Session != "" {
		return "session:" + origin.Session
	}
	return ""
}

// Resolve expands FromOrigin entries in a comma-separated address list using origin, deduplicating results.
func (r *Runner) Resolve(addresses string, origin Origin) (string, error) {
	var out []string
	for _, address := range Split(addresses) {
		if address == FromOrigin {
			resolved := r.Address(origin)
			if resolved == "" {
				return "", errors.New("This run has no origin session, so \"origin\" cannot resolve. Pick another delivery target.")
			}
			address = resolved
		}
		if !slices.Contains(out, address) {
			out = append(out, address)
		}
	}
	return strings.Join(out, ","), nil
}

// Split parses a comma-separated delivery address list, trimming whitespace and dropping empty items.
func Split(addresses string) []string {
	var out []string
	for _, address := range strings.Split(addresses, ",") {
		if address = strings.TrimSpace(address); address != "" {
			out = append(out, address)
		}
	}
	return out
}

// target returns the registered Target matching kind (case-insensitive), or nil if none matches.
func (r *Runner) target(cfg *config.Config, kind string) *Target {
	for _, target := range r.Targets(cfg) {
		if strings.EqualFold(target.Kind, kind) {
			return &target
		}
	}
	return nil
}

// Check validates a comma-separated list of delivery addresses against cfg.
func (r *Runner) Check(cfg *config.Config, addresses string) error {
	for _, address := range Split(addresses) {
		if address == Local || address == FromOrigin {
			continue
		}
		kind, rest, _ := strings.Cut(address, ":")
		target := r.target(cfg, kind)
		if target == nil {
			return fmt.Errorf("Unknown delivery target %q. Valid targets: %s.", kind, strs.Or(r.kinds(cfg)))
		}
		if target.Rest != "" && rest == "" {
			return fmt.Errorf("%s requires %s after it (for example, %s:<%s>).", target.Kind, target.Rest, target.Kind, target.Rest)
		}
		if target.Check != nil {
			if err := target.Check(cfg, rest); err != nil {
				return err
			}
		}
	}
	return nil
}

// kinds returns all valid target prefixes and reserved address keywords for cfg.
func (r *Runner) kinds(cfg *config.Config) []string {
	kinds := []string{FromOrigin, Local}
	for _, target := range r.Targets(cfg) {
		kinds = append(kinds, target.Kind)
	}
	return kinds
}

func (r *Runner) deliverOne(ctx context.Context, cfg *config.Config, address string, delivery Delivery) error {
	if address == FromOrigin {
		return Permanent(errors.New("Origin was not resolved to a target before delivery."))
	}
	kind, rest, _ := strings.Cut(address, ":")
	target := r.target(cfg, kind)
	if target == nil {
		return Permanent(fmt.Errorf("Unknown delivery target %q.", kind))
	}
	return target.Deliver(ctx, cfg, rest, delivery)
}

// keyed reports whether the target for address deduplicates deliveries by ID.
func (r *Runner) keyed(cfg *config.Config, address string) bool {
	kind, _, _ := strings.Cut(address, ":")
	target := r.target(cfg, kind)
	return target != nil && target.Keyed
}

// downed returns a hold reason if the service backing address was manually stopped, or empty otherwise.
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
			return service.Title + " was stopped by a user, so deliveries to " + kind + " are waiting until it is started."
		}
		return ""
	}
	return ""
}

// permanent wraps a non-retryable delivery error.
type permanent struct{ error }

func (p permanent) Unwrap() error { return p.error }

// Permanent marks err as non-retryable.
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

// later wraps a delivery error with a target-requested retry delay (for example, HTTP 429 Retry-After or chat flood waits).
type later struct {
	error
	wait time.Duration
}

func (l later) Unwrap() error { return l.error }

// Later marks err as retryable after wait (capped at 15 minutes), overriding the default backoff schedule.
func Later(err error, wait time.Duration) error {
	if err == nil {
		return nil
	}
	return later{err, wait}
}

// laterOf extracts a positive target-requested retry delay from err.
func laterOf(err error) (time.Duration, bool) {
	asked, ok := errors.AsType[later](err)
	return asked.wait, ok && asked.wait > 0
}

// Sending tracks delivery status for a single target address on a run.
type Sending struct {
	// ID is the delivery identifier used for deduplication by keyed targets.
	ID      string `json:"id,omitempty"`
	Address string `json:"address"`
	// Tries is the number of delivery attempts made so far.
	Tries int `json:"tries"`
	// Err records the last error message, cleared once delivered.
	Err string `json:"error,omitempty"`
	// Next is the scheduled time of the next retry, or zero if no retry is scheduled.
	Next time.Time `json:"next,omitzero"`
	// Delivered reports whether the payload reached the target.
	Delivered bool `json:"delivered,omitempty"`
	// Unknown reports that icebath exited mid-send on a non-keyed target, so delivery is unconfirmed and not retried.
	Unknown bool `json:"unknown,omitempty"`
	// Held gives the reason delivery is paused (for example, profile paused or service stopped), or empty if active.
	Held string `json:"held,omitempty"`
	// Failure reports whether this delivery contains a run failure notice.
	Failure bool `json:"failure,omitempty"`
}

// Settled reports whether no further delivery attempts will occur.
func (s Sending) Settled() bool {
	return s.Delivered || s.Unknown || s.Next.IsZero() && s.Held == ""
}

// parcel represents one queued delivery item for a single target address.
type parcel struct {
	id, batch, run, source, origin, title, address string
	delivery                                       Delivery
	keyed                                          bool
	tries                                          int
	// created is the initial queue timestamp used to enforce the retry window limit.
	created time.Time
	// attempt is the active ledger attempt ID for this delivery try.
	attempt string
	// sending points to the live Sending entry on the originating Run, or nil for orphan/recovered deliveries.
	sending *Sending
}

// batch tracks an in-flight Deliver call until all its target parcels settle.
type batch struct {
	id, profile string
	run         *Run
	parcels     []*parcel
	settled     func(problems string)
}

// Deliver queues and sends delivery to every address in addresses. Deliveries persist to disk before the first attempt so retries survive
// restarts. Paused profiles and stopped services hold deliveries without retrying, and settled is called in-process once all parcels finish.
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
		log.Warn().Str("profile", call.profile).Err(err).Msg("Failed to save deliveries to disk, so retries are limited to this process")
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

// tried updates the delivery queue, ledger, and in-memory Sending state after an attempt, notifying followers and users on permanent failure.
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
			sending.Err += " Abandoned after " + strs.Count(sending.Tries, "try") + "."
		case giveUp > 0 && now.Add(wait).Sub(p.created) > giveUp:
			sending.Err += " Abandoned after exceeding the " + strs.Span(giveUp) + " retry window."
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
		r.Tell(cfg, "Delivery failed for "+strs.Filled(p.title, "a run")+". "+Problem(p.address, sending.Err))
	}
	return sending
}

// settleBatch invokes call.settled once all parcels settle, or registers the batch to wait for background retries.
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

// Retry backoff caps and slack added to target-requested Retry-After durations.
const (
	longestBackoff = time.Hour
	longestAsked   = 15 * time.Minute
	askedSlack     = 2 * time.Second
)

// backoff computes the delay before retry tries+1, respecting target-requested delays up to 15m or quadrupling the configured backoff up to
// 1h.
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

// undelivered formats failure summaries for any unsettled or failed deliveries, or empty if all succeeded.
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

// Problem formats a user-facing delivery failure message for address and reason.
func Problem(address, why string) string {
	return "Delivery to " + address + " failed. " + strs.Full(why)
}

// loose handles in-memory delivery retries when saving the delivery queue to disk fails.
func (r *Runner) loose(cfg *config.Config, call *batch) {
	r.scoped(call.profile, func(stopping context.Context) {
		defer r.settleBatch(call)
		if !r.unheld(stopping, call.profile) {
			r.lost(call.parcels, "icebath stopped or the profile moved while paused.")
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
				why := "icebath stopped before the next retry."
				if r.ctx.Err() == nil {
					why = "The profile was renamed or deleted before the next retry."
				}
				r.lost(pending, why)
				return
			case <-time.After(time.Until(next)):
			}
		}
	})
}

// looseTry records an in-memory delivery attempt without disk persistence.
func (r *Runner) looseTry(cfg *config.Config, p *parcel, err error) Sending {
	r.mu.Lock()
	sending := Sending{ID: p.id, Address: p.address, Tries: p.sending.Tries + 1, Delivered: err == nil, Failure: p.delivery.Failure}
	if err != nil {
		sending.Err = strs.Full(err.Error())
		switch {
		case isPermanent(err):
		case sending.Tries >= cfg.GetInt(runnerconfig.DeliveryTries):
			sending.Err += " Abandoned after " + strs.Count(sending.Tries, "try") + "."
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
		r.Tell(cfg, "Delivery failed for "+strs.Filled(p.title, "a run")+". "+Problem(p.address, sending.Err))
	}
	return sending
}

// lost abandons pending in-memory deliveries using why as the error reason and notifies followers.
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
