package gateway

import (
	"context"
	"encoding/json"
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

	"github.com/lotekrelay/icebath/v2/internal/config"
	gatewayconfig "github.com/lotekrelay/icebath/v2/internal/gateway/config"
	"github.com/lotekrelay/icebath/v2/internal/gateway/silence"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	speechconfig "github.com/lotekrelay/icebath/v2/internal/speech/config"
	"github.com/lotekrelay/icebath/v2/internal/terminal"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// The voice modes for a chat decide which replies icebath reads aloud in that chat
const (
	// voiceOff sends every reply as text only
	voiceOff = "off"
	// voiceSpoken reads aloud only the replies to what a user said aloud
	voiceSpoken = "voice"
	// voiceAll reads every reply aloud
	voiceAll = "all"
)

// repeatWindow is how long icebath remembers what a user said in a room, so icebath answers the same words heard twice only once.
// repeatKept is the number of recent utterances that icebath keeps for each user
const (
	repeatWindow = 12 * time.Second
	repeatKept   = 5
)

// Reading reads a reply aloud while the agent writes it
type Reading interface {
	// Feed adds delta, the new text at the end of the reply, and reads aloud each sentence that is complete
	Feed(delta string)
	// Restart drops the unread text from the current message because the agent writes that message again
	Restart()
	// Flush reads aloud the rest of a message that is complete
	Flush()
	// Close ends the reading after all the fed text is read aloud, or at once when cut is true
	Close(cut bool)
}

// Sounding is implemented by a Reading that can tell whether what it was fed is heard, so a reply whose reading made no sound, such
// as one the speech service refused, is still read aloud into a file.
type Sounding interface {
	// Sounded waits until the text fed so far has begun to play, or has all been tried without a sound, or until ctx ends, and
	// reports whether any of it was heard.
	Sounded(ctx context.Context) bool
}

// readWait is how long a finished reply waits to learn whether its reading made a sound before it is read into a file instead.
const readWait = 10 * time.Second

// Talk plays speech aloud to a chat, for example in a voice room. Each clip starts with a Clip call that gives the clip format: pcm at a
// sample rate for 16-bit mono samples, or a file format such as mp3. Write calls then pass the clip bytes. Playback runs behind the
// writes, and a write waits only while the buffered speech is further ahead of playback than is useful
type Talk interface {
	// Clip starts a new clip in format, with rate as the sample rate for pcm
	Clip(format string, rate int) error
	// Write passes clip bytes to the player. It returns ErrTalkCut after someone in the room talks over the reply, and the reading then
	// ends quietly
	Write(data []byte) error
	// Close ends the speech after it finishes playing, or at once when cut is true. After a cut, Talk drops every later write, and a write
	// that is waiting returns
	Close(cut bool) error
}

// ErrTalkCut is returned by Talk.Write when another speaker interrupts playback.
var ErrTalkCut = errors.New("Speech interrupted because another speaker started talking.")

// Room describes a voice room in a chat app, where people talk aloud. The app supplies every field
type Room struct {
	Name string
	// People lists everyone in the room and marks who is speaking
	People []RoomPerson
	// Chat is the chat that receives the speech from the room
	Chat Chat
}

// RoomPerson is someone in a room. Speaking reports whether they are speaking at the moment
type RoomPerson struct {
	Name     string
	Speaking bool
}

// WorkBegan, WorkLong and WorkEnded are the work stages for a reply, which the host reports to a connection that speaks aloud
const (
	// WorkBegan means the bot started a reply that the chat hears
	WorkBegan = iota
	// WorkLong means the reply needs more than writing, for example a tool call
	WorkLong
	// WorkEnded means the reply ended
	WorkEnded
)

// rooms returns the connection as a Caller with voice rooms. It returns false when the connection does not implement Caller, or when
// Roomless reports that the connection has no rooms
func rooms(conn Connection) (Caller, bool) {
	caller, ok := conn.(Caller)
	if without, says := conn.(Roomless); ok && says && without.Roomless() {
		return nil, false
	}
	return caller, ok
}

// voiceScope returns the session store scope that keeps the chat voice modes for the app
func voiceScope(platform string) string {
	return platform + "/voice"
}

// voiceKey returns the key for the chat voice mode. Every thread in the chat and every user in the chat share the key
func voiceKey(link *Link, chat Chat) string {
	return sessions.ChatKey(link.Profile(), link.Platform.Name, chat.ID)
}

// voices returns the voice modes that chats on the link app chose, by chat key. It reads the modes from the profile session store on
// first use and keeps them in memory after that. It skips entries for other profiles and entries that are not JSON strings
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
			for key, entry := range found {
				var mode string
				if strings.HasPrefix(key, own) && json.Unmarshal([]byte(entry), &mode) == nil {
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

// voiceMode returns the chat voice mode. An app without an audience for recordings always gets voiceOff. When the chat set a mode with
// /voice, that mode applies. When it did not, the chat gets voiceOff if the profile does not speak replies, voiceSpoken if the profile
// speaks only the replies to voice, and voiceAll for any other scope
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
	case !link.Config.GetBool(speechconfig.SpeakReplies):
		return voiceOff
	case link.Config.GetString(speechconfig.SpeakScope) == speechconfig.ScopeVoiceOnly:
		return voiceSpoken
	}
	return voiceAll
}

// setVoiceMode stores the chat voice mode in memory and in the profile session store
func (g *Gateway) setVoiceMode(ctx context.Context, link *Link, chat Chat, mode string) {
	voices := g.voices(ctx, link)
	key := voiceKey(link, chat)
	g.mu.Lock()
	voices[key] = mode
	g.mu.Unlock()
	store, err := g.store(link.Config)
	if err == nil {
		// Store as a JSON string since the routing table requires JSON values.
		entry, _ := json.Marshal(mode)
		err = store.SetRoute(context.WithoutCancel(ctx), voiceScope(link.Platform.Name), key, string(entry))
	}
	if err != nil {
		link.Log().Warn().Str("chat", chat.ID).Err(err).Msg("The chat voice mode could not be saved")
	}
}

// voiceLabel describes a voice mode in the /voice status answer, and returns an empty string when the mode is unknown.
func voiceLabel(mode string) string {
	switch mode {
	case voiceOff:
		return "off (text only)"
	case voiceSpoken:
		return "on for voice messages"
	case voiceAll:
		return "on for all replies"
	}
	return ""
}

// Voice answers /voice for the chat linked to the profile session and posts the answer in that chat. The argument on makes the bot
// answer voice messages with voice, tts reads every reply aloud, off sends replies as text only, status shows the chat voice mode, join
// brings the bot into the voice room with the user, and leave makes the bot leave that room. With no argument, the mode switches between
// on and off. Voice returns ErrNoChat when no chat is linked to the session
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

// voice applies the /voice argument from the user who sent it: it sets the chat voice mode or moves the bot into or out of a voice room,
// and then sends the chat the answer
func (g *Gateway) voice(ctx context.Context, link *Link, r *route, from Person, argument string) error {
	chat := r.chat()
	conn, err := link.connection()
	if err != nil {
		return err
	}
	caller, calls := rooms(conn)
	// said is the answer for the chat, and on reports whether the new mode reads replies aloud
	said, on := "", false
	if link.Platform.Soundless {
		g.tell(ctx, link, r, link.Platform.Title+" can't play recordings, so replies are sent as text only.")
		return nil
	}
	switch word := strings.ToLower(strings.TrimSpace(argument)); word {
	case "on", "enable":
		g.setVoiceMode(ctx, link, chat, voiceSpoken)
		said, on = "Voice replies are on: voice messages receive voice replies. Use /voice tts to hear every reply.", true
	case "off", "disable":
		g.setVoiceMode(ctx, link, chat, voiceOff)
		said = "Voice replies are off; replies are text only."
	case "tts", "all":
		g.setVoiceMode(ctx, link, chat, voiceAll)
		said, on = "All replies will now be spoken aloud as well as sent as text.", true
	case "status":
		said = "Voice replies are " + voiceLabel(g.voiceMode(ctx, link, chat)) + "."
		if !calls {
			break
		}
		if room, in := caller.Room(chat); in {
			said += "\n\nIn voice room " + room.Name + " with " + crowd(len(room.People)) + "."
			for _, person := range room.People {
				line := "\n- " + person.Name
				if person.Speaking {
					line += ", speaking now"
				}
				said += line
			}
			if room.Chat.ID != "" && room.Chat.ID != chat.ID {
				said += "\n\nSpeech from the room is transcribed in " + strs.Filled(room.Chat.Title, "another chat") + "."
			}
		}
	case "join", "channel":
		if !calls {
			said = link.Platform.Title + " does not support voice rooms."
			break
		}
		room, err := caller.Join(ctx, chat, from)
		if err != nil {
			said = strs.Full(err.Error())
			break
		}
		// Reply aloud in the room and transcribe responses to this chat.
		g.setVoiceMode(ctx, link, chat, voiceAll)
		said, on = "Joined room **"+room.Name+"**. Speech is answered aloud and transcribed here. Use /voice leave to exit.", true
	case "leave":
		if !calls {
			said = link.Platform.Title + " does not support voice rooms."
			break
		}
		left, err := caller.Leave(ctx, chat)
		if err != nil {
			link.Log().Warn().Str("chat", chat.ID).Err(err).Msg("Failed to leave voice room cleanly")
		}
		if !left {
			said = "Not currently in a voice room here."
			break
		}
		g.setVoiceMode(ctx, link, chat, voiceOff)
		said = "Left the voice room; replies are text only."
	case "":
		if g.voiceMode(ctx, link, chat) == voiceOff {
			g.setVoiceMode(ctx, link, chat, voiceSpoken)
			said, on = "Voice replies are on.", true
		} else {
			g.setVoiceMode(ctx, link, chat, voiceOff)
			said = "Voice replies are off."
		}
		said += "\n\n- `/voice on` replies to voice messages with voice\n- `/voice tts` reads every reply aloud\n- `/voice off` switches back to " +
			"text only\n- `/voice status` shows this chat's voice mode"
		if calls {
			said += "\n- `/voice join` joins your active voice room to listen and reply aloud\n- `/voice leave` leaves the voice room"
		}
	default:
		said = "Unknown option /voice " + word + ". Use /voice on, off, tts, or status."
		if calls {
			said = "Unknown option /voice " + word + ". Use /voice on, off, tts, status, join, or leave."
		}
	}
	// Warn if TTS is unavailable for the selected voice mode.
	if speech, able := g.speech(); on && (!able || !speech.Speaks(link.Config)) {
		said += "\n\nText-to-speech is not configured for this profile, so replies remain text only. Configure it in /settings " +
			"text to speech."
	}
	g.tell(ctx, link, r, said)
	return nil
}

// crowd formats the participant count in a voice room.
func crowd(people int) string {
	switch people {
	case 0:
		return "no one else"
	case 1:
		return "1 person"
	}
	return fmt.Sprintf("%d people", people)
}

// roomed returns the room notice for the session when the bot voice room for the chat changed since the last notice, and an empty string
// otherwise. The notice gives the room name and lists the people there, or reports that the bot left the room. The list marks who is
// speaking, but a change in who is speaking does not trigger a new notice. roomed saves the new room state with the route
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
		note = "[You are in voice room " + room.Name + " with " + crowd(len(room.People)) + ". Speech from the room arrives as " +
			"messages here, and your replies are spoken aloud, so write conversationally.]"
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
		link.Log().Warn().Str("chat", chat.ID).Err(err).Msg("Failed to save room notice state")
	}
	if now == "" {
		return "[You are no longer in a voice room; replies are sent as text.]"
	}
	return note
}

