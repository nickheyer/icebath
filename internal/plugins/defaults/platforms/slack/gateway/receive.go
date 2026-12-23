package gateway

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/slack-go/slack"

	"github.com/lotekrelay/icebath/v2/internal/gateway"
	"github.com/lotekrelay/icebath/v2/internal/gateway/wire"
	slackconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/platforms/slack/config"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// rootImages caps how many images are pulled from a thread's root message on first mention.
const rootImages = 4

// response_url TTL, per-command response cap, and settle delay for video file_shared events.
const (
	answerFor    = 30 * time.Minute
	answersTaken = 5
	videoWait    = 750 * time.Millisecond
)

// mostPrompts is Slack's limit of four suggested prompts per assistant thread.
const mostPrompts = 4

// attached decodes a Slack file object attached to a message.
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
	// Indicates a shared-channel file requiring files.info lookup for its download URL.
	Access string `json:"file_access"`
}

// posted decodes a Slack message payload.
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
	// Author user ID of the parent thread root message.
	ParentUser string `json:"parent_user_id"`
	// Present when the message has been edited by its author.
	Edited *struct {
		TS string `json:"ts"`
	} `json:"edited"`
	// Bot and user profile metadata used to identify automated senders.
	BotProfile *struct {
		Name string `json:"name"`
	} `json:"bot_profile"`
	UserProfile *struct {
		Bot bool `json:"is_bot"`
	} `json:"user_profile"`
	AppID    string `json:"app_id"`
	ClientID string `json:"client_msg_id"`
	// Team of the author, which differs from the workspace for people from another organization.
	UserTeam string     `json:"user_team"`
	Team     string     `json:"team"`
	Files    []attached `json:"files"`
	// Rich layout blocks and link/forward attachments accompanying the text.
	Blocks      []any `json:"blocks"`
	Attachments []any `json:"attachments"`
	// Emoji reactions and their user counts.
	Reactions []struct {
		Name  string `json:"name"`
		Count int    `json:"count"`
	} `json:"reactions"`
}

// told converts a slack-go Message into posted via JSON round-trip.
func told(m slack.Message) posted {
	var out posted
	if data, err := json.Marshal(m); err == nil {
		json.Unmarshal(data, &out)
	}
	return out
}

// opened decodes an assistant_thread_started payload.
type opened struct {
	User    string  `json:"user_id"`
	Channel string  `json:"channel_id"`
	Thread  string  `json:"thread_ts"`
	Context *viewed `json:"context"`
}

// viewed decodes the Slack channel context a user has open beside an assistant DM.
type viewed struct {
	Channel  string `json:"channel_id"`
	Entities []struct {
		Type  string          `json:"type"`
		Value json.RawMessage `json:"value"`
	} `json:"entities"`
}

// channel extracts the active channel ID from viewed, or returns empty if absent.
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

// envelope decodes a Slack Events API socket payload.
type envelope struct {
	TeamID string `json:"team_id"`
	Event  struct {
		posted
		Message  *posted `json:"message"`
		Previous *posted `json:"previous_message"`
		Deleted  string  `json:"deleted_ts"`
		Stamp    string  `json:"event_ts"`
		// Reaction event fields.
		Reaction string `json:"reaction"`
		ItemUser string `json:"item_user"`
		Item     struct {
			Type    string `json:"type"`
			Channel string `json:"channel"`
			TS      string `json:"ts"`
		} `json:"item"`
		// File share event fields.
		FileID    string `json:"file_id"`
		ChannelID string `json:"channel_id"`
		UserID    string `json:"user_id"`
		File      struct {
			ID string `json:"id"`
		} `json:"file"`
		// Assistant thread and context fields.
		Opened  *opened `json:"assistant_thread"`
		Context *viewed `json:"context"`
		Viewing *viewed `json:"app_context"`
		Tab     string  `json:"tab"`
	} `json:"event"`
}

// marked matches Slack inline angle-bracket mentions, channels, special tags, and links.
var marked = lazyRegexp(`<([@#!]?)([^>|]+)(?:\|([^>]*))?>`)

// event decodes and dispatches one Events API payload.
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

