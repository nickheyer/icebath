// Package preview answers link previews for pull requests and issues a person pastes: one validated reference in, a small normalized
// card out. Answers are cached in memory (bounded, kept by state), concurrent lookups of one link share one upstream request, and every
// upstream source spends only a small budget so the person's own quota stays for real work. Cache, in-flight and budget keys carry the
// requesting profile, so one profile's answer or failure never masks another's.
package preview

import (
	"container/list"
	"context"
	"errors"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/rs/zerolog/log"
)

// Kind names what a failed lookup stands for, so a caller can answer with the matching status.
type Kind int

const (
	// Invalid means the reference itself is malformed.
	Invalid Kind = iota + 1
	// Missing means the item does not exist or the credentials cannot see it.
	Missing
	// Unlinked means the source is not set up for the profile, or rejected its credentials.
	Unlinked
	// Limited means the source's rate limit, or this preview budget, keeps the lookup from going out.
	Limited
	// Down means the source failed or could not be reached.
	Down
)

// Failure is a lookup failure with a complete sentence a person can read. It never carries a credential.
type Failure struct {
	Kind   Kind
	Detail string
}

func (f *Failure) Error() string { return f.Detail }

// Lookup limits shared by every source.
const (
	// cacheMost bounds each source's cache.
	cacheMost = 256
	// lanes is how many upstream lookups run at once per source; more wait for a free lane.
	lanes = 4
	// excerptMost is the longest excerpt in characters, and excerptScan the most description characters scanned for it.
	excerptMost = 280
	excerptScan = 8192
	// coolLeast and coolMost bound a rate-limit cooldown.
	coolLeast = time.Minute
	coolMost  = time.Hour
	// reserveShare is the share of a source's quota below which previews stop going upstream until it resets.
	reserveShare = 0.10
)

// Previews answers pull request and issue previews for every profile of the process.
type Previews struct {
	pulls  *board[PullRequest]
	issues *board[Issue]
	budget *budget
	// tokens caches the gh command's sign-in per profile.
	tokens *tokens
}

// New returns an empty Previews.
func New() *Previews {
	return &Previews{pulls: newBoard[PullRequest](), issues: newBoard[Issue](), budget: &budget{buckets: map[string]bucket{},
		cool: map[string]time.Time{}}, tokens: &tokens{known: map[string]token{}, flights: map[string]*tokenFlight{}}}
}

// Clear forgets every cached answer, sign-in, budget and cooldown.
func (p *Previews) Clear() {
	p.pulls.clear()
	p.issues.clear()
	p.budget.clear()
	p.tokens.clear()
}

// upstream is a failed upstream call. limited marks a rate-limited answer and cool is how long to stay away (zero when an existing
// cooldown already covers it).
type upstream struct {
	status  int
	limited bool
	cool    time.Duration
	// reason refines a Linear answer (unconfigured, mismatch, ambiguous).
	reason string
}

func (u *upstream) Error() string { return "upstream answered " + strconv.Itoa(u.status) }

// limitedFor returns a rate-limited failure that cools down for cool.
func limitedFor(status int, cool time.Duration) *upstream {
	return &upstream{status: status, limited: true, cool: cool}
}

// entry is one cached answer: a card or a failure, good until until.
type entry[T any] struct {
	key   string
	until time.Time
	card  *T
	fail  *Failure
}

// flight is a lookup in progress that later callers of the same key wait on.
type flight[T any] struct {
	done chan struct{}
	card *T
	fail *Failure
}

// board is one source's bounded cache, its in-flight lookups and its lanes.
type board[T any] struct {
	mu      sync.Mutex
	order   *list.List
	entries map[string]*list.Element
	flights map[string]*flight[T]
	lanes   chan struct{}
}

func newBoard[T any]() *board[T] {
	return &board[T]{order: list.New(), entries: map[string]*list.Element{}, flights: map[string]*flight[T]{}, lanes: make(chan struct{}, lanes)}
}

