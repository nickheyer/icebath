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

	"github.com/lotekrelay/icebath/v2/internal/config"
	runnerconfig "github.com/lotekrelay/icebath/v2/internal/runner/config"
	"github.com/lotekrelay/icebath/v2/pkg/safetext"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Reserved delivery address keywords for local-only retention, reply-to-origin routing, and every home destination.
const (
	Local      = "local"
	FromOrigin = "origin"
	// All reaches the home destination of every Home target whose bare address is valid when the delivery is made, such as the home
	// chat of each chat app that has one.
	All = "all"
)

// Run attempt delivery outcomes in the ledger. A run that queued deliveries carries the summary of their states; a run that queued none
// says why with OutcomeSilent, OutcomeWithheld or OutcomeLocal.
const (
	OutcomeDelivered = "delivered"
	OutcomePartly    = "partly delivered"
	OutcomeWaiting   = "waiting"
	OutcomeUnknown   = "unknown"
	OutcomeGivenUp   = "given up"
	// OutcomeSilent marks a run that had nothing to send, such as a silent check.
	OutcomeSilent = "silent"
	// OutcomeWithheld marks a failure notice held back because its incident was acknowledged or already reported within its cooldown.
	OutcomeWithheld = "withheld"
	// OutcomeLocal marks a run that delivers only to its saved output.
	OutcomeLocal = "local"
)

// Target defines a delivery destination type identified by the prefix of an address (e.g., session:<id> or file:~/digest.md).
type Target struct {
	Kind  string
	Title string
	// About describes in one line what delivering to the target does, for a person choosing one.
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
	// Ready returns why the target cannot send from this process right now, such as its chat app being disconnected, or empty when it
	// can. Deliveries wait without using a try until a process where the target is ready sends them; call Runner.Wake when it becomes
	// ready. Nil means always ready.
	Ready func(cfg *config.Config) string
	// Chat returns the destination an address suffix resolves to, such as a chat id for an empty suffix that means the home chat, without
	// any network call. A destination proven gone is known by it under every address that reaches it. Nil, or an empty result, names the
	// destination by the suffix itself.
	Chat func(cfg *config.Config, rest string) string
	// Home reports that the bare kind reaches a home destination, so the All address includes the target whenever Check accepts an empty
	// suffix.
	Home bool
	// Places lists the destinations the target reaches by address suffix at the moment, such as the chats of a chat app, for a person
	// choosing where to deliver. Nil means the target has none to list.
	Places func(ctx context.Context, cfg *config.Config) []Place
}

// Place is one destination a target reaches by address suffix.
type Place struct {
	// Rest is the suffix after "<kind>:" that addresses the destination
	Rest string
	// Title names the destination to a person, empty when it has no name
	Title string
	// Home marks the destination the bare kind also reaches
	Home bool
}

// Destination is one delivery address a person can pick.
type Destination struct {
	// Address is what the delivery setting stores. One that ends in ":" needs the rest typed after it.
	Address string
	Title   string
	About   string
	// Group is the heading the choice sits under, empty for the reserved addresses
	Group string
	// Home marks the home destination of a target
	Home bool
	// Unready says why the address cannot be delivered to at the moment, empty when it can
	Unready string
}