// Hung sets the chat back to text replies after the bot leaves a voice room that the chat did not leave with /voice leave, for example
// after a long silence in the room, a dropped call or a move to a room for another chat
func (l *Link) Hung(chat Chat) {
	if l.host != nil {
		l.host.setVoiceMode(l.ctx, l, chat, voiceOff)
	}
}

// hearing is the transcription result for one voice message from a user
type hearing struct {
	// text is the transcript. It is empty when the recording has no words or transcription failed
	text string
	// failed explains why transcription failed. It is empty when transcription worked
	failed string
	// length is the recording length. It is zero when the length is unknown
	length time.Duration
	// tried reports whether icebath tried to transcribe the recording
	tried bool
	// twin marks a recording with the same bytes as one before it in the message, such as a voice note that reached the turn both
	// as sent and as replied to: it is transcribed, echoed and shown once
	twin bool
}

// twins maps each voice file among files whose bytes repeat an earlier one to that earlier file's path. Only files of the same size
// are hashed, and an unreadable file keeps its own identity, so a failed read never drops a distinct recording.
func twins(files []File) map[string]string {
	sizes := map[int64][]string{}
	var order []int64
	for _, file := range files {
		if file.Kind != Voice || file.Path == "" {
			continue
		}
		info, err := os.Stat(file.Path)
		if err != nil {
			continue
		}
		if _, ok := sizes[info.Size()]; !ok {
			order = append(order, info.Size())
		}
		if !slices.Contains(sizes[info.Size()], file.Path) {
			sizes[info.Size()] = append(sizes[info.Size()], file.Path)
		}
	}
	var out map[string]string
	for _, size := range order {
		paths := sizes[size]
		if len(paths) < 2 {
			continue
		}
		seen := map[string]string{}
		for _, path := range paths {
			digest, err := fsx.Digest(path)
			if err != nil {
				continue
			}
			if first, ok := seen[digest]; ok {
				if out == nil {
					out = map[string]string{}
				}
				out[path] = first
				continue
			}
			seen[digest] = path
		}
	}
	return out
}

