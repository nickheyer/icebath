package gateway

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/slack-go/slack"

	"github.com/lotekrelay/icebath/v2/internal/gateway"
	"github.com/lotekrelay/icebath/v2/internal/gateway/wire"
	slackconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/platforms/slack/config"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Slack limits: 200 characters per agent session title, 100 options per static select menu, and 75 characters per button or option label.
const (
	titleLimit  = 200
	mostOptions = 100
	optionLimit = 75
)

// File upload retry count and backoff base duration.
const (
	uploadTries = 3
	uploadWait  = 1500 * time.Millisecond
)

// final returns the set of Slack error codes that represent permanent refusals rather than transient failures.
var final = sync.OnceValue(func() map[string]bool {
	return map[string]bool{"channel_not_found": true, "not_in_channel": true, "is_archived": true, "user_not_found": true,
		"cannot_dm_bot": true, "restricted_action": true, "message_not_found": true, "thread_not_found": true, "account_inactive": true,
		"invalid_blocks": true, "msg_too_long": true, "no_text": true, "missing_scope": true, "invalid_auth": true, "token_revoked": true,
		"not_authed": true, "restricted_action_read_only_channel": true, "restricted_action_thread_only_channel": true,
		"restricted_action_non_threadable_channel": true, "invalid_name": true, "cant_update_message": true, "cant_delete_message": true,
		"edit_window_closed": true, "is_inactive": true, "file_not_found": true, "file_deleted": true}
})

// lost returns the set of Slack error codes proving the app lost a whole conversation for good: it no longer exists or was archived,
// the app is not in it, the user is gone or does not accept direct messages from apps, or the workspace forbids the app to post there.
var lost = sync.OnceValue(func() map[string]bool {
	return map[string]bool{"channel_not_found": true, "not_in_channel": true, "is_archived": true, "user_not_found": true,
		"cannot_dm_bot": true, "restricted_action": true, "account_inactive": true, "is_inactive": true}
})

// settled wraps permanent Slack API errors as gateway.Refusal so the gateway stops retrying.
func settled(err error) error {
	if refused, ok := errors.AsType[slack.SlackErrorResponse](err); ok && final()[refused.Err] {
		return gateway.Refuse(fmt.Errorf("Slack refused request: %s", refused.Err))
	}
	return err
}

// settledSend is settled for a message send: a refusal proving the app lost the conversation is marked gone, so scheduled deliveries
// stop trying it until it is reached again.
func settledSend(err error) error {
	if refused, ok := errors.AsType[slack.SlackErrorResponse](err); ok && lost()[refused.Err] {
		return gateway.RefuseGone(fmt.Errorf("Slack refused request: %s", refused.Err))
	}
	return settled(err)
}