// Destinations lists every delivery address a person can pick for cfg: the reserved addresses, then each target, then the destinations
// each target reaches. Every client offers this one list, through the "deliver" settings picker.
func (r *Runner) Destinations(ctx context.Context, cfg *config.Config) []Destination {
	everywhere := Destination{Address: All, Title: "Every home chat", About: "Each delivery target that has a home chat set"}
	if len(r.homes(cfg)) == 0 {
		everywhere.Unready = "No delivery target has a home chat set."
	}
	out := []Destination{
		{Address: FromOrigin, Title: "Origin", About: "The session where it was created"},
		{Address: Local, Title: "Nowhere", About: "Saved with run history, not sent"},
		everywhere,
	}
	targets := r.Targets(cfg)
	for _, target := range targets {
		choice := Destination{Address: target.Kind, Title: cmp.Or(target.Title, target.Kind), About: target.About, Group: "Places"}
		if target.Rest != "" {
			choice.Address += ":"
		}
		if target.Ready != nil {
			choice.Unready = target.Ready(cfg)
		}
		out = append(out, choice)
	}
	for _, target := range targets {
		if target.Places == nil {
			continue
		}
		for _, place := range target.Places(ctx, cfg) {
			out = append(out, Destination{Address: target.Kind + ":" + place.Rest, Title: cmp.Or(place.Title, place.Rest), About: place.Rest,
				Group: cmp.Or(target.Title, target.Kind), Home: place.Home})
		}
	}
	return out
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
	// From is the session the run's job was created from, so a chat target can tell a delivery back to the chat that asked for it from
	// one to another chat, or empty when the run has no such origin.
	From string `json:"from,omitempty"`
	// Mirror asks a chat target to also add the delivered text to the receiving chat's conversation, so a reply there continues from
	// it: true always, false never, nil as the target's own settings decide for the chat the job came from and home chats.
	Mirror *bool `json:"mirror,omitempty"`
	// Spread marks a delivery the runner fanned out from the All address to a target's home destination, which nobody addressed by
	// name, so a chat target never mirrors it into the chat's conversation, opens a thread for it, or seeds a session with it.
	Spread bool `json:"spread,omitempty"`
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

// homes returns the bare addresses that All reaches for cfg now: every Home target whose empty suffix passes its Check.
func (r *Runner) homes(cfg *config.Config) []string {
	var out []string
	for _, target := range r.Targets(cfg) {
		if !target.Home {
			continue
		}
		if target.Check != nil && target.Check(cfg, "") != nil {
			continue
		}
		out = append(out, target.Kind)
	}
	return out
}

// expand replaces All in addresses with the home destinations it reaches now, dropping duplicates of addresses already listed.
func (r *Runner) expand(cfg *config.Config, addresses []string) []string {
	out, _ := r.spread(cfg, addresses)
	return out
}

// spread is expand that also returns the addresses only All reached, which nobody listed by name.
func (r *Runner) spread(cfg *config.Config, addresses []string) ([]string, map[string]bool) {
	if !slices.Contains(addresses, All) {
		return addresses, nil
	}
	var out []string
	fanned := map[string]bool{}
	for _, address := range addresses {
		reached := []string{address}
		if address == All {
			reached = r.homes(cfg)
		}
		for _, one := range reached {
			if !slices.Contains(out, one) {
				out = append(out, one)
			}
			if address == All && !slices.Contains(addresses, one) {
				fanned[one] = true
			}
		}
	}
	return out, fanned
}

// Check validates a comma-separated list of delivery addresses against cfg.
func (r *Runner) Check(cfg *config.Config, addresses string) error {
	for _, address := range Split(addresses) {
		if err := r.checkOne(cfg, address); err != nil {
			return err
		}
	}
	return nil
}

// checkOne validates one delivery address against cfg.
func (r *Runner) checkOne(cfg *config.Config, address string) error {
	if address == All && len(r.homes(cfg)) == 0 {
		return errors.New("\"all\" reaches every home chat, and no delivery target has a home chat set. Set a home chat for a chat " +
			"app, or pick another delivery target.")
	}
	if address == Local || address == FromOrigin || address == All {
		return nil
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
		return target.Check(cfg, rest)
	}
	return nil
}

// Checked is one address of a delivery address list, parsed, labelled for a person and validated.
type Checked struct {
	// Address is the address as the list holds it, trimmed
	Address string
	// Kind is the target kind as the target registers it, the reserved keyword (local, origin or all), or the kind as written when no
	// target has it
	Kind string
	// Rest is what follows "<kind>:", empty for a bare kind or a reserved keyword
	Rest string
	// Shown labels the address for a person, as Said does
	Shown string
	// Problem says why the address cannot be delivered to, empty when it is valid
	Problem string
}

// Checks parses, labels and validates every address of a comma-separated delivery address list against cfg, in list order.
func (r *Runner) Checks(cfg *config.Config, addresses string) []Checked {
	var out []Checked
	for _, address := range Split(addresses) {
		checked := Checked{Address: address, Kind: address, Shown: r.said(cfg, address)}
		if address != Local && address != FromOrigin && address != All {
			kind, rest, _ := strings.Cut(address, ":")
			checked.Kind, checked.Rest = kind, rest
			if target := r.target(cfg, kind); target != nil {
				checked.Kind = target.Kind
			}
		}
		if err := r.checkOne(cfg, address); err != nil {
			checked.Problem = err.Error()
		}
		out = append(out, checked)
	}
	return out
}

// Marks returns the destination of Destinations that the delivery setting value held selects: the listed address it is, else the listed
// address ending in ":" that it completes, or empty when it holds no address, several addresses, or one no listed destination covers.
func Marks(destinations []Destination, held string) string {
	addresses := Split(held)
	if len(addresses) != 1 {
		return ""
	}
	marked := ""
	for _, destination := range destinations {
		if destination.Address == addresses[0] {
			return destination.Address
		}
		if marked == "" && strings.HasSuffix(destination.Address, ":") && strings.HasPrefix(addresses[0], destination.Address) {
			marked = destination.Address
		}
	}
	return marked
}

// Said labels a comma-separated list of delivery addresses for a person, one label per address joined by ", ": "Nowhere" for local
// and for no address at all, "Origin" for origin, "Every home chat" for all, the target's title for a bare kind, the title and the
// suffix for kind:suffix, and the address itself when no target has its kind. Labels are single-line and stripped of control
// characters.
func (r *Runner) Said(cfg *config.Config, addresses string) string {
	var words []string
	for _, address := range Split(addresses) {
		words = append(words, r.said(cfg, address))
	}
	if len(words) == 0 {
		return "Nowhere"
	}
	return strings.Join(words, ", ")
}

// said labels one delivery address for a person.
func (r *Runner) said(cfg *config.Config, address string) string {
	switch address {
	case Local:
		return "Nowhere"
	case FromOrigin:
		return "Origin"
	case All:
		return "Every home chat"
	}
	kind, rest, _ := strings.Cut(address, ":")
	target := r.target(cfg, kind)
	switch {
	case target == nil:
		return plain(address)
	case rest == "":
		return plain(cmp.Or(target.Title, target.Kind))
	}
	return plain(cmp.Or(target.Title, target.Kind)) + " " + plain(rest)
}

// plain returns text on one space-normalized line, with escape sequences, control characters and hidden characters removed.
func plain(text string) string {
	return strs.Line(safetext.CleanText(text))
}

// kinds returns all valid target prefixes and reserved address keywords for cfg.
func (r *Runner) kinds(cfg *config.Config) []string {
	kinds := []string{FromOrigin, Local, All}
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
		return Permanent(fmt.Errorf("No delivery target named %q is available in this profile, so nothing was sent there: the chat app or "+
			"plugin that provides it is not enabled. Enable it, or change where this result is delivered.", kind))
	}
	// Targets may report success for an empty message without sending anything, so an empty result is never handed to one.
	if strings.TrimSpace(delivery.Text) == "" {
		return Permanent(errors.New("The result is empty, so nothing was sent."))
	}
	// A destination proven gone is not sent to again until its mark expires, a send there succeeds, or it is revived.
	key, chat := deadKey(cfg, target, rest)
	if entry, dead := r.deadAt(cfg, key); dead {
		return deadRefusal(entry)
	}
	err := target.Deliver(ctx, cfg, rest, delivery)
	switch {
	case err == nil, isPartly(err):
		r.unbury(cfg, key)
	case isGone(err):
		r.buried(cfg, key, target.Kind, chat, address, err)
	}
	return err
}