// hear transcribes the voice messages among the files when the profile has speech to text on and a speech engine is registered, and
// finds the length of each recording, showing a typing indicator while it transcribes when typing is set. The result maps each voice
// file path to its hearing
func (g *Gateway) hear(ctx context.Context, link *Link, message Message, files []File, typing bool) map[string]hearing {
	var out map[string]hearing
	speech, able := g.speech()
	// A recording that reached the message twice, as sent and as replied to, is transcribed and billed once.
	same := twins(files)
	for _, file := range files {
		if file.Kind != Voice || file.Path == "" {
			continue
		}
		if out == nil {
			out = map[string]hearing{}
		}
		if first, ok := same[file.Path]; ok {
			if made, ok := out[first]; ok {
				made.twin = true
				out[file.Path] = made
				continue
			}
		}
		made := hearing{length: time.Duration(file.Seconds * float64(time.Second))}
		if able && made.length == 0 {
			made.length, _ = speech.Length(ctx, link.Config, file.Path)
		}
		if able && link.Config.GetBool(speechconfig.STTEnabled) {
			made.tried = true
			// Transcription takes a moment, so the chat shows a typing indicator while it runs
			if conn, err := link.connection(); err == nil && typing && link.shows(gatewayconfig.LeafTyping, true) {
				if typer, ok := conn.(Typer); ok {
					typer.Typing(ctx, message.Chat)
				}
			}
			text, err := speech.Transcribe(ctx, link.Config, file.Path, false)
			if err != nil {
				link.Log().Info().Str("chat", link.Hashed(message.Chat.ID)).Err(err).Msg("Failed to transcribe voice message")
				made.failed = strs.Full(err.Error())
			}
			made.text = strings.TrimSpace(text)
		}
		out[file.Path] = made
	}
	return out
}