// message forwards user messages, edits, and deletions to the gateway while ignoring self-authored messages and system notices.
func (a *app) message(w workspace, e envelope) {
	m := e.Event.posted
	edited := false
	switch m.SubType {
	case "message_deleted":
		// Ignore deletion events for messages sent by this app (such as replaced draft messages).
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
		// Ignore message_changed events without an edit timestamp (such as unfurl updates).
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
	// A direct message from someone outside every installed workspace, such as a Slack Connect guest, is not answered.
	if (place.Kind == gateway.Direct || m.ChannelType == "im" || strings.HasPrefix(m.Channel, "D")) && a.foreign(m, w.team) {
		a.link.Log().Info().Str("user", a.link.Hashed(m.User)).Str("team", strs.Filled(m.UserTeam, m.Team)).Msg("Ignored a Slack direct message from " +
			"another organization")
		return
	}
	from := a.writer(w, m)
	// Mark messages inside threads originally started by this app as Joined.
	out := gateway.Message{ID: m.TS, Chat: place, From: from, Mentioned: place.Kind == gateway.Direct || m.Type == "app_mention",
		Time: stamp(m.TS), Edited: edited, Joined: place.Thread != "" && w.wrote(m.ParentUser, "")}
	// Resolve mentions from both message text and non-quoted Block Kit elements.
	out.Text = a.banged(a.written(w, m.Text, &out))
	out.Mentioned = out.Mentioned || mentions(m.Blocks, w.user)
	command := strings.HasPrefix(out.Text, "/")
	// Include extra block text and link previews unless the message is a slash-style command.
	if whole := said(m, w.user, a.own()); !command && whole != m.Text {
		out.Text = a.written(w, whole, nil)
	}
	if m.SubType == "me_message" && out.Text != "" {
		out.Text = "*" + strs.Filled(from.Name, from.ID) + " " + out.Text + "*"
	}
	out.Others = out.Others && !out.Mentioned
	for _, f := range withForwarded(m.Files, m.Attachments) {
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
	// A reply in a direct message thread carries the thread messages it missed while the app was offline. A command is left as typed so
	// command routing still sees it, and leaves the thread unread, so the next reply still carries what was missed.
	if place.Kind == gateway.Direct && !edited && !command {
		if earlier := a.caughtUp(w, place, m.TS); earlier != "" {
			out.Text = earlier + out.Text
		}
	}
	a.rooted(w, &out)
	// Prepend the channel currently viewed beside an assistant DM when available.
	if looking := a.beside(w, from.ID, e); place.Kind == gateway.Direct && looking != "" && looking != place.ID && !command {
		at := a.place(w, looking, "")
		out.Text = fmt.Sprintf("[User is viewing %s in Slack alongside this chat]\n\n%s", strs.Filled(at.Title, "#"+looking), out.Text)
	}
	a.asked(place, m.TS, from.ID)
	a.expect(w, out, m.Text, command)
	a.link.Receive(out)
}

// banged rewrites a leading !<command> to /<command> when known in the gateway command registry, avoiding Slack's native / prefix collision.
func (a *app) banged(text string) string {
	rest, ok := strings.CutPrefix(text, "!")
	fields := strings.Fields(rest)
	if !ok || len(fields) == 0 {
		return text
	}
	word, _, _ := strings.Cut(fields[0], "@")
	if menu := a.menu.Load(); menu == nil || !menu.known[strings.ToLower(word)] {
		return text
	}
	return "/" + rest
}

// firstNamed sets a DM thread's title from its opening message once per thread.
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
			a.link.Log().Debug().Str("chat", place.ID).Err(err).Msg("Failed to set Slack DM thread title")
		}
	}()
}

// asked records the latest speaker in place so native Slack streams can target the recipient.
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

