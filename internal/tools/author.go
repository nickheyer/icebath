package tools

import (
	"os"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/nickheyer/icebath/v2/pkg/strs"
)

const (
	// Most characters an author's id or name keeps
	MaxAuthorField = 200
	// Most messages bots may send one another in a row that an author's hops count
	MaxHops = 1000
)

// Who wrote the message a turn answers, read per turn: a chat app's user, a bot of this or another install, or a relayed teammate
type Author struct {
	// bot:<profile> for a bot of this install, bot:<origin>/<profile> for one of another, the chat app's user id elsewhere
	ID   string `json:"id,omitempty"`
	Name string `json:"name,omitempty"`
	Bot  bool   `json:"bot,omitempty"`
	// Messages bots sent one another in a row up to this one, 0 for a message no chain of bots carried
	Hops int `json:"hops,omitempty"`
}

// The author of an untrusted record of one, such as a relay or another install hands over: the id, name and origin cleaned, hops kept only
// from 1 to MaxHops, and a bare bot:<profile> id qualified with the origin. false when neither an id nor a name is left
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

// Id of a bot author: bot:<profile> for a bot of this install, bot:<origin>/<profile> for one of another, whose origin is the relay's
// connection or the sending machine's name
func BotID(profile, origin string) string {
	if origin = strings.TrimSpace(origin); origin != "" {
		return "bot:" + origin + "/" + profile
	}
	return "bot:" + profile
}

// This machine's name as the origin of a bot author's id, cleaned as an author's field and with no slash, which would split the id in the
// wrong place. Empty when it is not known
func LocalOrigin() string {
	host, err := os.Hostname()
	if err != nil {
		return ""
	}
	return strings.ReplaceAll(authorField(host), "/", "")
}

// Name the turns of a bot author share, a2a:<id>. Empty for a person or a bot with no id
func (a Author) Key() string {
	if !a.Bot || a.ID == "" {
		return ""
	}
	return "a2a:" + a.ID
}

// An author's field with control, surrogate, private use and unassigned characters and broken bytes left out, format characters such as
// joiners kept so emoji sequences and names survive, trimmed of space and cut to MaxAuthorField characters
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
