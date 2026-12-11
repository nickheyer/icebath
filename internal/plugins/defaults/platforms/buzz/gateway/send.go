package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/nickheyer/icebath/v2/internal/gateway"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// unbound is a zero-width space (U+200B) inserted after "@" to prevent non-member @tokens from being parsed as mentions.
const unbound = "\xe2\x80\x8b"

// unknown matches buzz CLI errors caused by an @mention that does not match any channel member.
var unknown = regexp.MustCompile(`mention '@([^']+)' does not match a current channel member`)

// published represents the JSON output from buzz publish commands.
type published struct {
	Accepted *bool  `json:"accepted"`
	Event    string `json:"event_id"`
	Message  string `json:"message"`
}

// settled marks non-transient CLI errors as permanent gateway refusals.
func settled(err error) error {
	if failed, ok := errors.AsType[*refusal](err); ok && !failed.later {
		return gateway.RefuseReason(err)
	}
	return err
}

// receipt parses the published event ID from a send command result, redacting full paths with hide.
func receipt(result ran, hide string) (string, error) {
	if result.code != 0 {
		return "", settled(failure(result, hide))
	}
	var told published
	if json.Unmarshal([]byte(result.out), &told) != nil || told.Accepted == nil {
		return "", errors.New("buzz CLI did not report acceptance status")
	}
	if !*told.Accepted || strings.TrimSpace(told.Event) == "" {
		return "", gateway.RefuseReason(errors.New("Buzz rejected message: " + strs.Filled(told.Message, "no reason given")))
	}
	return strings.TrimSpace(told.Event), nil
}

// anchor returns --reply-to flags targeting the thread root, or nil for non-threaded messages.
func (a *account) anchor(chat gateway.Chat) []string {
	if chat.Thread == "" {
		return nil
	}
	target := chat.Thread
	a.mu.Lock()
	if root := a.roots[target]; root != "" {
		target = root
	}
	a.mu.Unlock()
	return []string{"--reply-to", target}
}

// Thread updates chat.Thread to the thread root containing message under.
func (a *account) Thread(_ context.Context, chat gateway.Chat, under, _ string) (gateway.Chat, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	chat.Thread = strs.Filled(a.roots[under], under)
	return chat, nil
}

// members returns cached or queried member public keys for channel id, excluding this account.
func (a *account) members(ctx context.Context, id string) []string {
	a.mu.Lock()
	self, held := a.self, a.rosters[id]
	var keys []string
	if state := a.watched[id]; state != nil {
		for _, message := range state.meta {
			keys = append(keys, message.Author)
		}
	}
	a.mu.Unlock()
	if time.Since(held.at) >= rosterFor {
		held = roster{at: time.Now()}
		if result, err := a.run(ctx, []string{"channels", "members", "--channel", id}, nil); err == nil && result.code == 0 {
			var rows []any
			if jsonDecoder([]byte(result.out)).Decode(&rows) == nil {
				for _, row := range rows {
					if member, ok := row.(map[string]any); ok {
						row = member["pubkey"]
					}
					held.keys = append(held.keys, strings.ToLower(text(row)))
				}
			}
		}
		if len(held.keys) == 0 {
			if events, err := a.listed(ctx, "messages", "get", "--channel", id, "--limit", strconv.Itoa(fetchLimit)); err == nil {
				for _, event := range events {
					held.keys = append(append(held.keys, strings.ToLower(text(event["pubkey"]))), mentions(event)...)
				}
			}
		}
		if len(held.keys) > 0 {
			a.mu.Lock()
			a.rosters[id] = held
			a.mu.Unlock()
		}
	}
	keys = append(keys, held.keys...)
	slices.Sort(keys)
	return slices.DeleteFunc(slices.Compact(keys), func(key string) bool { return key == "" || key == self })
}

// called resolves @displayName mentions in content to unique channel member public keys, matching longest names first.
func (a *account) called(ctx context.Context, chat gateway.Chat, content string) []string {
	if !strings.Contains(content, "@") {
		return nil
	}
	byName := map[string][]string{}
	for _, key := range a.members(ctx, chat.ID) {
		// Skip members without a resolved display name.
		if name := a.name(ctx, key); name != "" && !strings.HasPrefix(name, "npub1") {
			byName[fold(name)] = append(byName[fold(name)], key)
		}
	}
	names := slices.Sorted(maps.Keys(byName))
	slices.SortStableFunc(names, func(x, y string) int { return len(y) - len(x) })
	folded := fold(content)
	var out []string
	for _, name := range names {
		found := false
		for from := 0; ; {
			at := strings.Index(folded[from:], "@"+name)
			if at < 0 {
				break
			}
			start, end := from+at, from+at+1+len(name)
			before, _ := utf8.DecodeLastRuneInString(folded[:start])
			after, _ := utf8.DecodeRuneInString(folded[end:])
			if (start == 0 || !wordy(before) && before != '@') && (end == len(folded) || !wordy(after)) {
				found = true
				folded = folded[:start] + strings.Repeat("\x00", end-start) + folded[end:]
			}
			from = start + 1
		}
		if keys := byName[name]; found && len(keys) == 1 && !slices.Contains(out, keys[0]) {
			out = append(out, keys[0])
		}
	}
	return out
}

