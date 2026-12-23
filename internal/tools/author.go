package tools

import (
	"context"
	"os"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

const (
	// MaxAuthorField is the maximum rune length for an author's ID or display name.
	MaxAuthorField = 200
	// MaxHops is the upper bound on consecutive bot-to-bot message hops tracked in Author.Hops.
	MaxHops = 1000
)

// Author identifies the sender of a message: a chat user, a local or remote bot, or a relayed teammate.
type Author struct {
	// Format: "bot:<profile>" for local bots, "bot:<origin>/<profile>" for remote bots, or the chat platform user ID.
	ID   string `json:"id,omitempty"`
	Name string `json:"name,omitempty"`
	Bot  bool   `json:"bot,omitempty"`
	// Consecutive bot-to-bot message hops preceding this message (0 for non-bot origins).
	Hops int `json:"hops,omitempty"`
}

// authorKey carries the external sender of the current turn or command in a context.
type authorKey struct{}

// WithAuthor returns ctx carrying the external sender of the current turn or command, or ctx unchanged for a zero author (the local
// user or a client).
func WithAuthor(ctx context.Context, author Author) context.Context {
	if author == (Author{}) {
		return ctx
	}
	return context.WithValue(ctx, authorKey{}, author)
}

// AuthorOf returns the external sender carried by ctx, or a zero Author.
func AuthorOf(ctx context.Context) Author {
	author, _ := ctx.Value(authorKey{}).(Author)
	return author
}

// guardKey stores why the sender of the current command cannot relax session-wide protections.
type guardKey struct{}

// WithGuard attaches a session-protection guard reason to ctx for shared-chat senders, restricted senders, or chat-scheduled runs.
// An empty why leaves ctx unchanged so nested commands keep their existing guard.
func WithGuard(ctx context.Context, why string) context.Context {
	if why = strings.TrimSpace(why); why == "" {
		return ctx
	}
	return context.WithValue(ctx, guardKey{}, why)
}

// GuardOf returns why the current command sender cannot relax session-wide protections (such as risky-command approvals or writable
// folders), or "" when allowed. Commands that weaken a protection refuse with this message, while re-enabling protections ignores it.
func GuardOf(ctx context.Context) string {
	why, _ := ctx.Value(guardKey{}).(string)
	return why
}

// CleanAuthor sanitizes an untrusted author record, clamping hops to [1, MaxHops] and qualifying bare bot:<profile> IDs with origin.
// Returns false if both ID and Name are empty after cleaning.
func CleanAuthor(id, name string, bot bool, hops int, origin string) (Author, bool) {
	author := Author{ID: authorField(id), Name: authorField(name), Bot: bot}
	if author.ID == "" && author.Name == "" {
		return Author{}, false
	}
	if hops > 0 && hops <= MaxHops {
		author.Hops = hops
	}
	if origin = authorField(origin); origin != "" && strings.HasPrefix(author.ID, "bot:") && !strings.Contains(author.ID, "/") {
		author.ID = authorField(BotID(strings.TrimPrefix(author.ID, "bot:"), origin))
	}
	return author, true
}

// BotID formats a bot author ID as "bot:<profile>" locally, or "bot:<origin>/<profile>" when origin is non-empty.
func BotID(profile, origin string) string {
	if origin = strings.TrimSpace(origin); origin != "" {
		return "bot:" + origin + "/" + profile
	}
	return "bot:" + profile
}

// LocalOrigin returns the sanitized local hostname (with slashes removed) for qualifying bot IDs, or "" on error.
func LocalOrigin() string {
	host, err := os.Hostname()
	if err != nil {
		return ""
	}
	return strings.ReplaceAll(authorField(host), "/", "")
}

// Key returns the routing key "a2a:<id>" for a bot with an ID, or "" for human users and unidentified bots.
func (a Author) Key() string {
	if !a.Bot || a.ID == "" {
		return ""
	}
	return "a2a:" + a.ID
}

// authorField strips control, surrogate, private-use, unassigned, and invalid UTF-8 runes while preserving format joiners,
// then trims whitespace and truncates to MaxAuthorField runes.
func authorField(text string) string {
	var kept strings.Builder
	for i := 0; i < len(text); {
		r, size := utf8.DecodeRuneInString(text[i:])
		i += size
		broken := r == utf8.RuneError && size == 1
		unassigned := !unicode.In(r, unicode.L, unicode.M, unicode.N, unicode.P, unicode.S, unicode.Z, unicode.C)
		if broken || unassigned || unicode.In(r, unicode.Cc, unicode.Cs, unicode.Co) {
			continue
		}
		kept.WriteRune(r)
	}
	return strs.Head(strings.TrimSpace(kept.String()), MaxAuthorField)
}