// echo posts each transcript in heard back to the chat, in file order, when the profile echoes transcripts
func (g *Gateway) echo(ctx context.Context, link *Link, message Message, files []File, heard map[string]hearing) {
	// An echo is an automatic notice, which a bot sender never gets.
	if len(heard) == 0 || message.From.Bot || !link.Config.GetBool(speechconfig.EchoTranscripts) {
		return
	}
	for _, file := range files {
		made, ok := heard[file.Path]
		if !ok || made.text == "" || made.twin {
			continue
		}
		if _, err := g.post(ctx, link, message.Chat, "🎙️ \""+made.text+"\"", message.ID, true); err != nil {
			link.Log().Debug().Str("chat", message.Chat.ID).Err(err).Msg("Failed to post voice message transcript")
		}
	}
}

// line returns the text that the agent reads for a voice message: the transcript as a plain quoted line, then who sent it, its length
// and the local path; or, without a transcript, why it is missing. A failure is one neutral note: the reason (a missing or failing
// speech service) never enters the history, where it would keep the agent offering speech setup advice.
func (h hearing) line(who, path string) string {
	length := ""
	if h.length > 0 {
		length = " of " + strs.About(h.length)
	}
	if h.text != "" {
		// The transcript leads, so the agent answers the words instead of remarking on the voice message.
		if who == "The user" {
			return "\"" + h.text + "\"\n[Voice message" + length + ", kept at " + path + "]"
		}
		return "\"" + h.text + "\"\n[" + who + " sent this as a voice message" + length + ", kept at " + path + "]"
	}
	sent := who + " sent a voice message" + length + ", kept at " + path
	switch {
	case h.failed != "":
		return "[" + sent + ", which could not be transcribed automatically]"
	case h.tried:
		return "[" + sent + ", no speech detected. Do not guess what was said; ask the user to resend or type it.]"
	}
	return "[" + sent + "]"
}