// calls combines explicit mention IDs with @displayName mentions found in out.Text.
func (a *account) calls(ctx context.Context, chat gateway.Chat, out gateway.Outgoing) []string {
	var keys []string
	for _, mention := range out.Mentions {
		if key := person(mention.Person.ID); key != "" && !slices.Contains(keys, key) {
			keys = append(keys, key)
		}
	}
	for _, key := range a.called(ctx, chat, out.Text) {
		if !slices.Contains(keys, key) {
			keys = append(keys, key)
		}
	}
	return keys
}

// post sends a message via buzz CLI, retrying without mentions or escaping unknown @mentions when rejected by the relay.
func (a *account) post(ctx context.Context, chat gateway.Chat, args []string, content, hide string, calls []string) (string, error) {
	with := slices.Clone(args)
	for _, key := range calls {
		with = append(with, "--mention", key)
	}
	result, err := a.run(ctx, with, &content)
	if err != nil {
		return "", err
	}
	if result.code != 0 && len(calls) > 0 && strings.Contains(result.err, "not channel members") {
		if result, err = a.run(ctx, args, &content); err != nil {
			return "", err
		}
	}
	// Escape @tokens that the buzz CLI rejects as unknown channel members.
	if found := unknown.FindStringSubmatch(result.err); result.code != 0 && found != nil {
		if escaped := unbind(content, found[1]); escaped != content {
			if result, err = a.run(ctx, args, &escaped); err != nil {
				return "", err
			}
			content = escaped
		}
	}
	a.mu.Lock()
	self := a.self
	a.mu.Unlock()
	if result.code != 0 && self != "" && strings.Contains(result.err, "does not match a current channel member") {
		if result, err = a.run(ctx, append(slices.Clone(args), "--mention", self), &content); err != nil {
			return "", err
		}
	}
	id, err := receipt(result, hide)
	if err != nil {
		return "", err
	}
	a.mu.Lock()
	if state := a.watched[chat.ID]; state != nil {
		state.saw(id)
		state.remember(id, a.self, content)
	}
	a.mu.Unlock()
	return id, nil
}

// unbind inserts a zero-width space after "@" for occurrences of name in content to prevent mention parsing.
func unbind(content, name string) string {
	folded, target := fold(content), "@"+fold(name)
	var out strings.Builder
	last := 0
	for from := 0; ; {
		at := strings.Index(folded[from:], target)
		if at < 0 {
			break
		}
		start, end := from+at, from+at+len(target)
		before, _ := utf8.DecodeLastRuneInString(folded[:start])
		after, _ := utf8.DecodeRuneInString(folded[end:])
		if (start == 0 || unicode.IsSpace(before)) && (end == len(folded) || !plain(after) && !strings.ContainsRune("._-", after)) {
			out.WriteString(content[last:start+1] + unbound)
			last = start + 1
		}
		from = start + 1
	}
	out.WriteString(content[last:])
	return out.String()
}

// Send posts text and file attachments to chat.
func (a *account) Send(ctx context.Context, chat gateway.Chat, out gateway.Outgoing) (gateway.Sent, error) {
	var sent gateway.Sent
	anchor := a.anchor(chat)
	if out.Text != "" {
		args := append([]string{"messages", "send", "--channel", chat.ID, "--content", "-"}, anchor...)
		id, err := a.post(ctx, chat, args, out.Text, "", a.calls(ctx, chat, out))
		if err != nil {
			return sent, err
		}
		sent.IDs = append(sent.IDs, id)
	}
	for _, file := range out.Files {
		path, drop, err := a.local(ctx, file)
		if err != nil {
			return sent, err
		}
		args := append([]string{"messages", "send", "--channel", chat.ID, "--file", path, "--content", "-"}, anchor...)
		id, err := a.post(ctx, chat, args, file.Caption, path, nil)
		drop()
		if err != nil {
			return sent, err
		}
		sent.IDs = append(sent.IDs, id)
	}
	return sent, nil
}