// keyed reports whether the target for address deduplicates deliveries by ID.
func (r *Runner) keyed(cfg *config.Config, address string) bool {
	kind, _, _ := strings.Cut(address, ":")
	target := r.target(cfg, kind)
	return target != nil && target.Keyed
}

// downed returns a hold reason if the service backing address was manually stopped or its target cannot send from this process right
// now, or empty otherwise.
func (r *Runner) downed(cfg *config.Config, address string) string {
	kind, _, _ := strings.Cut(address, ":")
	for _, registrant := range r.all() {
		deliverer, ok := registrant.(Deliverer)
		if !ok {
			continue
		}
		targets := deliverer.Targets(cfg)
		at := slices.IndexFunc(targets, func(t Target) bool { return strings.EqualFold(t.Kind, kind) })
		if at < 0 {
			continue
		}
		if starter, ok := registrant.(Starter); ok {
			if service := starter.Service(); r.marked(service.Name) {
				return service.Title + " was stopped by a user, so deliveries to " + kind + " are waiting until it is started."
			}
		}
		if ready := targets[at].Ready; ready != nil {
			return ready(cfg)
		}
		return ""
	}
	return ""
}

// unready reports whether address waits only because its target cannot send from this process, as opposed to a stopped service.
func (r *Runner) unready(cfg *config.Config, address string) bool {
	kind, _, _ := strings.Cut(address, ":")
	target := r.target(cfg, kind)
	return target != nil && target.Ready != nil && target.Ready(cfg) != ""
}

