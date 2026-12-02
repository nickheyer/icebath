package gateway

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/slack-go/slack"

	"github.com/nickheyer/icebath/v2/internal/gateway"
	"github.com/nickheyer/icebath/v2/internal/gateway/wire"
	slackconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/platforms/slack/config"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Most images of the message a thread hangs under that come with the first message the app is called in there
const rootImages = 4

// How long Slack takes answers at the address of a pressed button or of a slash command, how many answers it takes at the address of a
// slash command, and how long a video Slack tells of as a file shared waits for the message it was shared with
const (
	answerFor    = 30 * time.Minute
	answersTaken = 5
	videoWait    = 750 * time.Millisecond
)

// Prompts Slack shows a person who opens a talk with the app, and the characters of the title of one that show
const (
	mostPrompts = 4
	promptTitle = 75
)

// A file of a message as Slack tells of it
type attached struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	Title    string `json:"title"`
	MIME     string `json:"mimetype"`
	Size     int64  `json:"size"`
	URL      string `json:"url_private_download"`
	Private  string `json:"url_private"`
	SubType  string `json:"subtype"`
	Duration int64  `json:"duration_ms"`
	// A file of a channel shared with another workspace, which Slack tells of only when asked
	Access string `json:"file_access"`
}

// A message as Slack tells of it
type posted struct {
	Type        string `json:"type"`
	SubType     string `json:"subtype"`
	User        string `json:"user"`
	BotID       string `json:"bot_id"`
	Username    string `json:"username"`
	Text        string `json:"text"`
	TS          string `json:"ts"`
	ThreadTS    string `json:"thread_ts"`
	Channel     string `json:"channel"`
	ChannelType string `json:"channel_type"`
	// Who wrote the message its thread hangs under
	ParentUser string `json:"parent_user_id"`
	// When its writer changed it, for a message its writer changed
	Edited *struct {
		TS string `json:"ts"`
	} `json:"edited"`
	// The bot that wrote it, as Slack shows it, the writer where Slack tells them with the message, and the app a message without a
	// person behind it came from
	BotProfile *struct {
		Name string `json:"name"`
	} `json:"bot_profile"`
	UserProfile *struct {
		Bot bool `json:"is_bot"`
	} `json:"user_profile"`
	AppID    string     `json:"app_id"`
	ClientID string     `json:"client_msg_id"`
	Files    []attached `json:"files"`
	// What it holds beside its text: the blocks Slack lays it out in, and the previews of links and the messages it forwards
	Blocks      []any `json:"blocks"`
	Attachments []any `json:"attachments"`
	// The marks people set on it, each with how many set it
	Reactions []struct {
		Name  string `json:"name"`
		Count int    `json:"count"`
	} `json:"reactions"`
}

// A message Slack's library read, as Slack tells of it
func told(m slack.Message) posted {
	var out posted
	if data, err := json.Marshal(m); err == nil {
		json.Unmarshal(data, &out)
	}
	return out
}

// A talk a person opened with the app as an agent of Slack's: who opened it, the direct chat and the thread it is in, and what the person
// looks at beside it
type opened struct {
	User    string  `json:"user_id"`
	Channel string  `json:"channel_id"`
	Thread  string  `json:"thread_ts"`
	Context *viewed `json:"context"`
}

// What a person looks at in Slack beside a talk with the app
type viewed struct {
	Channel  string `json:"channel_id"`
	Entities []struct {
		Type  string          `json:"type"`
		Value json.RawMessage `json:"value"`
	} `json:"entities"`
}

// The channel the person looks at, empty for none
func (v *viewed) channel() string {
	if v == nil {
		return ""
	}
	if v.Channel != "" {
		return v.Channel
	}
	for _, entity := range v.Entities {
		var held struct {
			Channel string `json:"channel_id"`
		}
		if json.Unmarshal(entity.Value, &held) == nil && held.Channel != "" {
			return held.Channel
		}
		var named string
		if strings.HasSuffix(entity.Type, "channel_id") && json.Unmarshal(entity.Value, &named) == nil && named != "" {
			return named
		}
	}
	return ""
}

// One event of a workspace as the socket carries it: a message, word that one was changed or taken back, which carries the message as
// it stands now or the time the one that is gone was written at with what it was, a mark set or taken off, a file shared, or a talk a
// person opened with the app
type envelope struct {
	TeamID string `json:"team_id"`
	Event  struct {
		posted
		Message  *posted `json:"message"`
		Previous *posted `json:"previous_message"`
		Deleted  string  `json:"deleted_ts"`
		Stamp    string  `json:"event_ts"`
		// A mark a person set: its name, who wrote the message it is on, and that message
		Reaction string `json:"reaction"`
		ItemUser string `json:"item_user"`
		Item     struct {
			Type    string `json:"type"`
			Channel string `json:"channel"`
			TS      string `json:"ts"`
		} `json:"item"`
		// A file shared: the file, the chat and who shared it
		FileID    string `json:"file_id"`
		ChannelID string `json:"channel_id"`
		UserID    string `json:"user_id"`
		File      struct {
			ID string `json:"id"`
		} `json:"file"`
		// A talk a person opened with the app as an agent of Slack's, what the person looks at beside it, and the tab of the app they opened
		Opened  *opened `json:"assistant_thread"`
		Context *viewed `json:"context"`
		Viewing *viewed `json:"app_context"`
		Tab     string  `json:"tab"`
	} `json:"event"`
}

