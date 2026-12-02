package gateway

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/nickheyer/icebath/v2/internal/config"
	gatewayconfig "github.com/nickheyer/icebath/v2/internal/gateway/config"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	speechconfig "github.com/nickheyer/icebath/v2/internal/speech/config"
	"github.com/nickheyer/icebath/v2/internal/terminal"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// How a chat has its replies read aloud
const (
	voiceOff = "off"
	// The reply to what a person said aloud
	voiceSpoken = "voice"
	// Every reply
	voiceAll = "all"
)

// How long what a person said in a room is remembered so the same words heard twice are answered once, and how many of each person
const (
	repeatWindow = 12 * time.Second
	repeatKept   = 5
)

// A reply being read aloud while it is written
type Reading interface {
	// Takes what the reply grew by, and reads each sentence once it is whole
	Feed(delta string)
	// Drops what was taken of a message and not read yet, the message being written anew
	Restart()
	// Reads what is left of a message that is whole now
	Flush()
	// Ends the reading once what was taken was read, or at once when cut
	Close(cut bool)
}

// What plays speech aloud to a chat, such as a room people talk in: each clip begins with its format, pcm at a rate for 16 bit mono
// samples or the kind of a whole file such as mp3, then its bytes. The speech plays behind what writes it, and writing waits only
// while more is held than is worth making ahead of what plays
type Talk interface {
	Clip(format string, rate int) error
	// Takes the bytes of the clip, ErrTalkCut once someone talked over the reply, which ends the reading quietly
	Write(data []byte) error
	// Ends the speech once it played, or at once when cut: what is written after a cut is dropped, and a write that waits ends with it
	Close(cut bool) error
}

// What a write to a Talk gives back once someone in the room talked over the reply it plays: no failure of the voice, so the reading ends
// without a word of warning
var ErrTalkCut = errors.New("Someone talked over the reply, so the rest of it was not read aloud.")

// A room people talk in aloud, as far as the app tells
type Room struct {
	Name string
	// Who is there, and who of them speaks now
	People []RoomPerson
	// The chat what is said there goes to
	Chat Chat
}

// One person in a room, and whether they speak now
type RoomPerson struct {
	Name     string
	Speaking bool
}

// How far the work on a reply got, as a connection that speaks aloud is told it
const (
	// The bot began a reply the chat hears
	WorkBegan = iota
	// The reply takes more than writing, such as running a tool
	WorkLong
	// The reply ended
	WorkEnded
)

// The connection as one with rooms people talk in, false for one without
func rooms(conn Connection) (Caller, bool) {
	caller, ok := conn.(Caller)
	if without, says := conn.(Roomless); ok && says && without.Roomless() {
		return nil, false
	}
	return caller, ok
}

// Scope the profile's sessions keep how each chat of an app has its replies read aloud under
func voiceScope(platform string) string {
	return platform + "/voice"
}

// Key of a chat among the choices of how replies are read aloud, which every thread of the chat and everyone in it shares
func voiceKey(link *Link, chat Chat) string {
	return sessions.ChatKey(link.Profile(), link.Platform.Name, chat.ID)
}