// reacted handles reaction_added and reaction_removed events, forwarding reaction updates and dispatching configured trigger reactions.
func (a *app) reacted(w workspace, e envelope) {
	event := e.Event
	if event.Item.Type != "message" || event.User == "" || event.Item.TS == "" || event.Item.Channel == "" || event.Reaction == "" ||
		a.ours(event.User, "") {
		return
	}
	place := a.place(w, event.Item.Channel, "")
	// A reaction in a direct message from someone outside every installed workspace is not answered, like their messages.
	if (place.Kind == gateway.Direct || strings.HasPrefix(event.Item.Channel, "D")) && a.foreignUser(w, event.User) {
		a.link.Log().Info().Str("user", a.link.Hashed(event.User)).Msg("Ignored a Slack reaction in a direct message from another organization")
		return
	}
	ctx, cancel := context.WithTimeout(a.link.Context(), 15*time.Second)
	defer cancel()
	// Fetch the target message via inclusive replies query to resolve its thread_ts and content.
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
	// Dispatch configured trigger reactions as user prompts referencing the reacted message.
	out := gateway.Message{ID: strings.Join([]string{"reaction", event.Item.TS, event.User, event.Reaction, event.Type, event.Stamp}, ":"),
		Chat: place, From: from, Text: "reacted with " + emoji, Mentioned: true, Reply: &gateway.Quote{ID: event.Item.TS}}
	if removed {
		out.Text = "removed reaction " + emoji
	}
	if out.Chat.Thread == "" {
		out.Chat.Thread = event.Item.TS
	}
	if item != nil {
		out.Reply.From, out.Reply.Own = a.writer(w, *item), a.ours(item.User, item.BotID)
		out.Reply.Text = a.written(w, recounted(*item, w.user, a.own()), nil)
	}
	if target := strings.TrimSpace(a.link.Config.GetString(slackconfig.TriggerTarget)); target != "" {
		channel, thread, _ := strings.Cut(target, ":")
		out.Chat = a.place(w, strings.TrimSpace(channel), "")
		out.Chat.Thread = strings.TrimSpace(thread)
	}
	a.link.Receive(out)
}

// triggers reports whether reaction name should dispatch the target message under current trigger settings.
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

// filed handles file_shared events for transcoded user videos that arrive separately from a message event.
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
		a.link.Log().Debug().Str("file", id).Err(err).Msg("Slack did not return shared file details")
		return
	}
	user := strs.Filled(event.UserID, file.User)
	if !strings.HasPrefix(file.Mimetype, "video/") || user == "" || a.ours(user, "") {
		return
	}
	// A file shared in a direct message by someone outside every installed workspace is not answered, like their messages.
	if strings.HasPrefix(channel, "D") && a.foreignUser(w, user) {
		a.link.Log().Info().Str("user", a.link.Hashed(user)).Msg("Ignored a Slack file shared in a direct message from another organization")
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
	// Reuses the parent message timestamp so deduplication treats whichever arrives first as canonical.
	out := gateway.Message{ID: ts, Chat: place, From: a.person(w, user), Files: []gateway.File{video}, Mentioned: place.Kind == gateway.Direct,
		Time: stamp(ts)}
	a.rooted(w, &out)
	a.asked(place, ts, user)
	a.link.Receive(out)
}

// shareOf finds the message timestamp and thread timestamp for a shared file in channel, falling back to the first share.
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

// started records viewed channel context and sets suggested prompts when a user opens an assistant thread.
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

// looked updates the user's viewed channel context and initializes the DM session when the app Messages tab opens.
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

// readied notifies the gateway of an empty DM or assistant thread opened by a user.
func (a *app) readied(w workspace, channel, thread, person string) {
	if person == "" || a.ours(person, "") {
		return
	}
	place := a.place(w, channel, "im")
	place.Thread = thread
	a.asked(place, "", person)
	a.link.Opened(place, a.person(w, person))
}

// look caches the Slack channel currently viewed by person, or clears it when empty.
func (a *app) look(w workspace, person, channel string) {
	if person == "" {
		return
	}
	a.mu.Lock()
	a.viewing.put(w.team+"\x00"+person, channel, threadKept)
	a.mu.Unlock()
}

// beside returns the Slack channel viewed alongside a DM from the current event or cached state.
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

// suggest sets configured suggested prompts (up to mostPrompts) on an assistant thread or DM.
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
		if params.AddPrompt(title, message); len(params.Prompts) == mostPrompts {
			break
		}
	}
	if len(params.Prompts) == 0 {
		return
	}
	ctx, cancel := context.WithTimeout(a.link.Context(), 15*time.Second)
	defer cancel()
	if err := w.api.SetAssistantThreadsSuggestedPromptsContext(ctx, params); err != nil {
		a.link.Log().Debug().Str("chat", channel).Err(err).Msg("Slack rejected suggested prompts")
	}
}

// writer resolves the sender identity of a Slack message, marking bot/API senders unless exempted by APIPeople.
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

