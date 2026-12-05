package gateway

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/slack-go/slack"

	"github.com/nickheyer/icebath/v2/internal/gateway"
	"github.com/nickheyer/icebath/v2/internal/gateway/wire"
	slackconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/platforms/slack/config"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Slack's documented limits: 200 characters in an agent session title (agents.sessions.rename), 100 options in a static select menu, and
// 75 characters in the text of a button or an option.
const (
	titleLimit  = 200
	mostOptions = 100
	optionLimit = 75
)

// How many times the bytes of a file are sent to Slack before it is given up, and how much longer each try waits than the one before
const (
	uploadTries = 3
	uploadWait  = 1500 * time.Millisecond
)

// Refusals of Slack no later try mends: a chat or a message that is gone or out of reach, what Slack takes from no app, and tokens or
// scopes it refuses
var final = map[string]bool{"channel_not_found": true, "not_in_channel": true, "is_archived": true, "user_not_found": true,
	"cannot_dm_bot": true, "restricted_action": true, "message_not_found": true, "thread_not_found": true, "account_inactive": true,
	"invalid_blocks": true, "msg_too_long": true, "no_text": true, "missing_scope": true, "invalid_auth": true, "token_revoked": true,
	"not_authed": true, "restricted_action_read_only_channel": true, "restricted_action_thread_only_channel": true,
	"restricted_action_non_threadable_channel": true, "invalid_name": true, "cant_update_message": true, "cant_delete_message": true,
	"edit_window_closed": true, "is_inactive": true, "file_not_found": true, "file_deleted": true}

// Wraps a refusal no later try mends so the host gives the message up
func settled(err error) error {
	if refused, ok := errors.AsType[slack.SlackErrorResponse](err); ok && final[refused.Err] {
		return gateway.Refuse(fmt.Errorf("Slack refused it: %s", refused.Err))
	}
	return err
}

// Makes text safe among Slack's marks
var escaped = strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;")

// The text with each person it calls by name called the way Slack calls a person, which tells them, the longest name first where names
// share their start
func called(text string, mentions []gateway.Mention) string {
	sorted := slices.Clone(mentions)
	slices.SortStableFunc(sorted, func(x, y gateway.Mention) int { return len(y.Text) - len(x.Text) })
	var pairs []string
	for _, mention := range sorted {
		if id := mention.Person.ID; mention.Text != "" && (strings.HasPrefix(id, "U") || strings.HasPrefix(id, "W")) {
			pairs = append(pairs, mention.Text, "<@"+id+">")
		}
	}
	if len(pairs) == 0 {
		return text
	}
	return strings.NewReplacer(pairs...).Replace(text)
}

// What every message the app posts carries: the thread it goes in, and previews of its links as the profile has them. One posted in a
// thread shows in the channel too where the profile asks that and the message says it may
func (a *app) posting(place gateway.Chat, broadcast bool) []slack.MsgOption {
	cfg := a.link.Config
	options := []slack.MsgOption{slack.MsgOptionDisableLinkUnfurl()}
	if cfg.GetBool(slackconfig.LinkPreviews) {
		options[0] = slack.MsgOptionEnableLinkUnfurl()
	}
	if !cfg.GetBool(slackconfig.MediaPreviews) {
		options = append(options, slack.MsgOptionDisableMediaUnfurl())
	}
	if place.Thread != "" {
		options = append(options, slack.MsgOptionTS(place.Thread))
		if broadcast && cfg.GetBool(slackconfig.Broadcast) {
			options = append(options, slack.MsgOptionBroadcast())
		}
	}
	return options
}