// A name that calls a person or a channel, or a link, as Slack writes it into a message
var marked = regexp.MustCompile(`<([@#!]?)([^>|]+)(?:\|([^>]*))?>`)

// Makes something of one event of a workspace by its kind
func (a *app) event(payload json.RawMessage) {
	var e envelope
	if json.Unmarshal(payload, &e) != nil {
		return
	}
	w := a.in(e.TeamID)
	switch e.Event.Type {
	case "message", "app_mention":
		a.message(w, e)
	case "reaction_added", "reaction_removed":
		a.reacted(w, e)
	case "file_shared":
		a.filed(w, e)
	case "assistant_thread_started", "assistant_thread_context_changed":
		a.started(w, e)
	case "app_home_opened", "app_context_changed":
		a.looked(w, e)
	}
}

// Hands a message people wrote to the host, and tells it of one its writer changed or took back. The app's own messages and the notes
// Slack tells of are left out
func (a *app) message(w workspace, e envelope) {
	m := e.Event.posted
	edited := false
	switch m.SubType {
	case "message_deleted":
		// What the app takes back itself, such as a part of a reply it wrote again, is no person's doing
		gone := e.Event.Previous
		if e.Event.Deleted == "" || m.Channel == "" || gone != nil && a.ours(gone.User, gone.BotID) {
			return
		}
		place := a.place(w, m.Channel, m.ChannelType)
		if gone != nil && gone.ThreadTS != "" && gone.ThreadTS != e.Event.Deleted {
			place.Thread = gone.ThreadTS
		}
		a.link.Receive(gateway.Message{ID: e.Event.Deleted, Chat: place, Withdrawn: true})
		return
	case "message_changed":
		// Slack tells of a change for other things too, such as the preview of a link, which name nobody who changed anything
		changed := e.Event.Message
		if changed == nil || changed.Edited == nil || changed.TS == "" {
			return
		}
		channel, kind := m.Channel, m.ChannelType
		m, edited = *changed, true
		m.Channel, m.ChannelType = channel, kind
	}
	switch m.SubType {
	case "", "file_share", "thread_broadcast", "bot_message", "me_message", "document_mention":
	default:
		return
	}
	if a.ours(m.User, m.BotID) || m.TS == "" || m.Channel == "" {
		return
	}
	place := a.place(w, m.Channel, m.ChannelType)
	if m.ThreadTS != "" && m.ThreadTS != m.TS {
		place.Thread = m.ThreadTS
	}
	from := a.writer(w, m)
	// A message in a thread the app's own message began is one the app takes part in
	out := gateway.Message{ID: m.TS, Chat: place, From: from, Mentioned: place.Kind == gateway.Direct || m.Type == "app_mention",
		Time: stamp(m.TS), Edited: edited, Joined: place.Thread != "" && w.wrote(m.ParentUser, "")}
	// Whether the message calls the app or others is read from its own text and from what its blocks call outside what they quote
	out.Text = a.banged(a.written(w, m.Text, &out))
	out.Mentioned = out.Mentioned || mentions(m.Blocks, w.user)
	command := strings.HasPrefix(out.Text, "/")
	// What the message holds beside its text comes after it, unless it is a command, which runs as it was typed
	if whole := said(m, w.user); !command && whole != m.Text {
		out.Text = a.written(w, whole, nil)
	}
	if m.SubType == "me_message" && out.Text != "" {
		out.Text = "*" + strs.Filled(from.Name, from.ID) + " " + out.Text + "*"
	}
	out.Others = out.Others && !out.Mentioned
	for _, f := range m.Files {
		if file, ok := a.file(w, f); ok {
			out.Files = append(out.Files, file)
		}
	}
	if out.Text == "" && len(out.Files) == 0 {
		return
	}
	if place.Kind == gateway.Direct && place.Thread != "" && !command && !edited {
		a.firstNamed(place, out.Text)
	}
	a.rooted(w, &out)
	// A person who looks at a channel beside their talk with the app in a direct chat has the agent told which
	if looking := a.beside(w, from.ID, e); place.Kind == gateway.Direct && looking != "" && looking != place.ID && !command {
		at := a.place(w, looking, "")
		out.Text = fmt.Sprintf("[The person looks at %s in Slack beside this talk]\n\n%s", strs.Filled(at.Title, "#"+looking), out.Text)
	}
	a.asked(place, m.TS, from.ID)
	a.link.Receive(out)
}

// The text with a command of the chats that was written after an exclamation mark written after a slash instead, as people write such
// commands in Slack, where a message that starts with a slash is a command of Slack's own. Only a word the chats know as a command is
// taken so
func (a *app) banged(text string) string {
	rest, ok := strings.CutPrefix(text, "!")
	fields := strings.Fields(rest)
	if !ok || len(fields) == 0 {
		return text
	}
	word, _, _ := strings.Cut(fields[0], "@")
	a.mu.Lock()
	known := a.commands[strings.ToLower(word)]
	a.mu.Unlock()
	if !known {
		return text
	}
	return "/" + rest
}