// local returns a local file path for file, downloading remote files to a temporary directory cleaned up after sending.
func (a *account) local(ctx context.Context, file gateway.File) (string, func(), error) {
	if file.Path != "" {
		if info, err := os.Stat(file.Path); err != nil || !info.Mode().IsRegular() {
			return "", nil, gateway.Refuse(errors.New("file does not exist on disk"))
		}
		return file.Path, func() {}, nil
	}
	body, _, err := a.link.Open(ctx, file)
	if err != nil {
		return "", nil, err
	}
	defer body.Close()
	dir := filepath.Join(a.link.Folder(), "outgoing", strs.Random(8))
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", nil, err
	}
	path := filepath.Join(dir, safeName(file.Name))
	out, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err == nil {
		_, err = io.Copy(out, body)
		if closing := out.Close(); err == nil {
			err = closing
		}
	}
	if err != nil {
		os.RemoveAll(dir)
		return "", nil, err
	}
	return path, func() { os.RemoveAll(dir) }, nil
}

// change executes a buzz mutation CLI command and marks any resulting event ID as seen.
func (a *account) change(ctx context.Context, chat gateway.Chat, args ...string) error {
	result, err := a.run(ctx, args, nil)
	if err != nil {
		return err
	}
	if result.code != 0 {
		return settled(failure(result, ""))
	}
	var told published
	if json.Unmarshal([]byte(result.out), &told) != nil {
		return nil
	}
	if told.Accepted != nil && !*told.Accepted {
		return gateway.Refuse(errors.New("Buzz rejected change: " + strs.Filled(told.Message, "no reason given")))
	}
	if event := strings.TrimSpace(told.Event); event != "" {
		a.mu.Lock()
		if state := a.watched[chat.ID]; state != nil {
			state.saw(event)
		}
		a.mu.Unlock()
	}
	return nil
}

// Edit updates the text of a posted message.
func (a *account) Edit(ctx context.Context, chat gateway.Chat, id string, out gateway.Outgoing) error {
	if strings.TrimSpace(out.Text) == "" {
		return gateway.Refuse(errors.New("cannot edit a Buzz message to empty text"))
	}
	if err := a.change(ctx, chat, "messages", "edit", "--event", id, "--content="+out.Text); err != nil {
		return err
	}
	a.mu.Lock()
	if state := a.watched[chat.ID]; state != nil {
		state.remember(id, a.self, out.Text)
	}
	a.mu.Unlock()
	return nil
}

// Delete deletes a posted message.
func (a *account) Delete(ctx context.Context, chat gateway.Chat, id string) error {
	return a.change(ctx, chat, "messages", "delete", "--event", id)
}

// React adds an emoji reaction to a message.
func (a *account) React(ctx context.Context, chat gateway.Chat, id, emoji string) error {
	return a.change(ctx, chat, "reactions", "add", "--event", id, "--emoji", emoji)
}

// Unreact removes an emoji reaction from a message.
func (a *account) Unreact(ctx context.Context, chat gateway.Chat, id, emoji string) error {
	return a.change(ctx, chat, "reactions", "remove", "--event", id, "--emoji", emoji)
}

// Describe fetches and caches updated channel metadata from the relay.
func (a *account) Describe(ctx context.Context, id string) (gateway.Chat, error) {
	a.mu.Lock()
	state, title := a.watched[id], a.titles[id]
	a.mu.Unlock()
	chat := gateway.Chat{ID: id, Kind: gateway.Group, Title: title}
	if state != nil && state.Direct {
		chat.Kind = gateway.Direct
	}
	result, err := a.run(ctx, []string{"channels", "get", "--channel", id}, nil)
	if err != nil {
		return chat, err
	}
	if result.code != 0 {
		return chat, failure(result, "")
	}
	var told map[string]any
	if jsonDecoder([]byte(result.out)).Decode(&told) == nil && strings.TrimSpace(text(told["name"])) != "" {
		chat.Title = strings.TrimSpace(text(told["name"]))
		a.mu.Lock()
		a.titles[id] = chat.Title
		a.mu.Unlock()
	}
	return chat, nil
}

// Chats returns all tracked channels and DMs.
func (a *account) Chats(context.Context) ([]gateway.Chat, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	out := make([]gateway.Chat, 0, len(a.order))
	for _, id := range a.order {
		chat := gateway.Chat{ID: id, Kind: gateway.Group, Title: a.titles[id]}
		if a.watched[id].Direct {
			chat.Kind = gateway.Direct
		}
		out = append(out, chat)
	}
	return out, nil
}

// Confidential reports that a direct chat here reaches only the person in it (an encrypted direct message to one key), so /login may post a sign-in link and code
// there.
func (a *account) Confidential(chat gateway.Chat) bool { return chat.Kind == gateway.Direct }