// claim returns a fresh cached answer (hit true), or the expired card kept for rate-limited answers, the flight to wait on or lead,
// and whether the caller leads it.
func (b *board[T]) claim(key string, now time.Time) (hit bool, card *T, fail *Failure, expired *T, f *flight[T], leader bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if element, ok := b.entries[key]; ok {
		e := element.Value.(*entry[T])
		if e.until.After(now) {
			b.order.MoveToFront(element)
			return true, e.card, e.fail, nil, nil, false
		}
		// An expired card stays cached: it answers while the source is out of budget or cooling down.
		expired = e.card
	}
	if f, ok := b.flights[key]; ok {
		return false, nil, nil, expired, f, false
	}
	f = &flight[T]{done: make(chan struct{})}
	b.flights[key] = f
	return false, nil, nil, expired, f, true
}

// store caches an answer for keep, evicting the least recently used answers past the bound.
func (b *board[T]) store(key string, card *T, fail *Failure, keep time.Duration, now time.Time) {
	b.mu.Lock()
	defer b.mu.Unlock()
	e := &entry[T]{key: key, until: now.Add(keep), card: card, fail: fail}
	if element, ok := b.entries[key]; ok {
		element.Value = e
		b.order.MoveToFront(element)
	} else {
		b.entries[key] = b.order.PushFront(e)
	}
	for b.order.Len() > cacheMost {
		oldest := b.order.Back()
		b.order.Remove(oldest)
		delete(b.entries, oldest.Value.(*entry[T]).key)
	}
}

// land finishes a flight with its outcome and wakes every waiter.
func (b *board[T]) land(key string, f *flight[T], card *T, fail *Failure) {
	b.mu.Lock()
	if b.flights[key] == f {
		delete(b.flights, key)
	}
	b.mu.Unlock()
	f.card, f.fail = card, fail
	close(f.done)
}

func (b *board[T]) clear() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.order.Init()
	clear(b.entries)
	clear(b.flights)
}

// look answers key from the cache, a shared flight, or resolve. Cache hits and waiters never take a lane: only the leader's upstream
// lookup does. The leader resolves on its own goroutine with a context detached from its caller and bounded by wait, so a cancelled
// caller never poisons the answer the others wait for. resolve returns the card and how long to keep it, or a failure and how long to
// keep that (zero: never cached, the expired card answers instead when there is one).
func (b *board[T]) look(ctx context.Context, key string, wait time.Duration, down *Failure,
	resolve func(ctx context.Context, expired *T) (*T, *Failure, time.Duration)) (*T, error) {
	hit, card, fail, expired, f, leader := b.claim(key, time.Now())
	if hit {
		return answer(card, fail)
	}
	if leader {
		detached, cancel := context.WithTimeout(context.WithoutCancel(ctx), wait)
		go func() {
			defer cancel()
			card, fail := b.lead(detached, key, down, expired, resolve)
			b.land(key, f, card, fail)
		}()
	}
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case <-f.done:
		return answer(f.card, f.fail)
	case <-timer.C:
		return nil, down
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// lead waits for a free lane and runs resolve, caching what it says to keep and turning a panic into a short-lived outage. A lookup
// that finds no free lane before ctx ends answers down and is not cached.
func (b *board[T]) lead(ctx context.Context, key string, down *Failure, expired *T,
	resolve func(ctx context.Context, expired *T) (*T, *Failure, time.Duration)) (card *T, fail *Failure) {
	select {
	case b.lanes <- struct{}{}:
		defer func() { <-b.lanes }()
	case <-ctx.Done():
		return nil, down
	}
	defer func() {
		if recovered := recover(); recovered != nil {
			log.Error().Str("lookup", key).Interface("panic", recovered).Msg("A link preview lookup failed unexpectedly")
			card, fail = nil, down
			b.store(key, nil, down, errorKeep, time.Now())
		}
	}()
	card, fail, keep := resolve(ctx, expired)
	if keep > 0 {
		b.store(key, card, fail, keep, time.Now())
	}
	return card, fail
}

// errorKeep is how long a failure that is not a missing item is cached.
const errorKeep = time.Minute

// answer returns a copy of card, or fail as an error.
func answer[T any](card *T, fail *Failure) (*T, error) {
	if fail != nil {
		return nil, fail
	}
	copied := *card
	return &copied, nil
}

// bucket is a token bucket: tokens left and when it was last refilled.
type bucket struct {
	tokens float64
	at     time.Time
}

// rate is a bucket's burst and refill per second.
type rate struct {
	burst, refill float64
}

// budget holds every source's buckets and cooldowns, keyed by source, credential path and profile.
type budget struct {
	mu      sync.Mutex
	buckets map[string]bucket
	cool    map[string]time.Time
}

// admit charges one upstream lookup to key, refusing while it cools down or is over budget.
func (b *budget) admit(key string, r rate) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	now := time.Now()
	if b.cool[key].After(now) {
		return false
	}
	held, ok := b.buckets[key]
	if !ok {
		held = bucket{tokens: r.burst, at: now}
	}
	held.tokens = min(r.burst, held.tokens+max(0, now.Sub(held.at).Seconds())*r.refill)
	held.at = now
	if held.tokens < 1 {
		b.buckets[key] = held
		return false
	}
	held.tokens--
	b.buckets[key] = held
	return true
}