// Send posts the message into the chat, in the chat's thread if it has a thread: the text with its choices as blocks in the same
// message, then its files uploaded as one message. A private message, such as a slash command answer, goes only to its user when Slack
// allows it. A posted reply replaces the message that showed the reply being written.
func (a *app) Send(ctx context.Context, place gateway.Chat, out gateway.Outgoing) (gateway.Sent, error) {
	out.Text = called(out.Text, out.Mentions)
	if out.Private {
		if sent, done, err := a.privately(ctx, place, out); done {
			return sent, err
		}
		if sent, done, err := a.alone(ctx, place, out); done {
			return sent, err
		}
	}
	// A message of the reply that is no part of what grows replaces what showed the reply being written. A line of its tool
	// progress and a notice beside it leave that as it is
	if (out.Role == gateway.Answer || out.Role == gateway.Interim) && !out.Growing {
		a.drop(ctx, place)
	}
	var sent gateway.Sent
	err := a.through(place, func(w workspace) error {
		sent = gateway.Sent{}
		if text := shownWith(out); text != "" {
			// What shows in the channel too is the reply and what is told beside it, not the lines of its tool progress
			broadcast := len(out.Buttons) == 0 && len(out.List) == 0 && out.Role != gateway.Progress
			options := append(a.posting(place, broadcast), slack.MsgOptionText(text, false))
			if set := blocks(text, out.Buttons, out.List); set != nil {
				options = append(options, slack.MsgOptionBlocks(set...))
			}
			_, ts, err := w.api.PostMessageContext(ctx, place.ID, options...)
			if err != nil {
				return err
			}
			sent.IDs = append(sent.IDs, ts)
		}
		if len(out.Files) > 0 {
			return a.upload(ctx, w, place, out.Files)
		}
		return nil
	})
	return sent, settled(err)
}

// The text a message shows: its own, or a line that asks for an answer where it carries choices alone
func shownWith(out gateway.Outgoing) string {
	if out.Text == "" && (len(out.Buttons) > 0 || len(out.List) > 0) {
		return "Pick an answer."
	}
	return out.Text
}

// Posts an answer to a slash command to the one who typed it alone: at the address Slack gave with the command while Slack takes answers
// there, the first in the place of the word that the command runs, then as a message only they see. Its files go in the chat, as Slack
// shows no file to one person alone. Done is false where the command is not known any more, so the answer goes another way
func (a *app) privately(ctx context.Context, place gateway.Chat, out gateway.Outgoing) (gateway.Sent, bool, error) {
	a.mu.Lock()
	command := a.privates[out.Reply]
	var address string
	first := false
	if command != nil && command.address != "" && command.used < answersTaken {
		address, first = command.address, command.used == 0
		command.used++
	}
	var copied private
	if command != nil {
		copied = *command
	}
	a.mu.Unlock()
	if command == nil {
		return gateway.Sent{}, false, nil
	}
	if text := shownWith(out); text != "" {
		set := blocks(text, out.Buttons, out.List)
		taken := false
		if address != "" {
			body := map[string]any{"response_type": "ephemeral", "replace_original": first, "text": text}
			if set != nil {
				body["blocks"] = set
			}
			err := wire.JSON(ctx, a.link.Client(30*time.Second), http.MethodPost, address, nil, body, nil)
			if taken = err == nil; !taken {
				a.link.Log().Debug().Err(err).
					Msg("Slack refused an answer at a slash command's response address, so it is sent as a message to the user")
			}
		}
		if !taken {
			if err := a.ephemeral(ctx, a.in(copied.team), gateway.Chat{ID: copied.channel, Thread: copied.thread}, copied.user, text,
				set); err != nil {
				return gateway.Sent{}, true, settled(err)
			}
		}
	}
	return a.rest(ctx, place, out)
}

// Shows a notice the host has for one person alone to that person, as a message of the chat only they see, its files in the chat, as
// Slack shows no file to one person alone. Done is false for a notice that names nobody, and where Slack would not show it so, such as
// to a user who is in the chat no more, so it goes in the chat
func (a *app) alone(ctx context.Context, place gateway.Chat, out gateway.Outgoing) (gateway.Sent, bool, error) {
	if out.To.ID == "" {
		return gateway.Sent{}, false, nil
	}
	if text := shownWith(out); text != "" {
		if err := a.ephemeral(ctx, a.at(place), place, out.To.ID, text, blocks(text, out.Buttons, out.List)); err != nil {
			a.link.Log().Debug().Str("chat", place.ID).Err(err).Msg("Slack could not show a notice to a single user, so it is posted in the chat")
			return gateway.Sent{}, false, nil
		}
	}
	return a.rest(ctx, place, out)
}

