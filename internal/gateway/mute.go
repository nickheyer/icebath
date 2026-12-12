package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
)

// commandMute is the chat command that mutes and unmutes a chat.
const commandMute = "mute"

// mutesFile is the file in a bot profile's state folder that records its muted chats, so a mute survives restarts.
const mutesFile = "chat_mutes.json"

// muteKept is how long an ended mute is kept to judge messages that arrived during it but are handled late.
const muteKept = 10 * time.Minute

// muteRecheck is how often cached mute records look for changes another icebath process made to the file.
const muteRecheck = time.Second

// muteLength matches a /mute duration: a bare number of minutes or a number with a minute, hour, or day unit.
var muteLength = regexp.MustCompile(`^(\d+)\s*(m|min|mins|minutes?|h|hr|hrs|hours?|d|days?)?$`)

// muteSpan is one mute of a chat, from when it started until it ended; a zero Until lasts until unmuted.
type muteSpan struct {
	From  time.Time `json:"from"`
	Until time.Time `json:"until,omitzero"`
}

// covers reports whether the mute was on at.
func (s muteSpan) covers(at time.Time) bool {
	return !at.Before(s.From) && (s.Until.IsZero() || at.Before(s.Until))
}

// mutedChat is a chat's recent mutes for one bot. An empty Thread mutes the chat and every thread in it.
type mutedChat struct {
	App    string     `json:"app"`
	Chat   string     `json:"chat"`
	Thread string     `json:"thread,omitempty"`
	Spans  []muteSpan `json:"spans"`
}

// muteBook is a bot profile's mute records as last read, the file version they came from, and when that version was checked.
type muteBook struct {
	chats   []mutedChat
	version string
	checked time.Time
}

// Mute describes a chat's mute state.
type Mute struct {
	// On is true while the chat is muted, and Until is when the mute ends (zero for a mute that lasts until unmuted).
	On    bool
	Until time.Time
}

// mutesPath returns where profile records its muted chats.
func mutesPath(cfg *config.Config, profile string) string {
	return filepath.Join(cfg.ProfileDir(profile), "state", mutesFile)
}

// readMutes decodes mute records, reading an unreadable or corrupt record as nothing muted so a broken file never silences every chat.
func readMutes(data []byte, path string) []mutedChat {
	if len(bytes.TrimSpace(data)) == 0 {
		return nil
	}
	var chats []mutedChat
	if err := json.Unmarshal(data, &chats); err != nil {
		log.Warn().Str("path", path).Err(err).Msg("Chat mute records are not valid JSON; treating every chat as unmuted")
		return nil
	}
	return chats
}

// mutesOf returns profile's mute records, rereading the file when another icebath process changed it.
func (g *Gateway) mutesOf(profile string) []mutedChat {
	now := time.Now()
	g.controls.mu.Lock()
	book := g.controls.mutes[profile]
	if book != nil && now.Sub(book.checked) < muteRecheck {
		g.controls.mu.Unlock()
		return book.chats
	}
	g.controls.mu.Unlock()
	path := mutesPath(g.config, profile)
	version, settled := fsx.Settled(path)
	g.controls.mu.Lock()
	if book = g.controls.mutes[profile]; book != nil && version != "" && book.version == version {
		book.checked = now
		g.controls.mu.Unlock()
		return book.chats
	}
	g.controls.mu.Unlock()
	var chats []mutedChat
	if data, err := os.ReadFile(path); err == nil {
		chats = readMutes(data, path)
	} else if !errors.Is(err, os.ErrNotExist) {
		log.Warn().Str("path", path).Err(err).Msg("Could not read chat mute records; treating every chat as unmuted")
	}
	// A version still inside the filesystem's timestamp window is not cached, so a write landing in the same tick is read next time.
	if !settled {
		version = ""
	}
	g.keepMutes(profile, chats, version, now)
	return chats
}

// keepMutes caches profile's mute records as read at version.
func (g *Gateway) keepMutes(profile string, chats []mutedChat, version string, now time.Time) {
	g.controls.mu.Lock()
	defer g.controls.mu.Unlock()
	if g.controls.mutes == nil {
		g.controls.mutes = map[string]*muteBook{}
	}
	g.controls.mutes[profile] = &muteBook{chats: chats, version: version, checked: now}
}

// changeMutes applies change to profile's mute records under the file lock, drops mutes that ended more than muteKept ago, and saves
// the result.
func (g *Gateway) changeMutes(profile string, change func(chats []mutedChat, now time.Time) []mutedChat) error {
	path := mutesPath(g.config, profile)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	var kept []mutedChat
	err := fsx.Update(path, 0o600, func(old []byte) ([]byte, error) {
		now := time.Now()
		kept = nil
		for _, chat := range change(readMutes(old, path), now) {
			chat.Spans = slices.DeleteFunc(chat.Spans, func(span muteSpan) bool {
				return !span.Until.IsZero() && now.Sub(span.Until) > muteKept
			})
			if len(chat.Spans) > 0 {
				kept = append(kept, chat)
			}
		}
		if len(kept) == 0 {
			return []byte("[]\n"), nil
		}
		return json.MarshalIndent(kept, "", "  ")
	})
	if err != nil {
		return err
	}
	g.keepMutes(profile, kept, "", time.Now())
	return nil
}

