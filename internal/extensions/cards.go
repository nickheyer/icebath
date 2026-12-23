package extensions

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"google.golang.org/protobuf/proto"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	protocolv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/extensions/protocol/v1"
)

// Card limits: text length, directive attribute count and encoded size, and new cards per extension and conversation per window.
const (
	cardText     = 2000
	cardAttrs    = 16
	cardAttrSize = 2048
	cardBurst    = 6
	cardWindow   = time.Minute
	// Posted cards remembered per extension for duplicate receipts, and how long one is remembered.
	cardsKept = 2000
	cardKeep  = 30 * 24 * time.Hour
)

var (
	cardID       = lazyRegexp(`^[A-Za-z0-9_-]{1,64}$`)
	cardRenderer = lazyRegexp(`^[a-z][a-z0-9-]{0,63}$`)
	cardAttr     = lazyRegexp(`^[a-z][A-Za-z0-9_-]{0,63}$`)
)

// lazyRegexp compiles expr the first time it is asked for and returns that regexp on every call.
func lazyRegexp(expr string) func() *regexp.Regexp {
	return sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(expr) })
}

// Card is a display-only card an extension posts into a conversation. It never starts an agent reply: the model only sees Line.
type Card struct {
	// Extension name and display title.
	Extension, Title string
	// Target session or chat place; exactly one is set.
	Session, Place string
	ID, Text       string
	// Renderer directive name and attributes, or empty.
	Directive string
	Attrs     map[string]string
	// Line written for the model in place of the card: the extension name and an opaque reference derived from the card id.
	Line string
}

// Carder admits extension cards into conversations it holds. served is false when the target is not one this carder holds, so the next
// carder is asked. A *Refusal error is passed to the extension as its code.
type Carder interface {
	PostCard(ctx context.Context, cfg *config.Config, card Card) (served bool, err error)
}

// cardLine returns the line the model sees for a card: the extension name and a reference hashed from the extension and card id, so retries
// keep the same reference and the extension's own id text never reaches the model.
func cardLine(extension, id string) string {
	identity, _ := json.Marshal([]string{extension, id})
	sum := sha256.Sum256(identity)
	return "[" + extension + " posted a card " + hex.EncodeToString(sum[:])[:16] + "]"
}

// postedCard is one card a profile's extension posted, kept for duplicate receipts.
type postedCard struct {
	Digest string    `json:"digest"`
	At     time.Time `json:"at"`
}

// cardBook holds posting order and rate windows for cards in flight in this process.
type cardBook struct {
	mu     sync.Mutex
	locks  map[string]*cardLock
	recent map[string][]time.Time
}

// cardLock serializes the card posts of one extension to one conversation; held counts the posts using it.
type cardLock struct {
	sync.Mutex
	held int
}

// hold locks the posts of key and returns the release, which drops the lock once no post uses it.
func (b *cardBook) hold(key string) func() {
	b.mu.Lock()
	if b.locks == nil {
		b.locks = map[string]*cardLock{}
	}
	l := b.locks[key]
	if l == nil {
		l = &cardLock{}
		b.locks[key] = l
	}
	l.held++
	b.mu.Unlock()
	l.Lock()
	return func() {
		l.Unlock()
		b.mu.Lock()
		defer b.mu.Unlock()
		if l.held--; l.held == 0 {
			delete(b.locks, key)
		}
	}
}

// full reports whether key already posted cardBurst new cards within the rate window.
func (b *cardBook) full(key string, now time.Time) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	stamps := slices.DeleteFunc(b.recent[key], func(at time.Time) bool { return now.Sub(at) >= cardWindow })
	if len(stamps) == 0 {
		delete(b.recent, key)
	} else {
		b.recent[key] = stamps
	}
	return len(stamps) >= cardBurst
}

// spend records a new card for key; only the post that delivered a new card spends a slot.
func (b *cardBook) spend(key string, now time.Time) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.recent == nil {
		b.recent = map[string][]time.Time{}
	}
	b.recent[key] = append(b.recent[key], now)
}

// cardsFile returns the record of cards extension name posted in cfg's profile.
func cardsFile(cfg *config.Config, name string) string {
	return filepath.Join(stateFolder(cfg, name), "cards.json")
}

// cardFailed returns a CardPosted refusal; certain is false only for codes after which the card may have landed.
func cardFailed(code, detail string) *protocolv1.CardPosted {
	return &protocolv1.CardPosted{Error: code, Detail: detail, Certain: code != "post_failed"}
}