// Names a thread of a direct chat after the first message written in it, once: one Slack began, as it does for a talk opened with an app
// that is an agent of Slack's, as one the app began is named as it begins
func (a *app) firstNamed(place gateway.Chat, text string) {
	a.mu.Lock()
	_, named := a.titled.get(spot(place))
	a.titled.put(spot(place), true, threadKept)
	a.mu.Unlock()
	if named {
		return
	}
	go func() {
		ctx, cancel := context.WithTimeout(a.link.Context(), 15*time.Second)
		defer cancel()
		if err := a.title(ctx, place, text); err != nil {
			a.link.Log().Debug().Str("chat", place.ID).Err(err).Msg("Slack did not name a thread of a direct chat")
		}
	}()
}

// Keeps who wrote last in a thread, and in the thread a message outside any would begin, as a reply streamed there is shown to them
func (a *app) asked(place gateway.Chat, ts, person string) {
	if person == "" {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	a.askers.put(spot(place), person, threadKept)
	if place.Thread == "" && ts != "" {
		a.askers.put(spot(gateway.Chat{ID: place.ID, Thread: ts}), person, threadKept)
	}
}

// Hands the host a mark a person set on a message, or took off it, in the thread that message is in, and hands the message to the agent
// where the profile has marks of the kind do that. The marks of the app itself are no person's
func (a *app) reacted(w workspace, e envelope) {
	event := e.Event
	if event.Item.Type != "message" || event.User == "" || event.Item.TS == "" || event.Item.Channel == "" || event.Reaction == "" ||
		a.ours(event.User, "") {
		return
	}
	place := a.place(w, event.Item.Channel, "")
	ctx, cancel := context.WithTimeout(a.link.Context(), 15*time.Second)
	defer cancel()
	// Slack tells the message the mark is on, and the thread it is in, when asked for the replies of that message from it to it
	var item *posted
	if found, _, _, err := w.api.GetConversationRepliesContext(ctx, &slack.GetConversationRepliesParameters{ChannelID: event.Item.Channel,
		Timestamp: event.Item.TS, Oldest: event.Item.TS, Latest: event.Item.TS, Inclusive: true, Limit: 2}); err == nil {
		for _, message := range found {
			if message.Timestamp == event.Item.TS {
				held := told(message)
				item = &held
			}
		}
	}
	if item != nil && item.ThreadTS != "" && item.ThreadTS != event.Item.TS {
		place.Thread = item.ThreadTS
	}
	from := a.person(w, event.User)
	emoji, removed := emojiOf(event.Reaction), event.Type == "reaction_removed"
	a.link.Receive(gateway.Message{Chat: place, From: from, Reaction: &gateway.Reaction{Message: event.Item.TS, Emoji: emoji, Removed: removed}})
	if !a.triggers(event.Reaction, a.ours(event.ItemUser, "") || item != nil && a.ours(item.User, item.BotID)) {
		return
	}
	// A reaction that hands its message to the agent, as the profile asks, is said by the person who set it about the message it is on: in
	// the thread of that message or under it, or where the profile sends such reactions
	out := gateway.Message{ID: strings.Join([]string{"reaction", event.Item.TS, event.User, event.Reaction, event.Type, event.Stamp}, ":"),
		Chat: place, From: from, Text: "reacted with " + emoji, Mentioned: true, Reply: &gateway.Quote{ID: event.Item.TS}}
	if removed {
		out.Text = "took back the reaction " + emoji
	}
	if out.Chat.Thread == "" {
		out.Chat.Thread = event.Item.TS
	}
	if item != nil {
		out.Reply.From, out.Reply.Own = a.writer(w, *item), a.ours(item.User, item.BotID)
		out.Reply.Text = a.written(w, recounted(*item, w.user), nil)
	}
	if target := strings.TrimSpace(a.link.Config.GetString(slackconfig.TriggerTarget)); target != "" {
		channel, thread, _ := strings.Cut(target, ":")
		out.Chat = a.place(w, strings.TrimSpace(channel), "")
		out.Chat.Thread = strings.TrimSpace(thread)
	}
	a.link.Receive(out)
}

// Whether a reaction of the name hands the message it is on to the agent: the profile names the emoji among its reaction triggers, or
// takes every emoji, which counts on the app's own messages alone
func (a *app) triggers(name string, own bool) bool {
	every := false
	for _, item := range a.link.Config.GetStringSlice(slackconfig.Triggers) {
		for _, word := range strings.FieldsFunc(item, func(r rune) bool { return r == ',' || unicode.IsSpace(r) }) {
			switch word = strings.Trim(word, ":"); strings.ToLower(word) {
			case "", "false", "0", "no", "off":
			case "true", "1", "yes", "on", "all", "*":
				every = true
			default:
				if word == strings.Trim(name, ":") {
					return true
				}
			}
		}
	}
	return every && own
}

// Hands on a video a person shared that Slack told of only as a file shared, as it does for a video it is still working on: the message
// it was shared with is waited for a moment, and the video goes on as that message where none came with it
func (a *app) filed(w workspace, e envelope) {
	event := e.Event
	channel, id := event.ChannelID, strs.Filled(event.FileID, event.File.ID)
	if channel == "" || id == "" {
		return
	}
	ctx, cancel := context.WithTimeout(a.link.Context(), 15*time.Second)
	defer cancel()
	file, _, _, err := w.api.GetFileInfoContext(ctx, id, 0, 0)
	if err != nil || file == nil {
		a.link.Log().Debug().Str("file", id).Err(err).Msg("Slack did not tell of a file shared")
		return
	}
	user := strs.Filled(event.UserID, file.User)
	if !strings.HasPrefix(file.Mimetype, "video/") || user == "" || a.ours(user, "") {
		return
	}
	ts, thread := shareOf(file.Shares, channel)
	ts = strs.Filled(ts, event.Stamp)
	select {
	case <-time.After(videoWait):
	case <-a.link.Context().Done():
		return
	}
	video, ok := a.file(w, attached{ID: file.ID, Name: file.Name, Title: file.Title, MIME: file.Mimetype, Size: int64(file.Size),
		URL: file.URLPrivateDownload, Private: file.URLPrivate, Duration: int64(file.DurationMs), Access: file.FileAccess})
	if !ok {
		return
	}
	place := a.place(w, channel, "")
	if thread != "" && thread != ts {
		place.Thread = thread
	}
	// The message the video was shared with carries the same id, so the host takes the video once, as whichever came first
	out := gateway.Message{ID: ts, Chat: place, From: a.person(w, user), Files: []gateway.File{video}, Mentioned: place.Kind == gateway.Direct,
		Time: stamp(ts)}
	a.rooted(w, &out)
	a.asked(place, ts, user)
	a.link.Receive(out)
}

// Where a file was shared: in the chat given where it was shared there, else in the first chat it was shared in, with the thread of the
// message it came with
func shareOf(shares slack.Share, channel string) (ts, thread string) {
	var first *slack.ShareFileInfo
	for _, kind := range []map[string][]slack.ShareFileInfo{shares.Public, shares.Private} {
		for _, at := range slices.Sorted(maps.Keys(kind)) {
			found := kind[at]
			if len(found) == 0 {
				continue
			}
			if at == channel {
				return found[0].Ts, found[0].ThreadTs
			}
			if first == nil {
				first = &found[0]
			}
		}
	}
	if first == nil {
		return "", ""
	}
	return first.Ts, first.ThreadTs
}

// Keeps what a person looks at beside a talk they opened with the app as an agent of Slack's, and offers them the suggested prompts of
// the profile in that talk
func (a *app) started(w workspace, e envelope) {
	talk := e.Event.Opened
	if talk == nil || talk.Channel == "" {
		return
	}
	a.learn(talk.Channel, w.team)
	a.look(w, talk.User, talk.Context.channel())
	a.readied(w, talk.Channel, talk.Thread, talk.User)
	a.suggest(w, talk.Channel, talk.Thread)
}

// Keeps what a person looks at beside their talk with the app as an agent of Slack's. The direct chat with the app a person opened has
// its session readied and the suggested prompts of the profile offered
func (a *app) looked(w workspace, e envelope) {
	event := e.Event
	if event.Type == "app_home_opened" && event.Tab != "messages" {
		return
	}
	person := strs.Filled(event.User, event.UserID)
	a.look(w, person, strs.Filled(event.Context.channel(), event.Viewing.channel()))
	if channel := strs.Filled(event.Channel, event.ChannelID); event.Type == "app_home_opened" && channel != "" {
		a.learn(channel, w.team)
		a.readied(w, channel, "", person)
		a.suggest(w, channel, "")
	}
}

// Has the host ready the session of a direct chat with the app, or of a thread of it, that a person opened without writing there yet,
// as their first message would
func (a *app) readied(w workspace, channel, thread, person string) {
	if person == "" || a.ours(person, "") {
		return
	}
	place := a.place(w, channel, "im")
	place.Thread = thread
	a.asked(place, "", person)
	a.link.Opened(place, a.person(w, person))
}

// Keeps the channel a person looks at beside their talk with the app, none for empty
func (a *app) look(w workspace, person, channel string) {
	if person == "" {
		return
	}
	a.mu.Lock()
	a.viewing.put(w.team+"\x00"+person, channel, threadKept)
	a.mu.Unlock()
}

// The channel a person looks at beside their talk with the app, as the event tells it or as Slack told it last, empty for none
func (a *app) beside(w workspace, person string, e envelope) string {
	if looking := strs.Filled(e.Event.Context.channel(), e.Event.Viewing.channel()); looking != "" {
		return looking
	}
	if e.Event.Opened != nil {
		if looking := e.Event.Opened.Context.channel(); looking != "" {
			return looking
		}
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	looking, _ := a.viewing.get(w.team + "\x00" + person)
	return looking
}

// Offers the suggested prompts of the profile in a talk with the app, in the thread given or in the whole direct chat, as many as Slack
// shows, each title as long as Slack shows it
func (a *app) suggest(w workspace, channel, thread string) {
	listed, _ := a.link.Config.Get(slackconfig.Prompts).([]any)
	params := slack.AssistantThreadsSetSuggestedPromptsParameters{Title: strings.TrimSpace(a.link.Config.GetString(slackconfig.PromptsTitle)),
		ChannelID: channel, ThreadTS: thread}
	for _, item := range listed {
		entry, _ := item.(map[string]any)
		title, _ := entry[slackconfig.PromptTitle].(string)
		message, _ := entry[slackconfig.PromptMessage].(string)
		if title, message = strings.TrimSpace(title), strings.TrimSpace(message); title == "" || message == "" {
			continue
		}
		if params.AddPrompt(strs.Head(title, promptTitle), message); len(params.Prompts) == mostPrompts {
			break
		}
	}
	if len(params.Prompts) == 0 {
		return
	}
	ctx, cancel := context.WithTimeout(a.link.Context(), 15*time.Second)
	defer cancel()
	if err := w.api.SetAssistantThreadsSuggestedPromptsContext(ctx, params); err != nil {
		a.link.Log().Debug().Str("chat", channel).Err(err).Msg("Slack did not take the suggested prompts")
	}
}

// Who wrote a message: a person as Slack knows them, or a bot by the name it shows. A message with a bot's profile, of a writer Slack
// says is a bot, and one an app posted with no id of a message a person typed are a bot's too, but for the people the profile has their
// messages posted through Slack's API count as their own
func (a *app) writer(w workspace, m posted) gateway.Person {
	if m.User == "" {
		name := m.Username
		if m.BotProfile != nil {
			name = strs.Filled(m.BotProfile.Name, name)
		}
		return gateway.Person{ID: strs.Filled(m.BotID, m.AppID), Name: name, Bot: true}
	}
	from := a.person(w, m.User)
	relayed := m.AppID != "" && m.ClientID == "" && !slices.Contains(a.link.Config.GetStringSlice(slackconfig.APIPeople), m.User)
	from.Bot = from.Bot || m.BotID != "" || m.BotProfile != nil || m.UserProfile != nil && m.UserProfile.Bot || relayed
	return from
}

// The text Slack wrote with its own marks, as the text they stand for: a name that calls the app is dropped, any other name is the
// person's, a group, a workspace and a date are their own words. Where a message is given, a name of the app says the message calls it,
// and one that opens the message by calling another person makes it one to them where the profile has such messages left to them
func (a *app) written(w workspace, text string, out *gateway.Message) string {
	opened := strings.TrimSpace(text)
	first := true
	done := strings.TrimSpace(marked.ReplaceAllStringFunc(text, func(mark string) string {
		parts := marked.FindStringSubmatch(mark)
		leading := first && strings.HasPrefix(opened, mark)
		first = false
		switch parts[1] {
		case "@":
			if parts[2] == w.user {
				if out != nil {
					out.Mentioned = true
				}
				return ""
			}
			who := a.person(w, parts[2])
			if out != nil {
				out.Others = out.Others || who.Bot || leading && a.link.Config.GetBool(slackconfig.IgnoreOthers)
			}
			return "@" + strs.Filled(who.Name, parts[3], parts[2])
		case "#":
			return "#" + strs.Filled(parts[3], parts[2])
		case "!":
			switch kind, rest, _ := strings.Cut(parts[2], "^"); kind {
			case "subteam":
				return "@" + strings.TrimPrefix(strs.Filled(parts[3], parts[2]), "@")
			case "team":
				return "@" + strs.Filled(parts[3], rest)
			case "date":
				return strs.Filled(parts[3], parts[2])
			}
			return "@" + strs.Filled(parts[3], parts[2])
		}
		if parts[3] != "" && parts[3] != parts[2] {
			return parts[3] + " (" + parts[2] + ")"
		}
		return parts[2]
	}))
	return unescape.Replace(done)
}

// What Slack writes in place of the marks of its own that a person typed
var unescape = strings.NewReplacer("&lt;", "<", "&gt;", ">", "&amp;", "&")

// When a message was written, which its id says
func stamp(ts string) time.Time {
	seconds, err := strconv.ParseFloat(ts, 64)
	if err != nil {
		return time.Time{}
	}
	return time.Unix(0, int64(seconds*float64(time.Second)))
}

// A file of a message as the host knows files, the address of a file of a channel shared with another workspace asked of Slack, false
// for one Slack tells no address of
func (a *app) file(w workspace, f attached) (gateway.File, bool) {
	if f.URL == "" && f.Private == "" && f.Access == "check_file_info" && f.ID != "" {
		f.URL = a.shared(w, f.ID)
	}
	return fileOf(f)
}

// A file of a message as the host knows files, by the address Slack told its bytes are read from, false where it told none. A clip
// recorded in Slack is a voice message, however Slack names its kind
func fileOf(f attached) (gateway.File, bool) {
	kind := gateway.KindOf(f.Name)
	if family, _, _ := strings.Cut(f.MIME, "/"); kind == gateway.Document {
		switch family {
		case "image":
			kind = gateway.Image
		case "audio":
			kind = gateway.Audio
		case "video":
			kind = gateway.Video
		}
	}
	if f.SubType == "slack_audio" || strings.HasPrefix(strings.ToLower(f.Name), "audio_message") {
		kind = gateway.Voice
	}
	address := strs.Filled(f.URL, f.Private)
	if address == "" {
		return gateway.File{}, false
	}
	return gateway.File{Kind: kind, Name: strs.Filled(f.Name, f.Title), MIME: f.MIME, Size: f.Size, Seconds: float64(f.Duration) / 1000,
		ID: address}, true
}

// The address of a file of a channel shared with another workspace, which Slack tells only when asked, empty when it tells none
func (a *app) shared(w workspace, id string) string {
	ctx, cancel := context.WithTimeout(a.link.Context(), 15*time.Second)
	defer cancel()
	file, _, _, err := w.api.GetFileInfoContext(ctx, id, 0, 0)
	if err != nil || file == nil {
		a.link.Log().Debug().Str("file", id).Err(err).Msg("Slack did not tell where a shared file is")
		return ""
	}
	return strs.Filled(file.URLPrivateDownload, file.URLPrivate)
}

// Gives the first message that calls the app in a thread it was not called in since it connected the images of the message the thread
// hangs under, a few at most, as the agent may know nothing yet of what the thread is about
func (a *app) rooted(w workspace, out *gateway.Message) {
	place := out.Chat
	if place.Thread == "" || !out.Mentioned && !out.Joined {
		return
	}
	key := w.team + "\x00" + place.ID + "\x00" + place.Thread
	a.mu.Lock()
	_, seen := a.called.get(key)
	a.called.put(key, true, threadKept)
	a.mu.Unlock()
	if seen {
		return
	}
	ctx, cancel := context.WithTimeout(a.link.Context(), 15*time.Second)
	defer cancel()
	found, _, _, err := w.api.GetConversationRepliesContext(ctx, &slack.GetConversationRepliesParameters{ChannelID: place.ID,
		Timestamp: place.Thread, Limit: 1, Inclusive: true})
	if err != nil || len(found) == 0 || found[0].Timestamp != place.Thread {
		return
	}
	var images []gateway.File
	for _, f := range told(found[0]).Files {
		if image, ok := a.file(w, f); ok && image.Kind == gateway.Image && len(images) < rootImages {
			images = append(images, image)
		}
	}
	out.Files = append(images, out.Files...)
}

// Where a message of the channel is written as the host knows chats, in the workspace given, the kind told with the message when Slack
// told it
func (a *app) place(w workspace, channel, kind string) gateway.Chat {
	place, _ := a.placed(w, channel, kind)
	return place
}

// Where a message of the channel is written, and whether Slack told of the channel or it was guessed from its id
func (a *app) placed(w workspace, channel, kind string) (gateway.Chat, bool) {
	key := w.team + "\x00" + channel
	a.mu.Lock()
	found, ok := a.channels[key]
	a.mu.Unlock()
	if ok && time.Since(found.at) < knownFor {
		return found.value, true
	}
	place := gateway.Chat{ID: channel, Scope: w.team}
	switch kind {
	case "im":
		place.Kind = gateway.Direct
	case "mpim":
		place.Kind = gateway.Group
	case "channel", "group":
		place.Kind = gateway.Channel
	}
	ctx, cancel := context.WithTimeout(a.link.Context(), 15*time.Second)
	defer cancel()
	info, err := w.api.GetConversationInfoContext(ctx, &slack.GetConversationInfoInput{ChannelID: channel})
	if err != nil {
		// A channel the app may not read about is told by its id: a direct chat by D, a chat of several people by G, a channel
		// otherwise. What is guessed so is not kept, so Slack is asked again the next time
		if place.Kind == "" {
			switch channel[:min(len(channel), 1)] {
			case "D":
				place.Kind = gateway.Direct
			case "G":
				place.Kind = gateway.Group
			default:
				place.Kind = gateway.Channel
			}
		}
		return place, false
	}
	switch {
	case info.IsIM:
		// A direct chat is called after the person the app talks with there, as the list of its chats calls it
		place.Kind = gateway.Direct
		if info.User != "" {
			place.Title = a.person(w, info.User).Name
		}
	case info.IsMpIM:
		place.Kind = gateway.Group
	default:
		place.Kind, place.Title = gateway.Channel, "#"+info.Name
	}
	a.mu.Lock()
	if a.channels == nil {
		a.channels = map[string]known[gateway.Chat]{}
	}
	a.channels[key] = known[gateway.Chat]{place, time.Now()}
	a.mu.Unlock()
	a.learn(channel, w.team)
	return place, true
}

// The person of the id as Slack knows them in the workspace: what they are called, their handle and their email address
func (a *app) person(w workspace, id string) gateway.Person {
	key := w.team + "\x00" + id
	a.mu.Lock()
	found, ok := a.people[key]
	a.mu.Unlock()
	if ok && time.Since(found.at) < knownFor {
		return found.value
	}
	person := gateway.Person{ID: id}
	ctx, cancel := context.WithTimeout(a.link.Context(), 15*time.Second)
	defer cancel()
	if info, err := w.api.GetUserInfoContext(ctx, id); err == nil {
		person.Name = strs.Filled(info.Profile.DisplayName, info.RealName, info.Name)
		// A workflow writes as a bot of its own, and so does a user that stands for an app
		person.Bot = info.IsBot || info.IsWorkflowBot || info.Profile.BotID != ""
		if info.Name != "" {
			person.Aliases = append(person.Aliases, "@"+info.Name)
		}
		if info.Profile.Email != "" {
			person.Aliases = append(person.Aliases, info.Profile.Email)
		}
	}
	a.mu.Lock()
	if a.people == nil {
		a.people = map[string]known[gateway.Person]{}
	}
	a.people[key] = known[gateway.Person]{person, time.Now()}
	a.mu.Unlock()
	return person
}

// Emoji the buttons under a reply for a thumb up or down reach the host as, by what a press of each carries
var feedback = map[string]string{"positive": "👍", "negative": "👎"}

// Hands a press on a message of the app to the host, with what it carries whole and where its answer is posted kept for when the host
// answers it: a button pressed or a choice picked in any block of the message, the app's own or one a plugin drew, a shortcut of the
// app run on the message, and a button or a menu of an attachment. A press of a thumb under a reply reaches the host as that emoji set
// on the reply. The address a press on a message only one person sees came with is kept, as Slack changes and takes back such a message
// there alone
func (a *app) pressed(payload json.RawMessage) {
	var press slack.InteractionCallback
	if json.Unmarshal(payload, &press) != nil {
		return
	}
	w := a.in(press.Team.ID)
	message := strs.Filled(press.Container.MessageTs, press.MessageTs, press.Message.Timestamp)
	place := gateway.Chat{ID: strs.Filled(press.Container.ChannelID, press.Channel.ID)}
	var data string
	switch press.Type {
	case slack.InteractionTypeBlockActions:
		if len(press.ActionCallback.BlockActions) == 0 {
			return
		}
		action := press.ActionCallback.BlockActions[0]
		if action.Type == "feedback_buttons" {
			if emoji, ok := feedback[action.Value]; ok && message != "" && place.ID != "" {
				a.link.Receive(gateway.Message{Chat: a.pressedIn(w, press, message), From: a.person(w, press.User.ID),
					Reaction: &gateway.Reaction{Message: message, Emoji: emoji}})
			}
			return
		}
		data = picked(*action, linked(payload))
	case slack.InteractionTypeInteractionMessage:
		if len(press.ActionCallback.AttachmentActions) == 0 {
			return
		}
		action := press.ActionCallback.AttachmentActions[0]
		if data = action.Value; data == "" && len(action.SelectedOptions) > 0 {
			data = action.SelectedOptions[0].Value
		}
	case slack.InteractionTypeMessageAction:
		data = press.CallbackID
	}
	if data == "" || place.ID == "" {
		return
	}
	place = a.pressedIn(w, press, message)
	token := strs.Random(12)
	if press.Container.IsEphemeral && press.ResponseURL != "" && message != "" {
		a.mu.Lock()
		a.ephemerals.put(message, press.ResponseURL, threadKept)
		a.mu.Unlock()
	}
	a.mu.Lock()
	if a.answers == nil {
		a.answers = map[string]string{}
	}
	a.answers[token] = press.ResponseURL
	a.mu.Unlock()
	time.AfterFunc(answerFor, func() {
		a.mu.Lock()
		delete(a.answers, token)
		a.mu.Unlock()
	})
	a.link.Receive(gateway.Message{ID: token, Chat: place, From: a.person(w, press.User.ID),
		Press: &gateway.Press{Data: data, Message: message, Token: token}})
}

// Where the message a press was made on is, its thread among it
func (a *app) pressedIn(w workspace, press slack.InteractionCallback, message string) gateway.Chat {
	place := a.place(w, strs.Filled(press.Container.ChannelID, press.Channel.ID), "")
	if thread := strs.Filled(press.Container.ThreadTs, press.Message.ThreadTimestamp); thread != "" && thread != message {
		place.Thread = thread
	}
	return place
}

// Whether the element pressed opens an address, as a button of a link does, which carries nothing back
func linked(payload json.RawMessage) bool {
	var press struct {
		Actions []struct {
			URL string `json:"url"`
		} `json:"actions"`
	}
	return json.Unmarshal(payload, &press) == nil && len(press.Actions) > 0 && press.Actions[0].URL != ""
}

// What a press of an element of a block carries back whole: the value of a button or of the options picked, several of them with commas
// between, or, for a pick of people, chats, a date or a time, which carry no value of the poster's own, the element's action id with
// what was picked after a colon, as for a button that carries no value. A button that opens an address carries nothing
func picked(action slack.BlockAction, address bool) string {
	if action.Value != "" {
		return action.Value
	}
	if action.SelectedOption.Value != "" {
		return action.SelectedOption.Value
	}
	var values []string
	for _, option := range action.SelectedOptions {
		values = append(values, option.Value)
	}
	if len(values) > 0 {
		return strings.Join(values, ",")
	}
	if action.Type == "button" && address || action.ActionID == "" {
		return ""
	}
	chosen := slices.Concat([]string{action.SelectedUser}, action.SelectedUsers, []string{action.SelectedChannel}, action.SelectedChannels,
		[]string{action.SelectedConversation}, action.SelectedConversations, []string{action.SelectedDate, action.SelectedTime})
	if action.SelectedDateTime != 0 {
		chosen = append(chosen, strconv.FormatInt(action.SelectedDateTime, 10))
	}
	if picks := slices.DeleteFunc(chosen, func(pick string) bool { return pick == "" }); len(picks) > 0 {
		return action.ActionID + ":" + strings.Join(picks, ",")
	}
	return action.ActionID
}

// Says something to the one who pressed a button, which nobody else in the chat sees
func (a *app) Acknowledge(ctx context.Context, press gateway.Press, text string) error {
	a.mu.Lock()
	address := a.answers[press.Token]
	delete(a.answers, press.Token)
	a.mu.Unlock()
	if address == "" || text == "" {
		return nil
	}
	return wire.JSON(ctx, a.link.Client(30*time.Second), http.MethodPost, address, nil,
		map[string]any{"text": text, "response_type": "ephemeral", "replace_original": false}, nil)
}

// A slash command of the app, whose answers go to the one who typed it alone: the address Slack takes them at and how many it took there,
// and who typed it in which workspace and chat
type private struct {
	address string
	used    int
	user    string
	team    string
	channel string
	thread  string
}

// Whether the id is that of a slash command, which is no message of its chat
func (a *app) commandOf(id string) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	_, ok := a.privates[id]
	return ok
}

// Keeps the commands the profile's chats run, by name and alias, so what follows /icebath is told apart as a command or as words for the
// agent. Slack takes the slash commands of an app from the settings of the app alone, so nothing goes to Slack
func (a *app) Menu(_ context.Context, commands []gateway.Command) error {
	known := map[string]bool{}
	for _, command := range commands {
		known[strings.ToLower(command.Name)] = true
		for _, alias := range command.Aliases {
			known[strings.ToLower(alias)] = true
		}
	}
	a.mu.Lock()
	a.commands = known
	a.mu.Unlock()
	return nil
}

// What a slash command is answered with at once, which only the one who typed it sees: that it runs. Nil for a payload that is no command
func running(payload json.RawMessage) map[string]any {
	var typed slack.SlashCommand
	if json.Unmarshal(payload, &typed) != nil || typed.Command == "" {
		return nil
	}
	shown := strings.ReplaceAll(strs.Clip(strs.Line(typed.Command+" "+typed.Text), 80), "`", "'")
	return map[string]any{"response_type": "ephemeral", "text": "Running `" + shown + "`…"}
}

// Hands a slash command of the app to the host as a message that calls the bot, whose answer goes to the one who typed it alone where
// Slack gave an address for it. A command named for the app carries what follows it: a command the profile's chats run, such as
// /icebath new, or anything else, which reaches the agent as it was written, /help for nothing. Any other command of the app is itself
// the command. A command typed in a thread runs in that thread
func (a *app) slashed(payload json.RawMessage) {
	var typed slack.SlashCommand
	if json.Unmarshal(payload, &typed) != nil || typed.ChannelID == "" || typed.UserID == "" {
		return
	}
	var where struct {
		Thread    string `json:"thread_ts"`
		Message   string `json:"message_ts"`
		Container struct {
			Thread  string `json:"thread_ts"`
			Message string `json:"message_ts"`
		} `json:"container"`
	}
	json.Unmarshal(payload, &where)
	w := a.in(typed.TeamID)
	place := a.place(w, typed.ChannelID, "")
	place.Thread = strs.Filled(where.Thread, where.Container.Thread, where.Message, where.Container.Message)
	id := strs.Filled(typed.TriggerID, strs.Random(12))
	a.mu.Lock()
	if a.privates == nil {
		a.privates = map[string]*private{}
	}
	a.privates[id] = &private{address: typed.ResponseURL, user: typed.UserID, team: w.team, channel: typed.ChannelID, thread: place.Thread}
	a.mu.Unlock()
	time.AfterFunc(answerFor, func() {
		a.mu.Lock()
		delete(a.privates, id)
		a.mu.Unlock()
	})
	a.asked(place, "", typed.UserID)
	a.link.Receive(gateway.Message{ID: id, Chat: place, From: a.person(w, typed.UserID), Text: a.commanded(typed.Command, typed.Text, w.name),
		Mentioned: true, Private: true})
}

// The text of a slash command as the host reads it
func (a *app) commanded(command, text, name string) string {
	text = strings.TrimSpace(text)
	if word := strings.ToLower(strings.TrimPrefix(command, "/")); word != "icebath" && word != strings.ToLower(name) {
		return strings.TrimSpace(command + " " + text)
	}
	if text == "" {
		return "/help"
	}
	first, rest, _ := strings.Cut(text, " ")
	first = strings.TrimPrefix(first, "/")
	a.mu.Lock()
	known := a.commands
	a.mu.Unlock()
	// Until the host told the commands of the chats, what follows the command is taken for one
	if known == nil || known[strings.ToLower(first)] {
		return strings.TrimSpace("/" + first + " " + strings.TrimSpace(rest))
	}
	return text
}