// muteAt returns the mute covering a message in chat at, from the thread's own record or the whole chat's.
func muteAt(chats []mutedChat, app string, chat Chat, at time.Time) (muteSpan, bool) {
	for _, muted := range chats {
		if muted.App != app || muted.Chat != chat.ID || muted.Thread != "" && muted.Thread != chat.Thread {
			continue
		}
		for _, span := range muted.Spans {
			if span.covers(at) {
				return span, true
			}
		}
	}
	return muteSpan{}, false
}

// mutedHere returns the record index for the exact chat and thread, or -1.
func mutedHere(chats []mutedChat, app string, chat Chat) int {
	return slices.IndexFunc(chats, func(muted mutedChat) bool {
		return muted.App == app && muted.Chat == chat.ID && muted.Thread == chat.Thread
	})
}

// MuteHolder returns the bot profile whose mute records hold chat on app for profile, as a client of profile sees it: profile itself
// when it uses its own account there, or the profile whose account it uses through a profile route, for a chat that account's routes
// send to profile. A chat the borrowed account does not send to profile is refused, so one profile never mutes another's chats.
func (g *Gateway) MuteHolder(profile, app string, chat Chat) (string, error) {
	link, ok := g.linked(profile, app)
	if !ok || link.parent == nil {
		return profile, nil
	}
	if !g.borrows(link, chat) {
		return "", errBorrowed(link)
	}
	return link.parent.Profile(), nil
}

// Muted returns the mute state of chat on app for profile's bot now.
func (g *Gateway) Muted(profile, app string, chat Chat) Mute {
	span, on := muteAt(g.mutesOf(profile), app, chat, time.Now())
	return Mute{On: on, Until: span.Until}
}

// SetMute mutes chat on app for profile's bot from at, for length (zero lasts until unmuted). A mute already on at at keeps its start
// and takes the new end, so messages that arrived during it stay muted.
func (g *Gateway) SetMute(profile, app string, chat Chat, at time.Time, length time.Duration) (Mute, error) {
	var until time.Time
	if length > 0 {
		until = at.Add(length)
	}
	err := g.changeMutes(profile, func(chats []mutedChat, _ time.Time) []mutedChat {
		i := mutedHere(chats, app, chat)
		if i < 0 {
			chats = append(chats, mutedChat{App: app, Chat: chat.ID, Thread: chat.Thread})
			i = len(chats) - 1
		}
		spans := chats[i].Spans
		if live := slices.IndexFunc(spans, func(span muteSpan) bool { return span.covers(at) }); live >= 0 {
			spans[live].Until = until
		} else {
			spans = append(spans, muteSpan{From: at, Until: until})
		}
		chats[i].Spans = spans
		return chats
	})
	if err != nil {
		return Mute{}, fmt.Errorf("Could not save the chat mute. %w", err)
	}
	return Mute{On: true, Until: until}, nil
}

// Unmute ends the mute of chat on app for profile's bot at at, reporting false when that exact chat or thread was not muted then.
func (g *Gateway) Unmute(profile, app string, chat Chat, at time.Time) (bool, error) {
	ended := false
	err := g.changeMutes(profile, func(chats []mutedChat, _ time.Time) []mutedChat {
		if i := mutedHere(chats, app, chat); i >= 0 {
			for j, span := range chats[i].Spans {
				if span.covers(at) {
					chats[i].Spans[j].Until, ended = at, true
				}
			}
		}
		return chats
	})
	if err != nil {
		return false, fmt.Errorf("Could not save the chat mute. %w", err)
	}
	return ended, nil
}

// muteMost caps a bounded /mute duration at one leap year so time.Duration cannot overflow int64 nanoseconds.
const muteMost = 366 * 24 * time.Hour

// muteLasting parses a /mute duration: a bare number counts minutes. It returns false for anything else.
func muteLasting(text string) (time.Duration, bool) {
	found := muteLength.FindStringSubmatch(strings.ToLower(strings.TrimSpace(text)))
	if found == nil {
		return 0, false
	}
	n, err := strconv.Atoi(found[1])
	if err != nil || n <= 0 {
		return 0, false
	}
	unit := time.Minute
	switch {
	case strings.HasPrefix(found[2], "h"):
		unit = time.Hour
	case strings.HasPrefix(found[2], "d"):
		unit = 24 * time.Hour
	}
	if n > int(muteMost/unit) {
		return 0, false
	}
	return time.Duration(n) * unit, true
}

// muteLeft formats the time left on a mute rounded up to the minute, such as "2h 0m", "1d 3h", or "15m".
func muteLeft(until, now time.Time) string {
	left := until.Sub(now)
	if left < 0 {
		left = 0
	}
	minutes := int((left + time.Minute - 1) / time.Minute)
	switch {
	case minutes >= 24*60:
		return fmt.Sprintf("%dd %dh", minutes/(24*60), minutes%(24*60)/60)
	case minutes >= 60:
		return fmt.Sprintf("%dh %dm", minutes/60, minutes%60)
	}
	return fmt.Sprintf("%dm", max(1, minutes))
}