// postCard serves PostCard: it checks consent, the card, and the target, answers an unchanged retry as a duplicate, and hands a new card to
// the first carder that holds the target.
func (h *Extensions) postCard(ctx context.Context, asker Asker, request proto.Message) (proto.Message, error) {
	asked := request.(*protocolv1.PostCard)
	e := asker.Extension
	text := asked.GetText()
	if strings.TrimSpace(text) == "" || utf8.RuneCountInString(text) > cardText {
		return cardFailed("invalid_card", "Card text must be 1 to 2000 characters."), nil
	}
	id := asked.GetId()
	if id == "" {
		var raw [8]byte
		rand.Read(raw[:])
		id = hex.EncodeToString(raw[:])
	}
	if !cardID().MatchString(id) {
		return cardFailed("invalid_card", "A card id is 1 to 64 letters, digits, dashes, or underscores."), nil
	}
	directive := asked.GetDirective()
	if directive != nil {
		attrs := directive.GetAttrs()
		encoded, _ := json.Marshal(attrs)
		switch {
		case !cardRenderer().MatchString(directive.GetName()):
			return cardFailed("invalid_card", "A directive name is a lowercase letter followed by up to 63 lowercase letters, digits, or dashes."), nil
		case len(attrs) > cardAttrs || len(encoded) > cardAttrSize:
			return cardFailed("invalid_card", "A directive takes at most 16 attributes and 2048 characters of them."), nil
		}
		attrPattern := cardAttr()
		for key := range attrs {
			if !attrPattern.MatchString(key) {
				return cardFailed("invalid_card", "Directive attribute "+key+" is not a valid name."), nil
			}
		}
	}
	session, place := asked.GetSession(), strings.TrimSpace(asked.GetPlace())
	switch {
	case session != "" && place != "":
		return cardFailed("invalid_target", "Pass a session or a place, not both."), nil
	case session == "" && place == "":
		if session = asker.Session(); session == "" {
			return cardFailed("no_conversation", "Name a session or a place; the request does not come from a call made for a session."), nil
		}
	}
	if session != "" {
		if err := asker.Owned(ctx, session); err != nil {
			return cardFailed("no_conversation", "Session "+session+" is not a session of this profile."), nil
		}
	}
	card := Card{Extension: e.Name, Title: e.Title(), Session: session, Place: place, ID: id, Text: text, Line: cardLine(e.Name, id)}
	if directive != nil {
		card.Directive, card.Attrs = directive.GetName(), directive.GetAttrs()
	}
	digest := cardDigest(card)
	where := session
	if where == "" {
		where = "place:" + place
	}
	key := asker.Config.Profile() + "\x00" + e.Name + "\x00" + where
	defer h.cards.hold(key)()
	path := cardsFile(asker.Config, e.Name)
	record := where + "\x00" + id
	kept, _ := fsx.ReadJSON[map[string]postedCard](path)
	if seen, ok := kept[record]; ok {
		if seen.Digest != digest {
			return cardFailed("card_conflict", "Card "+id+" was posted with different content."), nil
		}
		return &protocolv1.CardPosted{Ok: true, Id: id, Status: "duplicate", Certain: true}, nil
	}
	if h.cards.full(key, time.Now()) {
		return cardFailed("rate_limited", "More than 6 cards in a minute for this conversation. Try again shortly."), nil
	}
	served, err := h.CarryCard(ctx, asker.Config, card)
	switch refusal, coded := errors.AsType[*Refusal](err); {
	case coded:
		return cardFailed(refusal.Code, refusal.Detail), nil
	case err != nil:
		return cardFailed("post_failed", err.Error()), nil
	case !served:
		return cardFailed("unavailable", "No conversation in this process can show cards for that target."), nil
	}
	h.cards.spend(key, time.Now())
	if err := fsx.UpdateJSON(path, 0o600, func(cards *map[string]postedCard) error {
		if *cards == nil {
			*cards = map[string]postedCard{}
		}
		(*cards)[record] = postedCard{Digest: digest, At: time.Now()}
		pruneCards(*cards)
		return nil
	}); err != nil {
		return &protocolv1.CardPosted{Ok: true, Id: id, Status: "queued", Certain: true, Detail: "The card was posted, but its duplicate record " +
			"could not be saved: " + err.Error()}, nil
	}
	return &protocolv1.CardPosted{Ok: true, Id: id, Status: "queued", Certain: true}, nil
}

// CarryCard hands card to the first carder that holds its target. A carder that resolves a chat place to its session hands the card on
// through it again with Session set.
func (h *Extensions) CarryCard(ctx context.Context, cfg *config.Config, card Card) (bool, error) {
	for _, carder := range every[Carder](&h.Registry) {
		served, err := carder.PostCard(ctx, cfg, card)
		if served || err != nil {
			return served, err
		}
	}
	return false, nil
}

// cardDigest fingerprints the content of a card so a retry with other content under the same id is caught.
func cardDigest(card Card) string {
	encoded, _ := json.Marshal(struct {
		Text      string            `json:"text"`
		Directive string            `json:"directive,omitempty"`
		Attrs     map[string]string `json:"attrs,omitempty"`
	}{card.Text, card.Directive, card.Attrs})
	sum := sha256.Sum256(encoded)
	return hex.EncodeToString(sum[:])
}

// pruneCards drops records older than cardKeep, then the oldest past cardsKept.
func pruneCards(cards map[string]postedCard) {
	now := time.Now()
	for key, card := range cards {
		if now.Sub(card.At) > cardKeep {
			delete(cards, key)
		}
	}
	if len(cards) <= cardsKept {
		return
	}
	keys := make([]string, 0, len(cards))
	for key := range cards {
		keys = append(keys, key)
	}
	slices.SortFunc(keys, func(a, b string) int { return cards[a].At.Compare(cards[b].At) })
	for _, key := range keys[:len(cards)-cardsKept] {
		delete(cards, key)
	}
}