// Posts a message only the user sees in the chat's thread, with its choices as blocks
func (a *app) ephemeral(ctx context.Context, w workspace, place gateway.Chat, person, text string, set []slack.Block) error {
	options := []slack.MsgOption{slack.MsgOptionText(text, false)}
	if place.Thread != "" {
		options = append(options, slack.MsgOptionTS(place.Thread))
	}
	if set != nil {
		options = append(options, slack.MsgOptionBlocks(set...))
	}
	_, err := w.api.PostEphemeralContext(ctx, place.ID, person, options...)
	return err
}

// Posts the files of a message shown to one person alone in the chat, as Slack shows no file to one person alone: done either way
func (a *app) rest(ctx context.Context, place gateway.Chat, out gateway.Outgoing) (gateway.Sent, bool, error) {
	if len(out.Files) == 0 {
		return gateway.Sent{}, true, nil
	}
	sent, err := a.Send(ctx, place, gateway.Outgoing{Files: out.Files, Role: out.Role})
	return sent, true, err
}

// upload uploads the files into the chat, in the chat's thread if it has a thread, all in one message, staging each file in turn. Slack
// does not return a message id for the files, so the upload does not report any id.
func (a *app) upload(ctx context.Context, w workspace, place gateway.Chat, files []gateway.File) error {
	var uploaded []slack.FileSummary
	for _, file := range files {
		id, name, err := a.staged(ctx, w, file)
		if err != nil {
			return err
		}
		uploaded = append(uploaded, slack.FileSummary{ID: id, Title: name})
	}
	_, err := w.api.CompleteUploadExternalContext(ctx, slack.CompleteUploadExternalParameters{Files: uploaded, Channel: place.ID,
		ThreadTimestamp: place.Thread})
	return err
}

// Sends the bytes of a file to Slack, which holds them for a message: the id Slack gives the file, and its name. A send that broke on
// the way, rather than one Slack refused, is made again from the start of the file a few times, a little later each time
func (a *app) staged(ctx context.Context, w workspace, file gateway.File) (string, string, error) {
	name := strs.Filled(file.Name, filepath.Base(file.Path), "file")
	for try := 1; ; try++ {
		id, err := a.stage(ctx, w, file, name)
		_, refused := errors.AsType[slack.SlackErrorResponse](err)
		_, final := errors.AsType[*gateway.Refusal](err)
		if err == nil || refused || final || ctx.Err() != nil || try == uploadTries {
			return id, name, err
		}
		a.link.Log().Debug().Str("file", name).Err(err).Msg("A file could not be sent to Slack, so it is sent again")
		if !wire.Sleep(ctx, time.Duration(try)*uploadWait) {
			return "", name, ctx.Err()
		}
	}
}

// Sends the bytes of a file to Slack once, read as they go: the id Slack gives the file
func (a *app) stage(ctx context.Context, w workspace, file gateway.File, name string) (string, error) {
	body, size, err := a.link.Open(ctx, file)
	if err != nil {
		return "", err
	}
	defer body.Close()
	var reader io.Reader = body
	// A file whose size is not told is read whole first, as Slack asks for the size before the bytes
	if size <= 0 {
		data, err := io.ReadAll(body)
		if err != nil {
			return "", err
		}
		reader, size = bytes.NewReader(data), int64(len(data))
	}
	if size == 0 {
		return "", gateway.Refuse(fmt.Errorf("%s is empty, and Slack does not accept empty files.", name))
	}
	target, err := w.api.GetUploadURLExternalContext(ctx, slack.GetUploadURLExternalParameters{FileName: name, FileSize: int(size)})
	if err != nil {
		return "", err
	}
	if err := w.api.UploadToURL(ctx, slack.UploadToURLParameters{UploadURL: target.UploadURL, Reader: reader, Filename: name}); err != nil {
		return "", err
	}
	return target.FileID, nil
}