// muteUsage explains the /mute forms.
const muteUsage = "Send /mute to mute or unmute this chat, /mute 30m, /mute 2h or /mute 1d to mute it for a while (a bare number " +
	"counts minutes), /mute off to unmute, or /mute status to see whether it is muted."

// mutedSaid describes a mute state for the chat it applies to.
func mutedSaid(state Mute, now time.Time) string {
	switch {
	case !state.On:
		return "This chat is not muted."
	case state.Until.IsZero():
		return "This chat is muted until someone sends /mute again. Messages here are ignored without a reply; slash commands still work."
	}
	return "This chat is muted for " + muteLeft(state.Until, now) + ". Messages here are ignored without a reply until then; slash " +
		"commands still work, and /mute ends it early."
}

// Muting runs /mute for chat on app for profile's bot, as it arrived at at, and returns the reply. A bare /mute toggles; a duration
// mutes for that long, moving the end of a mute already on.
func (g *Gateway) Muting(profile, app string, chat Chat, at time.Time, argument string) (string, error) {
	argument = strings.ToLower(strings.TrimSpace(argument))
	switch argument {
	case "status":
		span, on := muteAt(g.mutesOf(profile), app, chat, time.Now())
		state := Mute{On: on, Until: span.Until}
		if on && mutedHere(g.mutesOf(profile), app, chat) < 0 {
			return mutedSaid(state, time.Now()) + " The mute was set for the whole chat, so send /mute off outside this thread to end it.", nil
		}
		return mutedSaid(state, time.Now()), nil
	case "off", "unmute":
		ended, err := g.Unmute(profile, app, chat, at)
		switch {
		case err != nil:
			return "", err
		case ended:
			return "This chat is no longer muted.", nil
		}
		if _, on := muteAt(g.mutesOf(profile), app, chat, at); on {
			return "This thread is muted because the whole chat is. Send /mute off outside the thread to unmute it.", nil
		}
		return "This chat is not muted.", nil
	case "":
		ended, err := g.Unmute(profile, app, chat, at)
		if err != nil {
			return "", err
		}
		if ended {
			return "This chat is no longer muted.", nil
		}
		if _, on := muteAt(g.mutesOf(profile), app, chat, at); on {
			return "This thread is muted because the whole chat is. Send /mute off outside the thread to unmute it.", nil
		}
	}
	length := time.Duration(0)
	if argument != "" && argument != "on" {
		var ok bool
		if length, ok = muteLasting(argument); !ok {
			return muteUsage, nil
		}
	}
	state, err := g.SetMute(profile, app, chat, at, length)
	if err != nil {
		return "", err
	}
	return mutedSaid(state, at), nil
}

// MuteChat runs /mute for the chat linked to session, as the slash command does when it reaches the session instead of the chat
// host (a client sending the command into a chat-linked session).
func (g *Gateway) MuteChat(_ context.Context, cfg *config.Config, session, argument string) (string, error) {
	link, r, ok := g.chatting(cfg.Profile(), session)
	if !ok {
		return "", ErrNoChat
	}
	return g.Muting(link.transport(), link.Platform.Name, r.chat(), time.Now(), argument)
}

// muting applies /mute typed in a chat at the moment it arrived, and drops a person's ordinary message that arrived while its chat
// was muted for the bot that received it. It runs before a thread is made or a session is reached, and reports whether message was
// handled. Other slash commands, button presses, messages icebath injected itself, and answers to a pending icebath question or
// approval are never muted. Who may run /mute is decided at admission, which refuses a command the chat's restrictions withhold.
func (g *Gateway) muting(ctx context.Context, link *Link, message Message) (bool, error) {
	if message.Press != nil || message.Stop || message.injected {
		return false, nil
	}
	at := message.Time
	if at.IsZero() {
		at = time.Now()
	}
	profile := link.transport()
	word, rest := command(message.Text)
	if word == commandMute {
		said, err := g.Muting(profile, link.Platform.Name, message.Chat, at, rest)
		if err != nil {
			return true, err
		}
		if err := g.reply(ctx, link, message, said, false); err != nil {
			link.Log().Warn().Str("chat", message.Chat.ID).Err(err).Msg("Could not send the /mute reply")
		}
		return true, nil
	}
	if word != "" {
		return false, nil
	}
	chats := g.mutesOf(profile)
	if len(chats) == 0 {
		return false, nil
	}
	if _, on := muteAt(chats, link.Platform.Name, message.Chat, at); !on || g.awaited(link, message) {
		return false, nil
	}
	link.Log().Debug().Str("chat", message.Chat.ID).Msg("Dropped a message in a muted chat")
	discard(message.Files)
	return true, nil
}

// awaited reports whether message's chat has an icebath approval prompt or question waiting for an answer.
func (g *Gateway) awaited(link *Link, message Message) bool {
	key := g.key(link, message.Chat, message.From)
	g.mu.Lock()
	r := g.routes[key]
	g.mu.Unlock()
	if r == nil {
		return false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.prompted) > 0 || r.asking != nil && r.answered < len(r.asking.Questions)
}