// Wake runs the delivery keeper now, for a target that just became ready, such as a chat app that reconnected, so the deliveries
// waiting on it go out without waiting for the next sweep.
func (r *Runner) Wake() {
	r.nudge()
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
	return errors.As(err, &p) || isGone(err)
}

// partly wraps the note of a delivery whose payload arrived while a part of it did not, such as an attachment that was withheld or
// failed to upload after the text posted.
type partly struct{ error }

func (p partly) Unwrap() error { return p.error }

// Partly marks a delivery whose payload arrived while part of it did not, with err saying which part. The delivery is recorded as
// delivered and never sent again, so nothing posts twice, and the note is kept on it and reported as the delivery's problem.
func Partly(err error) error {
	if err == nil {
		return nil
	}
	return partly{err}
}

func isPartly(err error) bool {
	_, ok := errors.AsType[partly](err)
	return ok
}

// unconfirmed wraps a delivery error after which the payload may still have reached the target.
type unconfirmed struct{ error }

func (u unconfirmed) Unwrap() error { return u.error }

// Unconfirmed marks err as a send that may have landed, such as a timeout or a lost answer after the request left. The delivery is
// recorded as unknown and never retried, so a replay cannot post it twice. Keyed targets deduplicate by ID and are retried anyway.
func Unconfirmed(err error) error {
	if err == nil {
		return nil
	}
	return unconfirmed{err}
}

func isUnconfirmed(err error) bool {
	_, ok := errors.AsType[unconfirmed](err)
	return ok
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
	// Dropped reports that someone dropped the delivery before it was sent, such as by stopping the run that queued it, so nothing
	// refused it.
	Dropped bool `json:"dropped,omitempty"`
	// State is the delivery's row state in the delivery queue (DeliveryWaiting, DeliverySending, DeliveryDelivered, DeliveryFailed or
	// DeliveryUnknown), or empty for a delivery the queue does not hold, such as one retried only in memory because the queue could not
	// be saved.
	State string `json:"state,omitempty"`
}

// Settled reports whether no further delivery attempts will occur.
func (s Sending) Settled() bool {
	return s.Delivered || s.Unknown || s.Next.IsZero() && s.Held == ""
}

// Resendable reports whether Resend accepts the delivery: one the delivery queue holds as failed or as of unknown outcome.
func (s Sending) Resendable() bool {
	return s.ID != "" && (s.State == DeliveryFailed || s.State == DeliveryUnknown)
}

// Droppable reports whether Drop accepts the delivery: one the delivery queue holds waiting for a try.
func (s Sending) Droppable() bool {
	return s.ID != "" && s.State == DeliveryWaiting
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
	// each receives the final state of every parcel once all settle, for Send.
	each func(sent []Sending)
}

// Deliver queues and sends delivery to every address in addresses. Deliveries persist to disk before the first attempt so retries survive
// restarts. Paused profiles and stopped services hold deliveries without retrying, and settled is called in-process once all parcels finish.
func (r *Runner) Deliver(run *Run, cfg *config.Config, addresses string, delivery Delivery, settled func(problems string)) {
	r.deliver(&batch{id: strs.Random(12), profile: cfg.Profile(), run: run, settled: settled}, cfg, addresses, delivery)
}