// How Slack colours a button of each look the host gives buttons
var styles = map[string]slack.Style{gateway.ButtonGo: slack.StylePrimary, gateway.ButtonMain: slack.StylePrimary,
	gateway.ButtonStop: slack.StyleDanger}

// blocks lays out a message with choices: its text in sections, then the rows of buttons in the host's styles, then menus with the
// choices to pick from. It returns nil when the message has no choices. The choices stay in the message with the text, which is the
// message changed after they are answered. When the sections and the rows are over Slack's 50 block limit, the buttons and menus are
// packed into as few rows as Slack's 25 element actions blocks allow, so the text is never cut. A button or option label over Slack's 75
// character limit is cut at the limit, because a label can't be split.
func blocks(text string, rows [][]gateway.Button, list []gateway.Button) []slack.Block {
	if len(rows) == 0 && len(list) == 0 {
		return nil
	}
	var buttons [][]slack.BlockElement
	for i, row := range rows {
		var keys []slack.BlockElement
		for j, button := range row {
			key := slack.NewButtonBlockElement(fmt.Sprintf("b%d_%d", i, j), button.Data,
				slack.NewTextBlockObject(slack.PlainTextType, strs.Fit(button.Label, optionLimit, "..."), true, false))
			key.URL, key.Style = button.URL, styles[button.Style]
			keys = append(keys, key)
		}
		for start := 0; start < len(keys); start += mostButtons {
			buttons = append(buttons, keys[start:min(start+mostButtons, len(keys))])
		}
	}
	var menus []slack.BlockElement
	for start := 0; start < len(list); start += mostOptions {
		var options []*slack.OptionBlockObject
		for _, choice := range list[start:min(start+mostOptions, len(list))] {
			options = append(options, slack.NewOptionBlockObject(choice.Data,
				slack.NewTextBlockObject(slack.PlainTextType, strs.Fit(choice.Label, optionLimit, "..."), true, false), nil))
		}
		// A menu holds no text before a pick, so its answers show only as it opens
		menus = append(menus, slack.NewOptionsSelectBlockElement(slack.OptTypeStatic, nil, fmt.Sprintf("menu%d", start/mostOptions),
			options...))
	}
	// One block of actions holds as many menus as it holds buttons
	for start := 0; start < len(menus); start += mostButtons {
		buttons = append(buttons, menus[start:min(start+mostButtons, len(menus))])
	}
	parts := pieces(strs.Filled(text, "Pick an answer."), blockLimit)
	if len(parts)+len(buttons) > mostBlocks {
		var all []slack.BlockElement
		for _, row := range buttons {
			all = append(all, row...)
		}
		buttons = nil
		for start := 0; start < len(all); start += mostButtons {
			buttons = append(buttons, all[start:min(start+mostButtons, len(all))])
		}
	}
	var choices []slack.Block
	for i, row := range buttons {
		choices = append(choices, slack.NewActionBlock(fmt.Sprintf("row%d", i), row...))
	}
	out := make([]slack.Block, 0, len(parts)+len(choices))
	for _, part := range parts {
		out = append(out, slack.NewSectionBlock(slack.NewTextBlockObject(slack.MarkdownType, part, false, false), nil, nil))
	}
	return append(out, choices...)
}

// Changes the text and the choices of a message the app posted. A message that had choices keeps them until it is given blocks without
// any, so a text without choices goes with none. A message only one person sees is changed at the address its press came with
func (a *app) Edit(ctx context.Context, place gateway.Chat, id string, out gateway.Outgoing) error {
	out.Text = called(out.Text, out.Mentions)
	set := blocks(out.Text, out.Buttons, out.List)
	if address := a.ephemeralAt(id); address != "" {
		if set == nil {
			set = []slack.Block{}
		}
		return a.answerAt(ctx, address, map[string]any{"response_type": "ephemeral", "replace_original": true, "text": shownWith(out),
			"blocks": set})
	}
	_, _, _, err := a.at(place).api.UpdateMessageContext(ctx, place.ID, id, slack.MsgOptionText(out.Text, false), slack.MsgOptionBlocks(set...))
	return settled(err)
}

