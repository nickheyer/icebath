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

// What keeps a name after an at sign from being read as someone called, where the community knows nobody of that name: a space of no
// width, U+200B
const unbound = "\xe2\x80\x8b"

// What the buzz program says of a name after an at sign that the community knows nobody of
var unknown = regexp.MustCompile(`mention '@([^']+)' does not match a current channel member`)

// What the buzz program prints of an event it published: whether the relay took it, its id, and why the relay refused it
type published struct {
	Accepted *bool  `json:"accepted"`
	Event    string `json:"event_id"`
	Message  string `json:"message"`
}

// Wraps a failure of the buzz program no later try mends, so the host gives the message up
func settled(err error) error {
	if failed, ok := errors.AsType[*refusal](err); ok && !failed.later {
		return gateway.Refuse(err)
	}
	return err
}

// The id of the message a send posted, as the buzz program says the relay took it, the path given named by the name of its file alone
func receipt(result ran, hide string) (string, error) {
	if result.code != 0 {
		return "", settled(failure(result, hide))
	}
	var told published
	if json.Unmarshal([]byte(result.out), &told) != nil || told.Accepted == nil {
		return "", errors.New("the buzz program did not say whether the message was taken")
	}
	if !*told.Accepted || strings.TrimSpace(told.Event) == "" {
		return "", gateway.Refuse(errors.New("Buzz did not take the message: " + strs.Filled(told.Message, "no reason given")))
	}
	return strings.TrimSpace(told.Event), nil
}

// Where an answer goes: into the thread the chat is in, under the first message of that thread; nowhere for a chat answered in place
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

// Starts a thread under the message: a thread of Buzz is the messages that answer the first of them, so it is the thread the message is
// in, or the one it begins
func (a *account) Thread(_ context.Context, chat gateway.Chat, under, _ string) (gateway.Chat, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	chat.Thread = strs.Filled(a.roots[under], under)
	return chat, nil
}

// The people of a channel by their keys: its members as the relay last listed them, or where it lists none, those who wrote there lately
// and those their messages named; and whoever wrote there since the account heard there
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

// The people a message calls by a name after an at sign: the people of the channel by what each is called, a name two people share
// calling neither, and the longest name read first, so a name that starts another is not read in its place
func (a *account) called(ctx context.Context, chat gateway.Chat, content string) []string {
	if !strings.Contains(content, "@") {
		return nil
	}
	byName := map[string][]string{}
	for _, key := range a.members(ctx, chat.ID) {
		// A person the relay has no name for is called by nothing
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

// The keys of the people a message calls: those the host knows the text calls, each by the key it knows them by, then those the
// channel's names written after an at sign call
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

// Posts text with the buzz program, which reads it from its input. The people it calls are named to the relay. Where the relay refuses
// them the text goes without them, where it knows nobody of a name written after an at sign that name goes as plain words, and where it
// still finds a name that is nobody's the account names itself. The path given is named by the name of its file alone in what went wrong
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
	// The buzz program reads every name after an at sign as someone called, and refuses a name it does not know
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

// The text with each place the name is written after an at sign kept from being read as someone called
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

// Posts the message: its text, then each file with its caption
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

// A file as one of this computer, which is what the buzz program sends: one that has an address alone is fetched first, and let go of
// once it was sent
func (a *account) local(ctx context.Context, file gateway.File) (string, func(), error) {
	if file.Path != "" {
		if info, err := os.Stat(file.Path); err != nil || !info.Mode().IsRegular() {
			return "", nil, gateway.Refuse(errors.New("the file is not on this computer"))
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

// Runs a command of the buzz program that publishes a change, such as an edit or a mark: what the relay refused fails, and the event it
// took is marked heard in the chat, so it is not taken for a message of someone's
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
		return gateway.Refuse(errors.New("Buzz did not take the change: " + strs.Filled(told.Message, "no reason given")))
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

// Changes the text of a message the account posted
func (a *account) Edit(ctx context.Context, chat gateway.Chat, id string, out gateway.Outgoing) error {
	if strings.TrimSpace(out.Text) == "" {
		return gateway.Refuse(errors.New("a message of Buzz can't be changed into one with no text"))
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

// Takes back a message the account posted
func (a *account) Delete(ctx context.Context, chat gateway.Chat, id string) error {
	return a.change(ctx, chat, "messages", "delete", "--event", id)
}

// Marks a message with the emoji
func (a *account) React(ctx context.Context, chat gateway.Chat, id, emoji string) error {
	return a.change(ctx, chat, "reactions", "add", "--event", id, "--emoji", emoji)
}

// Takes the account's mark off a message, which a buzz program that can't says it can't
func (a *account) Unreact(ctx context.Context, chat gateway.Chat, id, emoji string) error {
	return a.change(ctx, chat, "reactions", "remove", "--event", id, "--emoji", emoji)
}

// What a channel is called, as the relay says, kept for the messages that arrive there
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

// The channels and chats with one person the account hears in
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