// Send is Deliver reporting the final state of the delivery to each address, in address order, once every one settles, so a caller can
// tell which destinations refused it. A delivery that addresses nowhere but local reports an empty list at once.
func (r *Runner) Send(run *Run, cfg *config.Config, addresses string, delivery Delivery, settled func(sent []Sending)) {
	r.deliver(&batch{id: strs.Random(12), profile: cfg.Profile(), run: run, each: settled}, cfg, addresses, delivery)
}

// Problems formats the user-facing problems of the settled deliveries in sent: each failure, and each delivery that arrived incomplete.
// It is empty when every delivery arrived whole.
func Problems(sent []Sending) string {
	var out []string
	for _, sending := range sent {
		switch {
		case !sending.Delivered:
			out = append(out, Problem(sending.Address, sending.Err))
		case sending.Err != "":
			out = append(out, Partial(sending.Address, sending.Err))
		}
	}
	return strings.Join(out, " ")
}

// Expand returns the addresses in a comma list with All replaced by the home destinations it reaches now and duplicates dropped.
func (r *Runner) Expand(cfg *config.Config, addresses string) []string {
	return r.expand(cfg, Split(addresses))
}

// Reaches returns the destination an address reaches, as the target kind and the chat its suffix resolves to, so two addresses can be
// compared for reaching the same chat. It returns the address itself for a reserved keyword or an unknown target kind.
func (r *Runner) Reaches(cfg *config.Config, address string) string {
	kind, rest, _ := strings.Cut(address, ":")
	target := r.target(cfg, kind)
	if target == nil {
		return address
	}
	key, _ := deadKey(cfg, target, rest)
	return key
}

// deliver queues and sends the batch's delivery to every address in addresses.
func (r *Runner) deliver(call *batch, cfg *config.Config, addresses string, delivery Delivery) {
	if r.queue(call, cfg, addresses, delivery) {
		r.send(call, cfg)
	}
}

// queue saves the batch's delivery to every address in addresses before anything is sent, reserving each deliverable row for this
// process so another process's keeper leaves it to the first try here. It reports whether the batch has rows left for send; a batch
// with nothing to send, or one that could not be saved and went to in-memory retries, is settled or handled here.
func (r *Runner) queue(call *batch, cfg *config.Config, addresses string, delivery Delivery) bool {
	run, settled := call.run, call.settled
	held, now := r.Held(call.profile), time.Now()
	reached, fanned := r.spread(cfg, Split(addresses))
	for _, address := range reached {
		if address == Local {
			continue
		}
		p := &parcel{id: strs.Random(16), batch: call.id, source: delivery.Source, origin: delivery.Origin, title: delivery.Title, address: address,
			delivery: delivery, keyed: r.keyed(cfg, address), created: now}
		if run != nil {
			p.run = run.ID
		}
		p.delivery.ID, p.delivery.Spread = p.id, fanned[address]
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
		if call.each != nil {
			call.each(nil)
		}
		return false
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
		return false
	}
	return true
}

// send makes the first try of every queued row of the batch that is not held, claiming each row from its reservation first, then
// settles the batch or leaves it to background retries.
func (r *Runner) send(call *batch, cfg *config.Config) {
	ctx := context.Background()
	if call.run != nil {
		ctx = context.WithoutCancel(call.run.ctx)
	}
	for _, p := range call.parcels {
		if p.sending.Held != "" {
			continue
		}
		if r.claimOwn(cfg, p) {
			r.tried(cfg, p, r.deliverOne(ctx, cfg, p.address, p.delivery))
		}
	}
	r.settleBatch(call)
	r.nudge()
}