// Takes a message of the app back, one only one person sees at the address its press came with
func (a *app) Delete(ctx context.Context, place gateway.Chat, id string) error {
	if address := a.ephemeralAt(id); address != "" {
		return a.answerAt(ctx, address, map[string]any{"delete_original": true})
	}
	_, _, err := a.at(place).api.DeleteMessageContext(ctx, place.ID, id)
	return settled(err)
}

// The address a message only one person sees is changed at, which its last press came with, empty for any other message
func (a *app) ephemeralAt(id string) string {
	a.mu.Lock()
	defer a.mu.Unlock()
	address, _ := a.ephemerals.get(id)
	return address
}

// Posts to an address Slack gave with a press, which changes or takes back the message the press was made on. One Slack takes no more
// posts at is a refusal no later try mends
func (a *app) answerAt(ctx context.Context, address string, body map[string]any) error {
	err := wire.JSON(ctx, a.link.Client(30*time.Second), http.MethodPost, address, nil, body, nil)
	if failed, ok := errors.AsType[*wire.Error](err); ok && failed.Status/100 == 4 {
		return gateway.Refuse(fmt.Errorf("Slack no longer accepts edits to an ephemeral message: %w", err))
	}
	return err
}

// How long the app says only that it thinks before it says it still works, and for how long
const thinking = 30 * time.Second

// What the app does on a reply under a thread: since when, and what the host has it say it does, such as the tool it uses, empty for
// nothing
type labour struct {
	began time.Time
	doing string
}

// Shows under the thread that the app works on a reply, which Slack shows for an app that is an agent of Slack's: what the host has it
// say it does, otherwise that it thinks, and past half a minute that it still works and for how long. The status stays until a message is
// posted or it is cleared. An app Slack shows no status for is asked for none again
func (a *app) Typing(ctx context.Context, place gateway.Chat) error {
	if place.Thread == "" || a.statusless.Load() {
		return nil
	}
	return a.status(ctx, place, a.labouring(place, nil))
}

// Shows under the thread what the app does, as the host has it said, such as "is using Read file: main.go...", in the place of that it
// thinks. Empty text, once the tool call ended, has the line say again that the app thinks or still works
func (a *app) ShowStatus(ctx context.Context, place gateway.Chat, text string) error {
	if place.Thread == "" || a.statusless.Load() {
		return nil
	}
	return a.status(ctx, place, a.labouring(place, &text))
}

// What the line under the thread says the app does, what the host has it say set first where given: that, otherwise what the profile has it
// say while the agent thinks, otherwise that it thinks, and past half a minute that it still works and for how long
func (a *app) labouring(place gateway.Chat, doing *string) string {
	key, now := spot(place), time.Now()
	a.mu.Lock()
	if a.working == nil {
		a.working = map[string]labour{}
	}
	// What the app worked on long ago and was never told the end of is let go of
	for other, kept := range a.working {
		if now.Sub(kept.began) > time.Hour {
			delete(a.working, other)
		}
	}
	work, ok := a.working[key]
	if !ok {
		work.began = now
	}
	if doing != nil {
		work.doing = strings.TrimSpace(*doing)
	}
	a.working[key] = work
	a.mu.Unlock()
	thinks := a.link.ThinkingWords()
	switch spent := now.Sub(work.began); {
	case work.doing != "":
		return work.doing
	case thinks != "":
		return thinks
	case spent >= thinking:
		return "is still working... (" + strs.About(spent) + ")"
	}
	return "is thinking..."
}