// overheard turns a recording from a voice room into the text of the user message and removes the recording files. It returns false when
// speech to text is off or missing, and for silence, inaudible speech and words that the user repeated moments ago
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
			link.Log().Debug().Str("chat", message.Chat.ID).Err(err).Msg("A room recording could not be transcribed")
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
		// Insert a zero-width space after @ to prevent @everyone/@here pings.
		shown := strings.NewReplacer("@everyone", "@​everyone", "@here", "@​here").Replace(text)
		if _, err := g.post(ctx, link, message.Chat, "🎙️ **"+strs.Filled(message.From.Name, "Someone")+":** "+shown, "", true); err != nil {
			link.Log().Debug().Str("chat", message.Chat.ID).Err(err).Msg("A room transcript could not be posted in the chat")
		}
	}
	return said, true
}

// wake transcribes a captionless group voice note that only a spoken mention word could admit, when the chat app counts spoken
// mentions and speech to text is on for the profile the chat routes to. It returns the message with its files downloaded and
// transcribed either way, so the turn or the parked note never fetches or transcribes them again, and reports whether a mention word
// was spoken, which marks the message as mentioning the bot.
func (g *Gateway) wake(ctx context.Context, link *Link, message Message) (Message, bool) {
	// Only the sender's own voice note can carry their wake word; one taken from the message being replied to never does.
	own := func(file File) bool { return file.Kind == Voice && !file.Replied }
	if message.Chat.Kind == Direct || message.From.Bot || message.Spoken || message.Press != nil || strings.TrimSpace(message.Text) != "" ||
		!slices.ContainsFunc(message.Files, own) || !g.access.Spoken(link.Config, link.Platform.Name) {
		return message, false
	}
	answering := g.routed(link, message)
	if _, able := g.speech(); !able || !answering.Config.GetBool(speechconfig.STTEnabled) {
		return message, false
	}
	kept, problems := g.take(ctx, answering, message.Files)
	message.taken, message.problems = append([]File{}, kept...), problems
	message.heard = g.hear(ctx, answering, message, message.taken, false)
	for _, file := range message.taken {
		if made := message.heard[file.Path]; own(file) && made.text != "" && g.access.Says(link.Config, link.Platform.Name, made.text) {
			message.Mentioned = true
			return message, true
		}
	}
	return message, false
}

// claimWindow is how long a voice message that does not mention the bot waits for its sender to call the bot. parkedKept is the maximum
// number of waiting voice messages for each sender
const (
	claimWindow = 2 * time.Minute
	parkedKept  = 4
)

// parkedVoice is a voice message that an allowed user sent without mentioning the bot, with its downloaded files and its arrival time
type parkedVoice struct {
	at      time.Time
	message Message
}

// parkedKey returns the key for the voice messages that a user left in a chat without mentioning the bot
func parkedKey(link *Link, chat Chat, from Person) string {
	return sessions.ChatKey(link.Profile(), link.Platform.Name, chat.ID, chat.Thread, "by", from.ID)
}

// waitingSince returns a copy of kept without the voice messages that are older than claimWindow at the given time
func waitingSince(kept []parkedVoice, now time.Time) []parkedVoice {
	return slices.DeleteFunc(slices.Clone(kept), func(parked parkedVoice) bool { return now.Sub(parked.at) > claimWindow })
}