// escaped returns the replacer that escapes &, <, and > for Slack mrkdwn.
var escaped = sync.OnceValue(func() *strings.Replacer { return strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;") })

// called replaces plain display mentions with Slack <@ID> user mentions, longest match first.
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

// posting builds default Slack message options for thread targeting, link/media unfurling, and channel broadcast.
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

// Send posts text, buttons, menus, and files to a Slack channel, DM, thread, or private response target.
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
	// User and @handle targets post to the person's direct message channel.
	place, err := a.reach(ctx, place)
	if err != nil {
		return gateway.Sent{}, settledSend(err)
	}
	// Final and interim non-growing replies replace any active draft message.
	if (out.Role == gateway.Answer || out.Role == gateway.Interim) && !out.Growing {
		a.drop(ctx, place)
	}
	var sent gateway.Sent
	err = a.through(place, func(w workspace) error {
		sent = gateway.Sent{}
		if text := shownWith(out); text != "" {
			// Only final answers and interim updates may broadcast to the parent channel, while progress lines stay in the thread.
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
	return sent, settledSend(err)
}

// shownWith returns the message text or a fallback prompt when only interactive blocks are present.
func shownWith(out gateway.Outgoing) string {
	if out.Text == "" && (len(out.Buttons) > 0 || len(out.List) > 0) {
		return "Pick an answer."
	}
	return out.Text
}

// privately posts a private slash command reply via response_url (replacing the running notice on first use) or ephemeral fallback, then uploads any files publicly.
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
					Msg("Slack rejected slash command response_url reply, falling back to ephemeral message")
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

// alone sends a targeted message ephemerally to out.To.ID when possible, falling back to public delivery if Slack rejects it.
func (a *app) alone(ctx context.Context, place gateway.Chat, out gateway.Outgoing) (gateway.Sent, bool, error) {
	if out.To.ID == "" {
		return gateway.Sent{}, false, nil
	}
	if text := shownWith(out); text != "" {
		if err := a.ephemeral(ctx, a.at(place), place, out.To.ID, text, blocks(text, out.Buttons, out.List)); err != nil {
			a.link.Log().Debug().Str("chat", place.ID).Err(err).Msg("Failed to post ephemeral message, falling back to chat post")
			return gateway.Sent{}, false, nil
		}
	}
	return a.rest(ctx, place, out)
}

// ephemeral posts an ephemeral message with optional interactive blocks visible only to person.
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

// rest uploads any attachments for an ephemeral reply to the chat since Slack ephemeral messages do not support files.
func (a *app) rest(ctx context.Context, place gateway.Chat, out gateway.Outgoing) (gateway.Sent, bool, error) {
	if len(out.Files) == 0 {
		return gateway.Sent{}, true, nil
	}
	sent, err := a.Send(ctx, place, gateway.Outgoing{Files: out.Files, Role: out.Role})
	return sent, true, err
}

// upload stages files sequentially and completes their external upload into the chat or thread.
// Slack does not return a message timestamp for completed file uploads.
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

// staged uploads one file with exponential backoff on transient failures.
func (a *app) staged(ctx context.Context, w workspace, file gateway.File) (string, string, error) {
	name := strs.Filled(file.Name, filepath.Base(file.Path), "file")
	for try := 1; ; try++ {
		id, err := a.stage(ctx, w, file, name)
		_, refused := errors.AsType[slack.SlackErrorResponse](err)
		_, final := errors.AsType[*gateway.Refusal](err)
		if err == nil || refused || final || ctx.Err() != nil || try == uploadTries {
			return id, name, err
		}
		a.link.Log().Debug().Str("file", name).Err(err).Msg("Slack file upload failed, retrying")
		if !wire.Sleep(ctx, time.Duration(try)*uploadWait) {
			return "", name, ctx.Err()
		}
	}
}

// stage performs a single external upload attempt to Slack and returns the resulting file ID.
func (a *app) stage(ctx context.Context, w workspace, file gateway.File, name string) (string, error) {
	body, size, err := a.link.Open(ctx, file)
	if err != nil {
		return "", err
	}
	defer body.Close()
	var reader io.Reader = body
	// Buffer the stream to measure length when the source size is unknown, because Slack requires FileSize upfront.
	if size <= 0 {
		data, err := io.ReadAll(body)
		if err != nil {
			return "", err
		}
		reader, size = bytes.NewReader(data), int64(len(data))
	}
	if size == 0 {
		return "", gateway.Refuse(fmt.Errorf("%s is empty. Slack rejects zero-byte files.", name))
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

// buttonStyle returns the Slack button style for a gateway button style, and Slack's default style for any other.
func buttonStyle(style string) slack.Style {
	switch style {
	case gateway.ButtonGo, gateway.ButtonMain:
		return slack.StylePrimary
	case gateway.ButtonStop:
		return slack.StyleDanger
	}
	return slack.StyleDefault
}

// blocks lays out text sections, button rows, and static select menus within Slack's 50-block and 75-character label limits, returning nil when no interactive controls are present.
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
			key.URL, key.Style = button.URL, buttonStyle(button.Style)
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
		// Static select menus have no outer button label until opened.
		menus = append(menus, slack.NewOptionsSelectBlockElement(slack.OptTypeStatic, nil, fmt.Sprintf("menu%d", start/mostOptions),
			options...))
	}
	// Actions blocks support up to mostButtons menus or buttons each.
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

// Edit updates a posted message's text and interactive blocks, or edits an ephemeral message via its response_url.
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

// Delete deletes a posted message, or deletes an ephemeral message via its response_url.
func (a *app) Delete(ctx context.Context, place gateway.Chat, id string) error {
	if address := a.ephemeralAt(id); address != "" {
		return a.answerAt(ctx, address, map[string]any{"delete_original": true})
	}
	_, _, err := a.at(place).api.DeleteMessageContext(ctx, place.ID, id)
	return settled(err)
}

// ephemeralAt returns the stored response_url for an ephemeral message ID, or empty if none.
func (a *app) ephemeralAt(id string) string {
	a.mu.Lock()
	defer a.mu.Unlock()
	address, _ := a.ephemerals.get(id)
	return address
}

// answerAt posts an update or deletion payload to a Slack interaction response_url.
func (a *app) answerAt(ctx context.Context, address string, body map[string]any) error {
	err := wire.JSON(ctx, a.link.Client(30*time.Second), http.MethodPost, address, nil, body, nil)
	if failed, ok := errors.AsType[*wire.Error](err); ok && failed.Status/100 == 4 {
		return gateway.Refuse(fmt.Errorf("Slack no longer accepts updates to this ephemeral message: %w", err))
	}
	return err
}

// thinking is the threshold after which status switches from thinking to still-working elapsed time.
const thinking = 30 * time.Second

// labour tracks when work started in a thread and any active status label.
type labour struct {
	began time.Time
	doing string
}

// Typing sets the thread assistant status while generating a reply, when supported by the app.
func (a *app) Typing(ctx context.Context, place gateway.Chat) error {
	if place.Thread == "" || a.statusless.Load() {
		return nil
	}
	return a.status(ctx, place, a.labouring(place, nil))
}

// ShowStatus sets an explicit thread status string, or restores thinking status when text is empty.
func (a *app) ShowStatus(ctx context.Context, place gateway.Chat, text string) error {
	if place.Thread == "" || a.statusless.Load() {
		return nil
	}
	return a.status(ctx, place, a.labouring(place, &text))
}

// labouring resolves the current thread status string from tool state, thinking config, or elapsed duration.
func (a *app) labouring(place gateway.Chat, doing *string) string {
	key, now := spot(place), time.Now()
	a.mu.Lock()
	if a.working == nil {
		a.working = map[string]labour{}
	}
	// Evict stale entries that missed their completion callback.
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

// Finished clears the active thread assistant status after reply generation ends.
func (a *app) Finished(ctx context.Context, place gateway.Chat) {
	a.mu.Lock()
	delete(a.working, spot(place))
	a.mu.Unlock()
	if err := a.status(ctx, place, ""); err != nil {
		a.link.Log().Debug().Err(err).Msg("Failed to clear Slack thread status")
	}
}

// status updates the Slack assistant thread status, disabling future calls if the app does not support agent status.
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

// emojiWritten matches a Slack emoji shortcode with optional colons and skin-tone suffix.
var emojiWritten = lazyRegexp(`^:?([a-z0-9_+'-]+)(?:::(skin-tone-[2-6]))?:?$`)

// named resolves Unicode emoji or shortcodes into Slack's reaction name format.
func named(emoji string) (string, bool) {
	if name, ok := nameOf(emoji); ok {
		return name, true
	}
	written := emojiWritten().FindStringSubmatch(strings.ToLower(strings.TrimSpace(emoji)))
	if written == nil {
		return "", false
	}
	if written[2] != "" {
		return written[1] + "::" + written[2], true
	}
	return written[1], true
}

// unnamed rejects Unicode emoji without a mapped Slack shortcode.
func unnamed(emoji string) error {
	return gateway.Refuse(fmt.Errorf("Slack reactions require a known emoji shortcode: %s is unknown. Use a shortcode such as "+
		"thumbsup.", emoji))
}

// React adds a Slack emoji reaction to message id, ignoring duplicate reactions and synthetic slash command IDs.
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

// Pin pins a message in its channel, ignoring duplicate pins and synthetic slash command IDs.
func (a *app) Pin(ctx context.Context, place gateway.Chat, id string) error {
	if a.commandOf(id) {
		return gateway.Refuse(errors.New("Slack slash commands are not channel messages and cannot be pinned."))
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

// Thread starts a thread under message under, or posts a seed message when under is empty, and titles DM threads when enabled.
func (a *app) Thread(ctx context.Context, place gateway.Chat, under, name string) (gateway.Chat, error) {
	if under != "" && a.commandOf(under) {
		return place, nil
	}
	if under == "" {
		title := strs.Filled(strs.Line(name), "A new thread")
		err := a.through(place, func(w workspace) error {
			_, ts, err := w.api.PostMessageContext(ctx, place.ID, append(a.posting(gateway.Chat{ID: place.ID}, false),
				slack.MsgOptionText("*"+escaped().Replace(title)+"*", false))...)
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
		a.link.Log().Debug().Str("chat", place.ID).Err(err).Msg("Failed to set Slack DM thread title")
	}
	return place, nil
}

// ThreadsDirect reports whether top-level DM messages spawn session threads.
func (a *app) ThreadsDirect(gateway.Chat) bool {
	return a.link.Config.GetBool(slackconfig.DirectThreads)
}

// Rename updates a seed message title or DM assistant thread title.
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
	if _, _, _, err := a.at(place).api.UpdateMessageContext(ctx, place.ID, place.Thread, slack.MsgOptionText("*"+escaped().Replace(to)+"*",
		false)); err != nil {
		return settled(err)
	}
	a.mu.Lock()
	a.seeds.put(key, to, threadKept)
	a.mu.Unlock()
	return nil
}

// title sets a DM thread title via agents.sessions.rename (200-char limit) or assistant.threads.setTitle.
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

// Confidential reports that a direct chat here reaches only the person in it (an im with one person; multi-person DMs arrive as group chats), so /login may post a sign-in link and code
// there.
func (a *app) Confidential(chat gateway.Chat) bool { return chat.Kind == gateway.Direct }