// written expands Slack user, channel, group, date, and link markup into plain text and records mention flags on out when non-nil.
func (a *app) written(w workspace, text string, out *gateway.Message) string {
	opened := strings.TrimSpace(text)
	first := true
	marks := marked()
	done := strings.TrimSpace(marks.ReplaceAllStringFunc(text, func(mark string) string {
		parts := marks.FindStringSubmatch(mark)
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
	return unescape().Replace(done)
}

// unescape returns the replacer that decodes Slack HTML entity escapes.
var unescape = sync.OnceValue(func() *strings.Replacer { return strings.NewReplacer("&lt;", "<", "&gt;", ">", "&amp;", "&") })

// stamp parses a Slack ts string into a time.Time.
func stamp(ts string) time.Time {
	seconds, err := strconv.ParseFloat(ts, 64)
	if err != nil {
		return time.Time{}
	}
	return time.Unix(0, int64(seconds*float64(time.Second)))
}

// file converts a Slack attached payload to gateway.File, fetching shared-channel file metadata on demand.
func (a *app) file(w workspace, f attached) (gateway.File, bool) {
	if f.URL == "" && f.Private == "" && f.Access == "check_file_info" && f.ID != "" {
		f.URL = a.shared(w, f.ID)
	}
	return fileOf(f)
}

// fileOf constructs a gateway.File from attached metadata, mapping Slack audio clips to Voice.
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

// shared retrieves the download URL for a shared-channel file via files.info.
func (a *app) shared(w workspace, id string) string {
	ctx, cancel := context.WithTimeout(a.link.Context(), 15*time.Second)
	defer cancel()
	file, _, _, err := w.api.GetFileInfoContext(ctx, id, 0, 0)
	if err != nil || file == nil {
		a.link.Log().Debug().Str("file", id).Err(err).Msg("Slack did not return shared file URL")
		return ""
	}
	return strs.Filled(file.URLPrivateDownload, file.URLPrivate)
}

// rooted attaches up to rootImages images from the thread root message on the first mention in that thread since connect.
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
	root := told(found[0])
	for _, f := range withForwarded(root.Files, root.Attachments) {
		if image, ok := a.file(w, f); ok && image.Kind == gateway.Image && len(images) < rootImages {
			images = append(images, image)
		}
	}
	out.Files = append(images, out.Files...)
}

// place resolves channel metadata into a gateway.Chat using w and optional kind hints.
func (a *app) place(w workspace, channel, kind string) gateway.Chat {
	place, _ := a.placed(w, channel, kind)
	return place
}

// placed resolves channel metadata via conversations.info and returns whether Slack confirmed it.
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
		// Fall back to channel ID prefix conventions without caching when info lookup fails.
		if place.Kind == "" {
			place.Kind = prefixKind(channel)
		}
		return place, false
	}
	switch {
	case info.IsIM:
		// Name DM chats after the remote participant to match Chats output.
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

// person looks up and caches Slack user metadata in workspace w.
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
		a.mu.Lock()
		a.teams.put(key, info.TeamID, homesKept)
		a.mu.Unlock()
		person.Name = strs.Filled(info.Profile.DisplayName, info.RealName, info.Name)
		// Mark workflow bots and app-backed user accounts as bots.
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

// feedback returns the emoji reaction for a Slack feedback button value, and whether the value is a known feedback button.
func feedback(value string) (string, bool) {
	switch value {
	case "positive":
		return "👍", true
	case "negative":
		return "👎", true
	}
	return "", false
}

// pressed handles interactive block, attachment, and shortcut callbacks, storing response URLs for acknowledgements and ephemeral edits.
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
		if action.ActionID == codeOpen {
			a.codeOpened(w, press, action.Value)
			return
		}
		if action.Type == "feedback_buttons" {
			if emoji, ok := feedback(action.Value); ok && message != "" && place.ID != "" {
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

// pressedIn extracts the channel and thread for an interaction callback.
func (a *app) pressedIn(w workspace, press slack.InteractionCallback, message string) gateway.Chat {
	place := a.place(w, strs.Filled(press.Container.ChannelID, press.Channel.ID), "")
	if thread := strs.Filled(press.Container.ThreadTs, press.Message.ThreadTimestamp); thread != "" && thread != message {
		place.Thread = thread
	}
	return place
}

// linked reports whether the first action in a Block Kit interaction payload is a link button.
func linked(payload json.RawMessage) bool {
	var press struct {
		Actions []struct {
			URL string `json:"url"`
		} `json:"actions"`
	}
	return json.Unmarshal(payload, &press) == nil && len(press.Actions) > 0 && press.Actions[0].URL != ""
}

// picked extracts the callback payload string from a Slack block action, returning empty for link buttons.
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

// Acknowledge posts an ephemeral follow-up message to a button press response_url.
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

// private tracks slash command response_url delivery state and origin metadata.
type private struct {
	address string
	used    int
	user    string
	team    string
	channel string
	thread  string
}

// commandOf reports whether id belongs to an active slash command trigger rather than a posted channel message.
func (a *app) commandOf(id string) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	_, ok := a.privates[id]
	return ok
}

// commandMenu is the gateway's command menu as Slack reaches it. It is built whole and never changed, so it is shared without a lock.
type commandMenu struct {
	// known holds every lowercase command name and alias on the menu, to tell a subcommand of /icebath or a !command from a prompt.
	known map[string]bool
	// steers holds the lowercase names and aliases of the commands that control running work, which skip the slash command lanes.
	steers map[string]bool
	// offer is what the app manifest the plugin serves offers for this menu (manifest.go).
	offer offer
}

// Menu records the gateway's command menu: its names and aliases, and what the app manifest offers for it with the commands the
// profile keeps under /icebath, the same inputs ManifestFor reads. A change of that setting reconnects Slack, so the connection holds
// it from here on.
func (a *app) Menu(_ context.Context, commands []gateway.Command) error {
	known, steers := map[string]bool{}, map[string]bool{}
	for _, command := range commands {
		for _, word := range append([]string{command.Name}, command.Aliases...) {
			known[strings.ToLower(word)] = true
			if command.Steers {
				steers[strings.ToLower(word)] = true
			}
		}
	}
	a.menu.Store(&commandMenu{known: known, steers: steers, offer: slashes(commands, a.link.Config.GetStringSlice(slackconfig.ViaIcebath))})
	return nil
}

// Spelled returns how a person types command in Slack (gateway.Spelling): /<name> when it is one of the native slash commands of the
// app manifest the plugin serves, else /icebath <name>, so a notice never names a slash command Slack refuses. Before the gateway
// hands over its menu, every command is spelled through /icebath, which reaches them all.
func (a *app) Spelled(command string) string {
	if menu := a.menu.Load(); menu != nil {
		return menu.offer.spelled(command)
	}
	return (*offer)(nil).spelled(command)
}

// prefixKind guesses a conversation's kind from Slack's ID prefix conventions: D for a direct message, G for a group, C for a channel.
func prefixKind(channel string) string {
	switch channel[:min(len(channel), 1)] {
	case "D":
		return gateway.Direct
	case "G":
		return gateway.Group
	}
	return gateway.Channel
}

// ranNote is the immediate private acknowledgement of a slash command.
type ranNote struct {
	Kind string `json:"response_type"`
	Text string `json:"text"`
}

// running builds the immediate private acknowledgement for a Slack slash command, or nil for a bare acknowledgement. Slack wants the
// acknowledgement within 3 seconds, so the access rules are checked on what is known without asking Slack: the cached conversation
// and person, else the IDs and the handle the command carries. A command they turn away gets no "Running" promise that the full check
// before dispatch would then break.
func (a *app) running(payload json.RawMessage) *ranNote {
	var typed slack.SlashCommand
	if json.Unmarshal(payload, &typed) != nil || typed.Command == "" || typed.ChannelID == "" || typed.UserID == "" {
		return nil
	}
	w := a.in(typed.TeamID)
	place := gateway.Chat{ID: typed.ChannelID, Scope: w.team, Kind: prefixKind(typed.ChannelID)}
	person := gateway.Person{ID: typed.UserID}
	if typed.UserName != "" {
		person.Aliases = []string{"@" + typed.UserName}
	}
	a.mu.Lock()
	if found, ok := a.channels[w.team+"\x00"+typed.ChannelID]; ok {
		place = found.value
	}
	if found, ok := a.people[w.team+"\x00"+typed.UserID]; ok {
		person = found.value
	}
	a.mu.Unlock()
	if !a.link.Lets(place, person) {
		return nil
	}
	shown := strings.ReplaceAll(strs.Line(typed.Command+" "+typed.Text), "`", "'")
	return &ranNote{Kind: "ephemeral", Text: "Running `" + shown + "`..."}
}

// anchor returns the thread a slash command was used in. The payload names it at the top, under message or under container depending
// on where the command was typed, and a thread anchor is preferred over a message anchor wherever each sits.
func anchor(payload json.RawMessage) string {
	type stamps struct {
		Thread  string `json:"thread_ts"`
		Message string `json:"message_ts"`
	}
	var where struct {
		stamps
		Nested    stamps `json:"message"`
		Container stamps `json:"container"`
	}
	json.Unmarshal(payload, &where)
	return strs.Filled(where.Thread, where.Nested.Thread, where.Container.Thread, where.Message, where.Nested.Message, where.Container.Message)
}

// lane returns the lane key that orders a slash command among the other commands of its session: its workspace, channel and thread.
// A command that steers running work, such as stopping it, takes no lane, so a slow lookup for an earlier command never holds it back.
func (a *app) lane(payload json.RawMessage) string {
	var typed slack.SlashCommand
	if json.Unmarshal(payload, &typed) != nil || typed.ChannelID == "" || typed.UserID == "" {
		return ""
	}
	w := a.in(typed.TeamID)
	word, _, _ := strings.Cut(strings.TrimPrefix(a.commanded(typed.Command, typed.Text, w.name), "/"), " ")
	if menu := a.menu.Load(); menu != nil && menu.steers[strings.ToLower(word)] {
		return ""
	}
	return w.team + "\x00" + typed.ChannelID + "\x00" + anchor(payload)
}

// slashed dispatches a Slack slash command to the gateway and retains response_url metadata for private replies. held is the command's
// place in its session's lane: it hands over only after the command ahead of it, and lets the command behind it go once it is done.
func (a *app) slashed(payload json.RawMessage, held turn) {
	defer a.turns.release(a.link.Context(), held)
	var typed slack.SlashCommand
	if json.Unmarshal(payload, &typed) != nil || typed.ChannelID == "" || typed.UserID == "" {
		return
	}
	w := a.in(typed.TeamID)
	place := a.place(w, typed.ChannelID, "")
	place.Thread = anchor(payload)
	// A command in a direct message from someone outside every installed workspace is not answered, like their messages.
	if (place.Kind == gateway.Direct || strings.HasPrefix(typed.ChannelID, "D")) && a.foreignUser(w, typed.UserID) {
		a.link.Log().Info().Str("user", a.link.Hashed(typed.UserID)).
			Msg("Ignored a Slack slash command in a direct message from another organization")
		return
	}
	from := a.person(w, typed.UserID)
	// A command from someone the access rules turn away runs nothing in a channel. In a direct message the host still sees it, so a
	// stranger gets a pairing code or the configured refusal privately.
	if !a.link.Lets(place, from) && place.Kind != gateway.Direct {
		a.link.Log().Info().Str("user", a.link.Hashed(typed.UserID)).Str("channel", a.link.Hashed(typed.ChannelID)).Str("command", typed.Command).
			Msg("Ignored a Slack slash command from someone the access rules do not allow here")
		return
	}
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
	held.wait(a.link.Context())
	a.link.Receive(gateway.Message{ID: id, Chat: place, From: from, Text: a.commanded(typed.Command, typed.Text, w.name),
		Mentioned: true, Private: true})
}

// commanded normalizes an incoming slash command and its arguments for gateway routing. A native slash command runs the command name
// or alias the manifest made it for, which Slack's naming rules may have changed, with its arguments exactly as typed, spacing
// included; /icebath and /<bot name> run their first word.
func (a *app) commanded(command, text, name string) string {
	menu := a.menu.Load()
	if word := strings.ToLower(strings.TrimPrefix(command, "/")); word != parent && word != strings.ToLower(name) {
		if menu != nil {
			if runs, ok := menu.offer.runs[word]; ok {
				command = "/" + runs
			}
		}
		if strings.TrimSpace(text) == "" {
			return strings.TrimSpace(command)
		}
		return strings.TrimSpace(command) + " " + text
	}
	text = strings.TrimSpace(text)
	if text == "" {
		return "/help"
	}
	first, rest, _ := strings.Cut(text, " ")
	first = strings.TrimPrefix(first, "/")
	// Before the host supplies Menu commands, treat the first word as a subcommand.
	if menu == nil || menu.known[strings.ToLower(first)] {
		return strings.TrimSpace("/" + first + " " + strings.TrimSpace(rest))
	}
	return text
}