// cooling reports whether key is cooling down.
func (b *budget) cooling(key string) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.cool[key].After(time.Now())
}

// coolFor keeps lookups charged to key away from upstream for d, never shortening a longer cooldown.
func (b *budget) coolFor(key string, d time.Duration) {
	if d <= 0 {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if until := time.Now().Add(d); until.After(b.cool[key]) {
		b.cool[key] = until
	}
}

func (b *budget) clear() {
	b.mu.Lock()
	defer b.mu.Unlock()
	clear(b.buckets)
	clear(b.cool)
}

// upstreamCall runs call, starting key's cooldown when the answer was rate limited.
func (b *budget) upstreamCall(key string, call func() error) error {
	err := call()
	if u, ok := errors.AsType[*upstream](err); ok && u.cool > 0 {
		b.coolFor(key, u.cool)
	}
	return err
}

// clamp bounds a cooldown.
func clamp(d time.Duration) time.Duration {
	return min(coolMost, max(coolLeast, d))
}

// Patterns that strip markup from a description excerpt. RE2 runs in linear time, and the bounds keep a match from spanning a whole
// unclosed description.
var (
	imageMark    = compiled(`!\[[^\]\n]{0,256}\]\([^)\s]{0,512}\)`)
	linkMark     = compiled(`\[([^\]\n]{1,256})\]\([^)\s]{0,512}\)`)
	tagMark      = compiled(`</?[A-Za-z][^>]{0,256}>`)
	headingMark  = compiled(`(?m)^\s{0,3}#{1,6}(?:\s.*)?$`)
	emphasisMark = compiled("(\\*\\*|__|`)")
)

// compiled returns an accessor that compiles expr on first use and returns the same regexp on every call.
func compiled(expr string) func() *regexp.Regexp {
	return sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(expr) })
}

// uncomment removes HTML comments in one pass, dropping a trailing unclosed opener and what follows it.
func uncomment(text string) string {
	var out strings.Builder
	for {
		start := strings.Index(text, "<!--")
		if start < 0 {
			out.WriteString(text)
			return out.String()
		}
		out.WriteString(text[:start])
		end := strings.Index(text[start+4:], "-->")
		if end < 0 {
			return out.String()
		}
		out.WriteByte(' ')
		text = text[start+4+end+3:]
	}
}

// Excerpt returns a short plain-text excerpt of a description: comments, images, link targets, tags, headings and emphasis removed,
// whitespace collapsed, cut on a word at 280 characters.
func Excerpt(body string) string {
	if strings.TrimSpace(body) == "" {
		return ""
	}
	text := uncomment(head(body, excerptScan))
	text = imageMark().ReplaceAllString(text, " ")
	text = linkMark().ReplaceAllString(text, "$1")
	text = tagMark().ReplaceAllString(text, " ")
	text = headingMark().ReplaceAllString(text, "")
	text = emphasisMark().ReplaceAllString(text, "")
	text = strings.Join(strings.Fields(text), " ")
	if utf8.RuneCountInString(text) <= excerptMost {
		return text
	}
	// The three dots that mark the cut count toward the longest excerpt.
	const mark = "..."
	cut := head(text, excerptMost-len(mark))
	if space := strings.LastIndexByte(cut, ' '); space > 0 {
		if trimmed := strings.TrimRight(cut[:space], " ,;:.-"); trimmed != "" {
			cut = trimmed
		}
	}
	return cut + mark
}

// head returns the first n runes of s.
func head(s string, n int) string {
	i := 0
	for ; n > 0 && i < len(s); n-- {
		_, size := utf8.DecodeRuneInString(s[i:])
		i += size
	}
	return s[:i]
}