// tried updates the delivery queue, ledger, and in-memory Sending state after an attempt, notifying followers and users on permanent failure.
func (r *Runner) tried(cfg *config.Config, p *parcel, err error) Sending {
	now := time.Now()
	sending := Sending{ID: p.id, Address: p.address, Tries: p.tries + 1, Delivered: err == nil || isPartly(err), Failure: p.delivery.Failure}
	state, status, outcome := DeliveryDelivered, AttemptCompleted, OutcomeDelivered
	switch {
	case isPartly(err):
		// The payload arrived, so it is never sent again; the note says which part did not.
		sending.Err = strs.Full(keptError(cfg.Profile(), err.Error()))
	case err != nil:
		sending.Err = strs.Full(keptError(cfg.Profile(), err.Error()))
		state, status, outcome = DeliveryFailed, AttemptFailed, OutcomeGivenUp
		wait := backoff(cfg, sending.Tries, err)
		giveUp := cfg.GetDuration(runnerconfig.DeliveryGiveUp)
		switch {
		case isUnconfirmed(err) && !p.keyed:
			state, status, outcome, sending.Unknown = DeliveryUnknown, AttemptUnknown, OutcomeUnknown, true
			sending.Err += " It may have arrived, so it was not sent again to avoid a duplicate."
		case isPermanent(err):
		case sending.Tries >= cfg.GetInt(runnerconfig.DeliveryTries):
			sending.Err += " Abandoned after " + strs.Count(sending.Tries, "try") + "."
		case giveUp > 0 && now.Add(wait).Sub(p.created) > giveUp:
			sending.Err += " Abandoned after exceeding the " + strs.Span(giveUp) + " retry window."
		default:
			state, outcome, sending.Next = DeliveryWaiting, OutcomeWaiting, now.Add(wait)
		}
	}
	sending.State = state
	r.ledgered(cfg.Profile(), "delivery", func(tx *sql.Tx) error {
		if _, err := tx.Exec(`UPDATE deliveries SET state = ?, tries = ?, next_at = ?, error = ?, updated_at = ?, owner = '', pid = 0
			WHERE id = ? AND state = ?`, state, sending.Tries, stamp(sending.Next), sending.Err, stamp(now), p.id, DeliverySending); err != nil {
			return err
		}
		if _, err := tx.Exec("UPDATE attempts SET status = ?, finished_at = ?, error = ?, outcome = ? WHERE id = ? AND status = ?", status,
			stamp(now), sending.Err, outcome, p.attempt, AttemptClaimed); err != nil {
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
	switch {
	case state == DeliveryFailed:
		r.Tell(cfg, "Delivery failed for "+strs.Filled(p.title, "a run")+". "+Problem(p.address, sending.Err))
	case state == DeliveryUnknown:
		r.Tell(cfg, "Delivery status for "+strs.Filled(p.title, "a run")+" to "+p.address+" is unknown. "+sending.Err)
	case sending.Err != "":
		r.Tell(cfg, "Delivery for "+strs.Filled(p.title, "a run")+" was incomplete. "+Partial(p.address, sending.Err))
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
	if open {
		return
	}
	if call.settled != nil {
		call.settled(r.undelivered(sendings))
	}
	if call.each != nil {
		r.mu.Lock()
		sent := make([]Sending, len(sendings))
		for i, sending := range sendings {
			sent[i] = *sending
		}
		r.mu.Unlock()
		call.each(sent)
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
	sent := make([]Sending, len(sendings))
	for i, sending := range sendings {
		sent[i] = *sending
	}
	r.mu.Unlock()
	return Problems(sent)
}

// Problem formats a user-facing delivery failure message for address and reason.
func Problem(address, why string) string {
	return "Delivery to " + address + " failed. " + strs.Full(why)
}

// Partial formats a user-facing message for a delivery to address that arrived without the part why describes.
func Partial(address, why string) string {
	return "Delivery to " + address + " arrived incomplete. " + strs.Full(why)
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
	sending := Sending{ID: p.id, Address: p.address, Tries: p.sending.Tries + 1, Delivered: err == nil || isPartly(err),
		Failure: p.delivery.Failure}
	if err != nil {
		sending.Err = strs.Full(err.Error())
		switch {
		case isPartly(err):
		case isUnconfirmed(err) && !p.keyed:
			sending.Unknown = true
			sending.Err += " It may have arrived, so it was not sent again to avoid a duplicate."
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
	switch {
	case err != nil && sending.Delivered:
		r.Tell(cfg, "Delivery for "+strs.Filled(p.title, "a run")+" was incomplete. "+Partial(p.address, sending.Err))
	case err != nil && sending.Next.IsZero():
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