// park keeps a voice message that an allowed user sent without mentioning the bot, with its downloaded files (message.taken) and any
// transcripts, until that user calls the bot with only its name. Each user keeps up to parkedKept messages, and a new message pushes
// out the oldest message. A message waits up to claimWindow. Each call to park also removes every expired message, so no message stays
// behind for a user who never calls the bot
func (g *Gateway) park(link *Link, message Message) {
	message.Files = message.taken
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

// claimed returns the parked voice message as the user message when the new message mentions the bot and has no other content. It takes
// the voice message that arrived last and discards the earlier voice messages. It returns false when the new message has anything else
// or when no voice message waits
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

// nameOnly reports whether text has no letters or digits after nameOnly removes each bot mention from it: an at sign with a name or a
// handle for the bot account, and the account ID forms that apps use, such as <@id> and <@!id>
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

// utterance records what a user said in a room and when, so repeated can catch the same words heard twice
type utterance struct {
	at   time.Time
	text string
}

// repeated reports whether the user said the same words in the room within repeatWindow, because a recognizer that hears one sentence in
// two recordings returns it twice. It compares only letters, digits and spaces in lower case, and lets texts of 16 or more characters
// differ by up to 5 percent. When the words are new, repeated records them and keeps up to repeatKept recent utterances for the user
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

// alike returns how similar a and b are, from 0 to 1: twice the matching character count from matching, divided by the combined length
// of a and b
func alike(a, b string) float64 {
	x, y := []rune(a), []rune(b)
	if len(x)+len(y) == 0 {
		return 1
	}
	return 2 * float64(matching(x, y)) / float64(len(x)+len(y))
}

// matching counts the characters that a and b share in the same order. It finds the longest common substring, then counts the parts
// before and after that substring the same way
func matching(a, b []rune) int {
	if len(a) == 0 || len(b) == 0 {
		return 0
	}
	// before and row keep the run length that ends at each position in b: before for the previous position in a, and row for the current
	// position in a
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

// aloud reads the reply aloud into files for the chat. It returns nil when the reply is interim, when the host already read the reply
// aloud while the agent wrote it, when the chat voice mode skips this reply, when the profile voice cannot speak, when the reply carries
// its own audio or voice file, and when the reply has no text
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

// voiceLimit is the maximum size in bytes for a recording that icebath downloads from a URL to convert into a voice message
const voiceLimit = 50 << 20

// voiceType returns the media type of a voice message file extension, or an empty string for any other extension
func voiceType(format string) string {
	switch format {
	case "ogg":
		return "audio/ogg"
	case "m4a":
		return "audio/mp4"
	case "amr":
		return "audio/amr"
	}
	return ""
}

// VoiceFormat returns the voice message format that word identifies, in the same form as Platform.VoiceFormat: the file extension in lower
// case, without the dot. It returns an empty string when word is not a known voice message format
func VoiceFormat(word string) string {
	format := strings.ToLower(strings.TrimPrefix(strings.TrimSpace(word), "."))
	if voiceType(format) == "" {
		return ""
	}
	return format
}

// voiceNotes converts the voice messages among the files to the voice message format that the app plays. When all is true, every audio
// file counts as a voice message, which is how the host sends a reply read aloud into files. The profile speech converts a file in
// another format when possible, and otherwise the file goes unchanged, so the app shows it like any other sound file. A recording at a
// URL is downloaded first, and a recording longer than Platform.VoiceLongest keeps its format. When the app has no voice message format
// or no speech engine is registered, voiceNotes returns the files unchanged. The returned func removes the files that voiceNotes made,
// and the caller calls it after the files were sent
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
			// A recording at a URL is downloaded first because the conversion needs a local file
			if path = g.borrowed(ctx, link, file); path == "" {
				continue
			}
			made = append(made, path)
		}
		// The length goes with the file because some apps require it, and the length decides whether the app plays the file as a voice
		// message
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
		file.Kind, file.Path, file.URL, file.ID, file.MIME = Voice, voice, "", "", voiceType(format)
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

// borrowed downloads the file at file.URL into a scratch file in the profile and returns the scratch file path. It returns an empty
// string when the file has no URL, the download fails or the download is larger than voiceLimit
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

// discard deletes every local file in files
func discard(files []File) {
	for _, file := range files {
		if file.Path != "" {
			os.Remove(file.Path)
		}
	}
}

// reading is the Reading for a reply that the connection plays aloud in the chat while the agent writes it. mu guards the reading
type reading struct {
	mu sync.Mutex
	Reading
	// fed reports whether Feed took part of the current message, so readOut does not feed the full message again
	fed bool
	// Accumulated reply text: redacted prefix followed by unredacted trailing text.
	text     strings.Builder
	scrubbed string
	said     int
	// Streamed reply text held back while it could still become a silence marker, which is never read aloud
	hold silence.Hold
}

// feed redacts completed spans incrementally and streams new segments to Reading without repeating spoken words.
// Must be called with r.mu held.
func (r *reading) feed(cfg *config.Config, done bool) {
	written := r.text.String()
	text, end := terminal.ChatSettled(cfg, written, r.scrubbed, done)
	r.text.Reset()
	r.text.WriteString(text)
	r.scrubbed = text[:end]
	from := 0
	for from < r.said && from < end && written[from] == text[from] {
		from++
	}
	if from < r.said {
		from = strings.LastIndexAny(text[:from], " \t\r\n") + 1
	}
	if end > from {
		r.Feed(text[from:end])
		r.fed = true
	}
	r.said = end
}

// read passes a reply event to the reading: a restart drops the unread text, and a delta feeds new text. It opens a reading first when
// the chat voice mode covers the reply and the connection plays speech for the chat, for example in a voice room with the bot
func (g *Gateway) read(ctx context.Context, f *follow, event Event) {
	if f.reading == nil && !g.reads(ctx, f) {
		return
	}
	f.reading.mu.Lock()
	defer f.reading.mu.Unlock()
	if event.Restart {
		f.reading.Restart()
		f.reading.text.Reset()
		f.reading.hold.Reset()
		f.reading.scrubbed, f.reading.said, f.reading.fed = "", 0, false
	}
	if event.Delta == "" {
		return
	}
	if safe := f.reading.hold.Feed(event.Delta); safe != "" {
		f.reading.text.WriteString(safe)
		f.reading.feed(f.link.Config, false)
	}
}

// heardAloud reports whether the chat voice mode reads the active reply aloud: voiceAll reads every reply, and voiceSpoken reads a reply
// to what a user said aloud
func (g *Gateway) heardAloud(ctx context.Context, link *Link, r *route) bool {
	r.mu.Lock()
	spoke := r.Spoke
	r.mu.Unlock()
	mode := g.voiceMode(ctx, link, r.chat())
	return mode == voiceAll || mode == voiceSpoken && spoke
}

// labour reports a work stage for the reply to a connection that speaks aloud. It reports each stage once, and only for a reply that the
// chat hears aloud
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

// reads opens a reading for the active reply and returns true. It returns false when no speech engine is registered, the connection
// cannot play speech for the chat, the chat voice mode skips the reply or the profile voice cannot speak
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

// readOut reads aloud the rest of a complete reply message, and feeds the full message first when fed is false. Unless the message is
// interim, the route then records that the host read the reply aloud, so aloud does not also read the reply into files. A reading
// that can tell (Sounding) and made no sound within readWait is ended at once and leaves the reply to aloud, so a reply is heard
// once: live, or from a file, never both and never neither
func (g *Gateway) readOut(ctx context.Context, f *follow, markdown string, interim bool) {
	text := g.draft(f.link.Config, f.route.voiced(markdown, interim))
	if strings.TrimSpace(text) == "" || f.reading == nil && !g.reads(ctx, f) {
		return
	}
	f.reading.mu.Lock()
	if f.reading.fed {
		// Message is complete; redact and read any buffered trailing text, with the held tail the finished reply delivers.
		f.reading.text.WriteString(f.reading.hold.Finish())
		f.reading.feed(f.link.Config, true)
	} else {
		f.reading.Feed(terminal.RedactChat(f.link.Config, text))
	}
	f.reading.Flush()
	f.reading.fed = false
	f.reading.text.Reset()
	f.reading.hold.Reset()
	f.reading.scrubbed, f.reading.said = "", 0
	sounding, tells := f.reading.Reading.(Sounding)
	f.reading.mu.Unlock()
	if interim {
		return
	}
	heard := true
	if tells {
		waiting, stop := context.WithTimeout(ctx, readWait)
		heard = sounding.Sounded(waiting)
		stop()
	}
	if !heard {
		f.link.Log().Info().Str("chat", f.link.Hashed(f.route.chat().ID)).Msg("Live reading of a reply made no sound; reading it into a file instead")
		g.readEnd(f, true)
	}
	f.route.mu.Lock()
	f.route.read = heard
	f.route.mu.Unlock()
}

// readEnd ends the reading for a finished reply, at once when cut is true
func (g *Gateway) readEnd(f *follow, cut bool) {
	if f.reading == nil {
		return
	}
	f.reading.Close(cut)
	f.reading = nil
}