// The choices the chats of a connection's app made of how replies are read aloud, read from the profile's sessions the first time
func (g *Gateway) voices(ctx context.Context, link *Link) map[string]string {
	at := linkKey{link.Profile(), link.Platform.Name}
	g.mu.Lock()
	known := g.voiced[at]
	g.mu.Unlock()
	if known != nil {
		return known
	}
	kept := map[string]string{}
	if store, err := g.store(link.Config); err == nil {
		if found, err := store.Routes(ctx, voiceScope(link.Platform.Name)); err == nil {
			own := sessions.ChatNamespace(link.Profile())
			for key, mode := range found {
				if strings.HasPrefix(key, own) {
					kept[key] = mode
				}
			}
		}
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.voiced == nil {
		g.voiced = map[linkKey]map[string]string{}
	}
	if raced := g.voiced[at]; raced != nil {
		return raced
	}
	g.voiced[at] = kept
	return kept
}

// How the chat has its replies read aloud: never on an app nobody hears a recording on, else its own choice once /voice was used
// there, else every reply where the profile has replies spoken, else none
func (g *Gateway) voiceMode(ctx context.Context, link *Link, chat Chat) string {
	if link.Platform.Soundless {
		return voiceOff
	}
	voices := g.voices(ctx, link)
	g.mu.Lock()
	mode := voices[voiceKey(link, chat)]
	g.mu.Unlock()
	switch {
	case mode == voiceOff || mode == voiceSpoken || mode == voiceAll:
		return mode
	case link.Config.GetBool(speechconfig.SpeakReplies):
		return voiceAll
	}
	return voiceOff
}

// Keeps the chat's choice of how its replies are read aloud
func (g *Gateway) setVoiceMode(ctx context.Context, link *Link, chat Chat, mode string) {
	voices := g.voices(ctx, link)
	key := voiceKey(link, chat)
	g.mu.Lock()
	voices[key] = mode
	g.mu.Unlock()
	store, err := g.store(link.Config)
	if err == nil {
		err = store.SetRoute(context.WithoutCancel(ctx), voiceScope(link.Platform.Name), key, mode)
	}
	if err != nil {
		link.Log().Warn().Str("chat", chat.ID).Err(err).Msg("How a chat has its replies read aloud could not be kept")
	}
}

// What each choice of /voice is called when the chat is told how it stands
var voiceLabels = map[string]string{voiceOff: "off, so replies come as text alone", voiceSpoken: "on, so a voice message is answered with one",
	voiceAll: "on for every reply"}

// Answers /voice typed in the chat a session of the profile talks to, in that chat: on has a voice message answered with one, tts has
// every reply read aloud, off none, status says how the chat stands, join has the bot come into the room the person talks in and leave
// has it go; with nothing after it, the choice flips between on and off
func (g *Gateway) Voice(ctx context.Context, cfg *config.Config, session, argument string) error {
	link, r, ok := g.chatting(cfg.Profile(), session)
	if !ok {
		return ErrNoChat
	}
	r.mu.Lock()
	from := r.User
	r.mu.Unlock()
	return g.voice(ctx, link, r, from, argument)
}

// How the chat has its replies read aloud from now on, or the room the bot talks in, as the person who wrote asked
func (g *Gateway) voice(ctx context.Context, link *Link, r *route, from Person, argument string) error {
	chat := r.chat()
	conn, err := link.connection()
	if err != nil {
		return err
	}
	caller, calls := rooms(conn)
	// Said is what the chat is told, and on that replies are read aloud from now on
	said, on := "", false
	if link.Platform.Soundless {
		g.tell(ctx, link, r, link.Platform.Title+" plays no recordings, so replies come as text alone here.")
		return nil
	}
	switch word := strings.ToLower(strings.TrimSpace(argument)); word {
	case "on", "enable":
		g.setVoiceMode(ctx, link, chat, voiceSpoken)
		said, on = "Voice replies are on. A voice message you send is answered with one. Send /voice tts to hear every reply.", true
	case "off", "disable":
		g.setVoiceMode(ctx, link, chat, voiceOff)
		said = "Voice replies are off. Replies come as text alone."
	case "tts", "all":
		g.setVoiceMode(ctx, link, chat, voiceAll)
		said, on = "Every reply is read aloud from now on, and still comes as text too.", true
	case "status":
		said = "Voice replies are " + voiceLabels[g.voiceMode(ctx, link, chat)] + "."
		if !calls {
			break
		}
		if room, in := caller.Room(chat); in {
			said += "\n\nThe bot is in the room " + room.Name + " with " + crowd(len(room.People)) + "."
			for _, person := range room.People {
				line := "\n- " + person.Name
				if person.Speaking {
					line += ", speaking now"
				}
				said += line
			}
			if room.Chat.ID != "" && room.Chat.ID != chat.ID {
				said += "\n\nWhat is said there is written in " + strs.Filled(room.Chat.Title, "another chat") + "."
			}
		}
	case "join", "channel":
		if !calls {
			said = link.Platform.Title + " has no rooms the bot can talk in."
			break
		}
		room, err := caller.Join(ctx, chat, from)
		if err != nil {
			said = strs.Full(err.Error())
			break
		}
		// What is said in the room is answered aloud there, and in this chat as text
		g.setVoiceMode(ctx, link, chat, voiceAll)
		said, on = "Joined the room **"+room.Name+"**. What is said there is answered aloud, and written here. Send /voice leave to have "+
			"the bot go.", true
	case "leave":
		if !calls {
			said = link.Platform.Title + " has no rooms the bot can talk in."
			break
		}
		left, err := caller.Leave(ctx, chat)
		if err != nil {
			link.Log().Warn().Str("chat", chat.ID).Err(err).Msg("A room could not be left cleanly")
		}
		if !left {
			said = "The bot is in no room here."
			break
		}
		g.setVoiceMode(ctx, link, chat, voiceOff)
		said = "Left the room. Replies come as text alone."
	case "":
		if g.voiceMode(ctx, link, chat) == voiceOff {
			g.setVoiceMode(ctx, link, chat, voiceSpoken)
			said, on = "Voice replies are on.", true
		} else {
			g.setVoiceMode(ctx, link, chat, voiceOff)
			said = "Voice replies are off."
		}
		said += "\n\n- `/voice on` answers a voice message with one\n- `/voice tts` reads every reply aloud\n- `/voice off` goes back to " +
			"text alone\n- `/voice status` says how this chat stands"
		if calls {
			said += "\n- `/voice join` has the bot come into the room you talk in, listen and answer aloud\n- `/voice leave` has it go"
		}
	default:
		said = "There is no /voice " + word + ". Send /voice on, off, tts or status."
		if calls {
			said = "There is no /voice " + word + ". Send /voice on, off, tts, status, join or leave."
		}
	}
	// Replies asked to be read aloud come as text alone while the voice of the profile can't read, which the chat is told
	if speech, able := g.speech(); on && (!able || !speech.Speaks(link.Config)) {
		said += "\n\nThe voice of this profile can't read aloud now, so replies come as text alone until it can. Set it up in /settings " +
			"text to speech."
	}
	g.tell(ctx, link, r, said)
	return nil
}

// How many people are in a room, in words
func crowd(people int) string {
	switch people {
	case 0:
		return "nobody else"
	case 1:
		return "1 person"
	}
	return fmt.Sprintf("%d people", people)
}

// What the session is told of the room the bot talks in for the chat, when that changed since it was last told: the room and who is
// there, or that the bot is in none any more. Who speaks at the moment is said and is no change of its own
func (g *Gateway) roomed(ctx context.Context, link *Link, r *route) string {
	conn, err := link.connection()
	if err != nil {
		return ""
	}
	caller, ok := rooms(conn)
	if !ok {
		return ""
	}
	chat := r.chat()
	now, note := "", ""
	if room, in := caller.Room(chat); in && room.Chat.ID == chat.ID {
		names := make([]string, len(room.People))
		lines := make([]string, len(room.People))
		for i, person := range room.People {
			names[i], lines[i] = person.Name, "- "+person.Name
			if person.Speaking {
				lines[i] += ", speaking now"
			}
		}
		now = room.Name + "\x00" + strings.Join(names, "\x00")
		note = "[You are in the voice room " + room.Name + " with " + crowd(len(room.People)) + ". What people say there reaches you as " +
			"their messages here, and your replies are read aloud to them, so write the way one speaks.]"
		if len(lines) > 0 {
			note = strings.TrimSuffix(note, "]") + "\n" + strings.Join(lines, "\n") + "]"
		}
	}
	r.mu.Lock()
	before := r.Roomed
	r.Roomed = now
	r.mu.Unlock()
	if now == before {
		return ""
	}
	if err := g.save(ctx, link.Config, r); err != nil {
		link.Log().Warn().Str("chat", chat.ID).Err(err).Msg("What a chat was told of a room could not be kept")
	}
	if now == "" {
		return "[You are in no voice room any more, so your replies are read as text.]"
	}
	return note
}

// A room the bot sat in closed by itself, such as after nobody spoke for long, so the chat it was joined from goes back to text alone
func (l *Link) Hung(chat Chat) {
	if l.host != nil {
		l.host.setVoiceMode(l.ctx, l, chat, voiceOff)
	}
}

// What was made of one voice message a person sent
type hearing struct {
	// What was said, empty when no words were heard or nothing could be made of it
	text string
	// Why nothing could be made of it, empty when something was
	failed string
	// How long it lasts, zero when that is not known
	length time.Duration
	// Whether turning it into text was tried at all
	tried bool
}

// Turns the voice messages among the files into text, where the profile has recordings turned into text and something registered does
// that, and posts the words back into the chat where the profile shows them. What was made of each is given by where its file is kept
func (g *Gateway) listen(ctx context.Context, link *Link, message Message, files []File) map[string]hearing {
	var out map[string]hearing
	speech, able := g.speech()
	for _, file := range files {
		if file.Kind != Voice || file.Path == "" {
			continue
		}
		if out == nil {
			out = map[string]hearing{}
		}
		made := hearing{length: time.Duration(file.Seconds * float64(time.Second))}
		if able && made.length == 0 {
			made.length, _ = speech.Length(ctx, link.Config, file.Path)
		}
		if able && link.Config.GetBool(speechconfig.STTEnabled) {
			made.tried = true
			// Hearing a recording takes a moment, through which the chat is shown that something is under way
			if conn, err := link.connection(); err == nil && link.shows(gatewayconfig.LeafTyping, true) {
				if typer, ok := conn.(Typer); ok {
					typer.Typing(ctx, message.Chat)
				}
			}
			text, err := speech.Transcribe(ctx, link.Config, file.Path, false)
			if err != nil {
				link.Log().Info().Str("chat", message.Chat.ID).Err(err).Msg("A voice message could not be turned into text")
				made.failed = strs.Full(err.Error())
			}
			made.text = strings.TrimSpace(text)
		}
		out[file.Path] = made
		if made.text != "" && link.Config.GetBool(speechconfig.EchoTranscripts) {
			if _, err := g.post(ctx, link, message.Chat, "🎙️ \""+made.text+"\"", message.ID, true); err != nil {
				link.Log().Debug().Str("chat", message.Chat.ID).Err(err).Msg("The words of a voice message could not be posted back")
			}
		}
	}
	return out
}

// The line the agent reads for a voice message, by what was made of it
func (h hearing) line(who, path string) string {
	sent := who + " sent a voice message"
	if h.length > 0 {
		sent += " of " + strs.About(h.length)
	}
	sent += ", kept at " + path
	switch {
	case h.text != "":
		return "[" + sent + ", which says:] \"" + h.text + "\""
	case h.failed != "":
		return "[" + sent + ", that could not be turned into text. " + h.failed + "]"
	case h.tried:
		return "[" + sent + ", in which no words could be heard. Do not guess what was said: ask them to send it again or to write it.]"
	}
	return "[" + sent + "]"
}

// What a person said aloud in a room, as the text of their message: the words of the recording the connection handed on, with the
// recording itself let go. Nothing comes of silence, of what could not be heard, or of the same words heard twice in a row
func (g *Gateway) overheard(ctx context.Context, link *Link, message Message) (Message, bool) {
	defer func() {
		for _, file := range message.Files {
			if file.Path != "" {
				os.Remove(file.Path)
			}
		}
	}()
	speech, able := g.speech()
	if !able || !link.Config.GetBool(speechconfig.STTEnabled) {
		return message, false
	}
	var words []string
	for _, file := range message.Files {
		if file.Path == "" {
			continue
		}
		text, err := speech.Transcribe(ctx, link.Config, file.Path, true)
		if err != nil {
			link.Log().Debug().Str("chat", message.Chat.ID).Err(err).Msg("What was said in a room could not be turned into text")
			continue
		}
		if text = strings.TrimSpace(text); text != "" {
			words = append(words, text)
		}
	}
	text := strings.TrimSpace(strings.Join(append([]string{strings.TrimSpace(message.Text)}, words...), " "))
	if text == "" || g.repeated(link, message, text) {
		return message, false
	}
	said := message
	said.Text, said.Files = text, nil
	if link.Config.GetBool(speechconfig.EchoTranscripts) {
		// A name that would call everyone in the server calls nobody when it is only what was heard
		shown := strings.NewReplacer("@everyone", "@​everyone", "@here", "@​here").Replace(strs.Clip(text, 2000))
		if _, err := g.post(ctx, link, message.Chat, "🎙️ **"+strs.Filled(message.From.Name, "Someone")+":** "+shown, "", true); err != nil {
			link.Log().Debug().Str("chat", message.Chat.ID).Err(err).Msg("What was said in a room could not be written in the chat")
		}
	}
	return said, true
}

// How long a voice message left in a chat without calling the bot waits for its sender to call the bot, and how many of each sender's
// wait at once
const (
	claimWindow = 2 * time.Minute
	parkedKept  = 4
)

// A voice message someone let in left in a chat without calling the bot, with its files as they were taken, and when it arrived
type parkedVoice struct {
	at      time.Time
	message Message
}

// Key of what a person left in a chat of the connection's app without calling the bot
func parkedKey(link *Link, chat Chat, from Person) string {
	return sessions.ChatKey(link.Profile(), link.Platform.Name, chat.ID, chat.Thread, "by", from.ID)
}

// The voice messages still waiting to be taken up at the time
func waitingSince(kept []parkedVoice, now time.Time) []parkedVoice {
	return slices.DeleteFunc(slices.Clone(kept), func(parked parkedVoice) bool { return now.Sub(parked.at) > claimWindow })
}

// Keeps a voice message someone let in sent in a chat without calling the bot, its files as they were taken, until that person calls the
// bot by name alone: a few of each person's at most, the oldest giving way, each for as long as it may be taken up. What waited too long
// for anyone goes as one more is kept, so nothing stays for a person who never calls the bot
func (g *Gateway) park(link *Link, message Message, files []File) {
	message.Files = files
	key, now := parkedKey(link, message.Chat, message.From), time.Now()
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.parked == nil {
		g.parked = map[string][]parkedVoice{}
	}
	for other, waiting := range g.parked {
		if len(waitingSince(waiting, now)) == 0 {
			delete(g.parked, other)
		}
	}
	kept := append(waitingSince(g.parked[key], now), parkedVoice{at: now, message: message})
	if len(kept) > parkedKept {
		kept = kept[len(kept)-parkedKept:]
	}
	g.parked[key] = kept
}

// The voice message the person left in the chat without calling the bot, taken up as what they said once their next message calls the
// bot by name and says nothing else: the newest of theirs that still waits, the older ones going with it. False for any other message
func (g *Gateway) claimed(link *Link, message Message) (Message, bool) {
	if !message.Mentioned || message.Press != nil || message.Reaction != nil || message.Stop || message.Spoken || len(message.Files) > 0 ||
		!nameOnly(link, message.Text) {
		return message, false
	}
	key := parkedKey(link, message.Chat, message.From)
	g.mu.Lock()
	kept := waitingSince(g.parked[key], time.Now())
	delete(g.parked, key)
	g.mu.Unlock()
	if len(kept) == 0 {
		return message, false
	}
	voice := kept[len(kept)-1].message
	voice.Mentioned = true
	return voice, true
}

// Whether a message that calls the bot says nothing else, once every way of the text to call the account is cut out of it: an at sign and
// its name, a handle or its id, and the forms apps write a call of an account in, such as <@id>
func nameOnly(link *Link, text string) bool {
	if conn, err := link.connection(); err == nil {
		if identified, ok := conn.(Identified); ok {
			account := identified.Identity()
			if account.ID != "" {
				text = strings.NewReplacer("<@"+account.ID+">", "", "<@!"+account.ID+">", "").Replace(text)
			}
			for _, name := range callable(account) {
				text = regexp.MustCompile("(?i)@"+regexp.QuoteMeta(name)).ReplaceAllString(text, "")
			}
		}
	}
	return !strings.ContainsFunc(text, func(r rune) bool { return unicode.IsLetter(r) || unicode.IsDigit(r) })
}

// What a person said lately in a room, for telling the same words heard twice
type utterance struct {
	at   time.Time
	text string
}

// Whether the person said the same in the room moments ago, as a recognizer that hears one sentence in two recordings gives it twice:
// the words alone are compared, and long ones may differ by a little
func (g *Gateway) repeated(link *Link, message Message, text string) bool {
	plain := strings.Map(func(r rune) rune {
		if unicode.IsLetter(r) || unicode.IsNumber(r) || unicode.IsSpace(r) {
			return unicode.ToLower(r)
		}
		return -1
	}, strings.Join(strings.Fields(text), " "))
	if plain == "" {
		return false
	}
	key := sessions.ChatKey(link.Profile(), link.Platform.Name, message.Chat.ID, message.Chat.Thread, "by", message.From.ID)
	now := time.Now()
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.uttered == nil {
		g.uttered = map[string][]utterance{}
	}
	var recent []utterance
	for _, said := range g.uttered[key] {
		if now.Sub(said.at) <= repeatWindow {
			recent = append(recent, said)
		}
	}
	for _, said := range recent {
		if said.text == plain || min(len(said.text), len(plain)) >= 16 && alike(said.text, plain) >= 0.95 {
			g.uttered[key] = recent
			return true
		}
	}
	recent = append(recent, utterance{at: now, text: plain})
	if len(recent) > repeatKept {
		recent = recent[len(recent)-repeatKept:]
	}
	g.uttered[key] = recent
	return false
}

// How alike two texts are, from 0 to 1: twice the characters of the longest run of matches they share, found again on both sides of
// each run, over the characters of both
func alike(a, b string) float64 {
	x, y := []rune(a), []rune(b)
	if len(x)+len(y) == 0 {
		return 1
	}
	return 2 * float64(matching(x, y)) / float64(len(x)+len(y))
}

// Characters two texts share in the same order, counted by their longest common run and the same of what lies on each side of it
func matching(a, b []rune) int {
	if len(a) == 0 || len(b) == 0 {
		return 0
	}
	// Longest run of b ending at each place, for the row of a before and the one being filled
	before, row := make([]int, len(b)+1), make([]int, len(b)+1)
	best, endA, endB := 0, 0, 0
	for i := 1; i <= len(a); i++ {
		for j := 1; j <= len(b); j++ {
			row[j] = 0
			if a[i-1] == b[j-1] {
				if row[j] = before[j-1] + 1; row[j] > best {
					best, endA, endB = row[j], i, j
				}
			}
		}
		before, row = row, before
	}
	if best == 0 {
		return 0
	}
	return best + matching(a[:endA-best], b[:endB-best]) + matching(a[endA:], b[endB:])
}

// The reply read aloud into files for the chat, none when it is not read aloud: the chat has replies read only to what was said aloud
// and this one answers what was written, the reply was read while it was written, it carries a recording of its own, or the voice of the
// profile can't speak now
func (g *Gateway) aloud(ctx context.Context, link *Link, r *route, chat Chat, markdown string, interim bool) []File {
	if interim {
		return nil
	}
	r.mu.Lock()
	spoke, read := r.Spoke, r.read
	r.read = false
	r.mu.Unlock()
	if read {
		return nil
	}
	switch g.voiceMode(ctx, link, chat) {
	case voiceAll:
	case voiceSpoken:
		if !spoke {
			return nil
		}
	default:
		return nil
	}
	speech, able := g.speech()
	if !able || !speech.Speaks(link.Config) {
		return nil
	}
	text, files := g.media(link.Config, markdown)
	for _, file := range files {
		if file.Kind == Audio || file.Kind == Voice {
			return nil
		}
	}
	if strings.TrimSpace(text) == "" {
		return nil
	}
	spoken, err := speech.Speak(ctx, link.Config, link.Platform.Name, text)
	if err != nil {
		link.Log().Warn().Str("chat", chat.ID).Err(err).Msg("A reply could not be read aloud, so it goes as text alone")
		return nil
	}
	return spoken
}

// Most bytes of a recording kept at an address that is read to be made into a voice message
const voiceLimit = 50 << 20

// Media types of the kinds of voice message, by how the names of their files end
var voiceTypes = map[string]string{"ogg": "audio/ogg", "m4a": "audio/mp4", "amr": "audio/amr"}

// The kind of voice message a word names, as an app's VoiceFormat has it: how the names of its files end, in small letters and without
// the dot. Empty for a word that names none of the kinds a voice message is made into
func VoiceFormat(word string) string {
	format := strings.ToLower(strings.TrimPrefix(strings.TrimSpace(word), "."))
	if voiceTypes[format] == "" {
		return ""
	}
	return format
}

// Has the voice messages among the files be of the kind the app plays as one: each of another kind is made into it where the profile's
// speech can, and goes as it is where it can't, which the app then shows as it shows other sound. Every recording counts as a voice
// message when all is set, as the files a reply was read aloud into do. What was made is let go of by the func returned, once the files
// were sent
func (g *Gateway) voiceNotes(ctx context.Context, link *Link, files []File, all bool) ([]File, func()) {
	format := VoiceFormat(link.Platform.VoiceFormat)
	speech, able := g.speech()
	if format == "" || !able || !slices.ContainsFunc(files, func(file File) bool { return file.Kind == Voice || all && file.Kind == Audio }) {
		return files, func() {}
	}
	var made []string
	out := slices.Clone(files)
	for i, file := range out {
		if file.Kind != Voice && !(all && file.Kind == Audio) {
			continue
		}
		path := file.Path
		if path == "" {
			// A recording kept at an address is read first, as nothing makes a voice message of an address
			if path = g.borrowed(ctx, link, file); path == "" {
				continue
			}
			made = append(made, path)
		}
		// How long it lasts is told with it, as some apps ask, and decides whether the app plays it as a voice message at all
		if file.Seconds <= 0 {
			if length, known := speech.Length(ctx, link.Config, path); known {
				file.Seconds = length.Seconds()
				out[i] = file
			}
		}
		if longest := link.Platform.VoiceLongest; longest > 0 && file.Seconds > longest.Seconds() {
			continue
		}
		voice, ok := speech.Voiced(ctx, link.Config, path, format)
		if !ok {
			continue
		}
		if voice != file.Path {
			made = append(made, voice)
		}
		file.Kind, file.Path, file.URL, file.ID, file.MIME = Voice, voice, "", "", voiceTypes[format]
		if name := strs.Filled(file.Name, filepath.Base(path)); !strings.EqualFold(filepath.Ext(name), "."+format) {
			file.Name = strings.TrimSuffix(name, filepath.Ext(name)) + "." + format
		}
		if info, err := os.Stat(voice); err == nil {
			file.Size = info.Size()
		}
		out[i] = file
	}
	return out, func() {
		for _, path := range made {
			os.Remove(path)
		}
	}
}

// The bytes of a file kept at an address in a passing file of the profile, whose path it gives; empty when they could not be read
func (g *Gateway) borrowed(ctx context.Context, link *Link, file File) string {
	if file.URL == "" {
		return ""
	}
	body, _, err := link.Open(ctx, file)
	if err != nil {
		return ""
	}
	defer body.Close()
	parsed, _ := url.Parse(file.URL)
	ending := ""
	if parsed != nil {
		ending = filepath.Ext(parsed.Path)
	}
	scratch, err := os.CreateTemp(terminal.Scratch(link.Config.ProfileDir(link.Config.Profile())), "icebath-voice-*"+ending)
	if err != nil {
		return ""
	}
	size, err := io.Copy(scratch, io.LimitReader(body, voiceLimit+1))
	if closing := scratch.Close(); err != nil || closing != nil || size > voiceLimit {
		os.Remove(scratch.Name())
		return ""
	}
	return scratch.Name()
}

// Lets go of the files a reply was read aloud into, once they were posted or given up
func discard(files []File) {
	for _, file := range files {
		if file.Path != "" {
			os.Remove(file.Path)
		}
	}
}

// A reply read aloud while it is written, where the connection plays speech for the chat now and the chat has this reply read aloud
type reading struct {
	mu sync.Mutex
	Reading
	// Something of the message being written was taken, so the whole message is not taken again once it is kept
	fed bool
}

// Takes what a reply grew by to be read aloud, opening what plays it when the chat has the reply read and the connection plays speech
// for it now, such as in a room the bot sits in
func (g *Gateway) read(ctx context.Context, f *follow, event Event) {
	if f.reading == nil && !g.reads(ctx, f) {
		return
	}
	f.reading.mu.Lock()
	defer f.reading.mu.Unlock()
	if event.Restart {
		f.reading.Restart()
		f.reading.fed = false
	}
	if event.Delta != "" {
		f.reading.Feed(event.Delta)
		f.reading.fed = true
	}
}

// Whether the chat has the reply under way read aloud: every reply, or the reply to what a person said aloud
func (g *Gateway) heardAloud(ctx context.Context, link *Link, r *route) bool {
	r.mu.Lock()
	spoke := r.Spoke
	r.mu.Unlock()
	mode := g.voiceMode(ctx, link, r.chat())
	return mode == voiceAll || mode == voiceSpoken && spoke
}

// Tells a connection that speaks aloud how far the work on the reply got, each stage once and only for a reply the chat hears
func (g *Gateway) labour(ctx context.Context, f *follow, stage int) {
	switch {
	case stage == WorkBegan && f.labouring, stage == WorkLong && (!f.labouring || f.long), stage == WorkEnded && !f.labouring:
		return
	}
	conn, err := f.link.connection()
	if err != nil {
		return
	}
	worker, ok := conn.(Worker)
	if !ok || stage == WorkBegan && !g.heardAloud(ctx, f.link, f.route) {
		return
	}
	f.labouring, f.long = stage != WorkEnded, stage == WorkLong
	worker.Working(ctx, f.route.chat(), stage)
}

// Opens what reads the reply under way aloud, false when nothing does
func (g *Gateway) reads(ctx context.Context, f *follow) bool {
	link, r := f.link, f.route
	speech, able := g.speech()
	if !able {
		return false
	}
	conn, err := link.connection()
	if err != nil {
		return false
	}
	talker, ok := conn.(Talker)
	if !ok {
		return false
	}
	chat := r.chat()
	if !g.heardAloud(ctx, link, r) || !speech.Speaks(link.Config) {
		return false
	}
	talk, playing := talker.Talk(ctx, chat)
	if !playing {
		return false
	}
	f.reading = &reading{Reading: speech.Read(ctx, link.Config, link.Platform.Name, talk)}
	return true
}

// A message of the reply is whole: what is left of it is read aloud, all of it when none of it was taken while it was written. A reply
// read so is not read into files as well
func (g *Gateway) readOut(ctx context.Context, f *follow, markdown string, interim bool) {
	text := g.draft(f.link.Config, f.route.voiced(markdown, interim))
	if strings.TrimSpace(text) == "" || f.reading == nil && !g.reads(ctx, f) {
		return
	}
	f.reading.mu.Lock()
	if !f.reading.fed {
		f.reading.Feed(text)
	}
	f.reading.Flush()
	f.reading.fed = false
	f.reading.mu.Unlock()
	if !interim {
		f.route.mu.Lock()
		f.route.read = true
		f.route.mu.Unlock()
	}
}

// Ends the reading of a reply that ended, at once when the reply was cut
func (g *Gateway) readEnd(f *follow, cut bool) {
	if f.reading == nil {
		return
	}
	f.reading.Close(cut)
	f.reading = nil
}