// Clears what the app showed under the thread, its work on a reply having ended
func (a *app) Finished(ctx context.Context, place gateway.Chat) {
	a.mu.Lock()
	delete(a.working, spot(place))
	a.mu.Unlock()
	if err := a.status(ctx, place, ""); err != nil {
		a.link.Log().Debug().Err(err).Msg("A Slack thread's status could not be cleared")
	}
}

// Sets the status shown under a thread of a chat, none when empty
func (a *app) status(ctx context.Context, place gateway.Chat, status string) error {
	if place.Thread == "" || a.statusless.Load() {
		return nil
	}
	err := a.at(place).api.SetAssistantThreadsStatusContext(ctx, slack.AssistantThreadsSetStatusParameters{ChannelID: place.ID,
		ThreadTS: place.Thread, Status: status})
	if refused, ok := errors.AsType[slack.SlackErrorResponse](err); ok {
		switch refused.Err {
		case "not_allowed_token_type", "missing_scope", "feature_not_enabled":
			a.statusless.Store(true)
			return nil
		case "invalid_thread", "thread_not_found":
			return nil
		}
	}
	return err
}

// What an emoji is written as when it is written by its name, with or without the colons around it and with a tone of skin after it
var emojiWritten = regexp.MustCompile(`^:?([a-z0-9_+'-]+)(?:::(skin-tone-[2-6]))?:?$`)

// The name Slack knows an emoji by: the one of the emoji as Slack and GitHub name them, or the name itself when the emoji is written as
// one, with the tone of skin after it where it has one
func named(emoji string) (string, bool) {
	if name, ok := nameOf(emoji); ok {
		return name, true
	}
	written := emojiWritten.FindStringSubmatch(strings.ToLower(strings.TrimSpace(emoji)))
	if written == nil {
		return "", false
	}
	if written[2] != "" {
		return written[1] + "::" + written[2], true
	}
	return written[1], true
}

// Why a message can't be marked with an emoji Slack has no name for here
func unnamed(emoji string) error {
	return gateway.Refuse(fmt.Errorf("Slack marks messages with emoji it knows by name, and no name is known here for %s. Write its name, such as "+
		"thumbsup.", emoji))
}

// Marks a message with the emoji, which Slack knows by a name. A mark the message carries already is no failure, and a slash command,
// which is no message of its chat, carries no marks
func (a *app) React(ctx context.Context, place gateway.Chat, id, emoji string) error {
	name, ok := named(emoji)
	if !ok {
		return unnamed(emoji)
	}
	if a.commandOf(id) {
		return nil
	}
	err := a.at(place).api.AddReactionContext(ctx, name, slack.NewRefToMessage(place.ID, id))
	if err != nil && strings.Contains(err.Error(), "already_reacted") {
		return nil
	}
	return settled(err)
}

func (a *app) Unreact(ctx context.Context, place gateway.Chat, id, emoji string) error {
	name, ok := named(emoji)
	if !ok {
		return unnamed(emoji)
	}
	if a.commandOf(id) {
		return nil
	}
	err := a.at(place).api.RemoveReactionContext(ctx, name, slack.NewRefToMessage(place.ID, id))
	if err != nil && strings.Contains(err.Error(), "no_reaction") {
		return nil
	}
	return settled(err)
}

// Pins a message in its channel, a pin it carries already being no failure. A slash command, which is no message of its chat, is never
// pinned
func (a *app) Pin(ctx context.Context, place gateway.Chat, id string) error {
	if a.commandOf(id) {
		return gateway.Refuse(errors.New("A Slack slash command is not a channel message, so it can't be pinned."))
	}
	err := a.at(place).api.AddPinContext(ctx, place.ID, slack.NewRefToMessage(place.ID, id))
	if err != nil && strings.Contains(err.Error(), "already_pinned") {
		return nil
	}
	return settled(err)
}

func (a *app) Unpin(ctx context.Context, place gateway.Chat, id string) error {
	if a.commandOf(id) {
		return nil
	}
	err := a.at(place).api.RemovePinContext(ctx, place.ID, slack.NewRefToMessage(place.ID, id))
	if err != nil && strings.Contains(err.Error(), "no_pin") {
		return nil
	}
	return settled(err)
}

// A thread of Slack is the message it hangs under, so starting one under a message is answering there, and in a direct chat the thread is
// named after the talk where the profile has threads named. One that stands on its own hangs under a first message the app posts with the
// thread's name. A slash command is no message of its chat, so nothing hangs under it and it is answered where it was typed
func (a *app) Thread(ctx context.Context, place gateway.Chat, under, name string) (gateway.Chat, error) {
	if under != "" && a.commandOf(under) {
		return place, nil
	}
	if under == "" {
		title := strs.Filled(strs.Line(name), "A new thread")
		err := a.through(place, func(w workspace) error {
			_, ts, err := w.api.PostMessageContext(ctx, place.ID, append(a.posting(gateway.Chat{ID: place.ID}, false),
				slack.MsgOptionText("*"+escaped.Replace(title)+"*", false))...)
			under = ts
			return err
		})
		if err != nil {
			return gateway.Chat{}, settled(err)
		}
		a.mu.Lock()
		a.seeds.put(spot(gateway.Chat{ID: place.ID, Thread: under}), title, threadKept)
		a.mu.Unlock()
	}
	place.Thread = under
	a.mu.Lock()
	a.titled.put(spot(place), true, threadKept)
	a.mu.Unlock()
	if err := a.title(ctx, place, name); err != nil {
		a.link.Log().Debug().Str("chat", place.ID).Err(err).Msg("Slack did not return a direct chat thread")
	}
	return place, nil
}

// Whether a talk that begins in a direct chat outside any thread is answered in a thread under its first message, a talk of its own
func (a *app) ThreadsDirect(gateway.Chat) bool {
	return a.link.Config.GetBool(slackconfig.DirectThreads)
}

// Gives a thread another name: a thread of a direct chat, which Slack lists by name for an app that is an agent of Slack's, where the
// profile has threads named, and a thread the app hung under a first message of its own, whose message says its name. Slack tells nothing
// of names people give threads, so none is kept from being renamed
func (a *app) Rename(ctx context.Context, place gateway.Chat, _, to string) error {
	if to = strs.Line(to); place.Thread == "" || to == "" {
		return nil
	}
	key := spot(place)
	a.mu.Lock()
	seeded, seed := a.seeds.get(key)
	a.mu.Unlock()
	if !seed {
		return a.title(ctx, place, to)
	}
	if seeded == to {
		return nil
	}
	if _, _, _, err := a.at(place).api.UpdateMessageContext(ctx, place.ID, place.Thread, slack.MsgOptionText("*"+escaped.Replace(to)+"*",
		false)); err != nil {
		return settled(err)
	}
	a.mu.Lock()
	a.seeds.put(key, to, threadKept)
	a.mu.Unlock()
	return nil
}

// title sets a direct chat thread's title when the profile asks for thread titles: as a Slack agent session, otherwise as a Slack
// assistant thread.
// The agent session title is cut at Slack's 200 character limit, because a title can't be split. The assistant thread title has no
// documented limit and gets the full name.
func (a *app) title(ctx context.Context, place gateway.Chat, name string) error {
	name = strs.Line(name)
	if place.Kind != gateway.Direct || place.Thread == "" || name == "" || strings.HasPrefix(name, "/") ||
		!a.link.Config.GetBool(slackconfig.ThreadTitles) {
		return nil
	}
	w := a.at(place)
	_, err := w.api.RenameAgentSessionContext(ctx, slack.AgentSessionRenameParameters{Title: strs.Fit(name, titleLimit, "..."), ChannelID: place.ID,
		ThreadTS: place.Thread})
	if err == nil {
		return nil
	}
	return w.api.SetAssistantThreadsTitleContext(ctx, slack.AssistantThreadsSetTitleParameters{ChannelID: place.ID, ThreadTS: place.Thread,
		Title: name})
}
