package gateway

import (
	"cmp"
	"context"
	"errors"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode"

	"github.com/nickheyer/icebath/v2/internal/gateway"
	telegramconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/platforms/telegram/config"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Most commands Telegram lists in the menu of a bot, the longest name and description of one there, how many inline answers one page
// holds and how many characters the description of one, and how many seconds Telegram keeps the answers to the same words
const (
	menuMost     = 100
	commandName  = 32
	commandAbout = 256
	inlinePage   = 50
	inlineAbout  = 100
	inlineKept   = 10
)

// What a command's name may not hold on Telegram, and underscores in a row, which a name holds one of
var (
	unnamed = regexp.MustCompile(`[^a-z0-9_]`)
	doubled = regexp.MustCompile(`_{2,}`)
)

// Dashes BotFather refuses in what a command does, each written as a hyphen
var dashes = strings.NewReplacer("‒", "-", "–", "-", "—", "-", "―", "-", "−", "-")

// Where Telegram lists the menu of the bot: in every chat, in chats of one person, and in groups
var menuScopes = []string{"default", "all_private_chats", "all_group_chats"}

// One command of the menu as Telegram takes it
type listing struct {
	Command     string `json:"command"`
	Description string `json:"description"`
}

// A command's name as Telegram lets one be named: in small letters, digits and single underscores, a hyphen made an underscore. Empty for
// one that would lose letters of another alphabet or be too long, which the menu leaves out
func menuName(raw string) string {
	name := strings.ReplaceAll(strings.ToLower(strings.TrimSpace(raw)), "-", "_")
	for _, found := range unnamed.FindAllString(name, -1) {
		if strings.IndexFunc(found, func(r rune) bool { return unicode.IsLetter(r) || unicode.IsDigit(r) }) >= 0 {
			return ""
		}
	}
	name = strings.Trim(doubled.ReplaceAllString(unnamed.ReplaceAllString(name, ""), "_"), "_")
	if len(name) > commandName {
		return ""
	}
	return name
}

// The commands as the menu lists them: each once under the name Telegram lets it have, saying what it does, those the settings put first
// in their order before the others, and no more than the settings let the menu list
func (b *bot) listed(commands []gateway.Command) ([]listing, map[string]string) {
	cfg := b.link.Config
	first := cfg.GetStringSlice(telegramconfig.MenuFirst)
	rank := func(name string) int {
		for i, wanted := range first {
			if menuName(wanted) == name {
				return i
			}
		}
		return len(first)
	}
	out := []listing{}
	spelled := map[string]string{}
	for _, command := range commands {
		name := menuName(command.Name)
		if _, taken := spelled[name]; name == "" || taken {
			continue
		}
		spelled[name] = command.Name
		about := strs.Fit(strs.Line(dashes.Replace(strs.Filled(command.Help, command.Usage, "/"+command.Name))), commandAbout, "…")
		out = append(out, listing{Command: name, Description: about})
	}
	slices.SortStableFunc(out, func(x, y listing) int { return cmp.Compare(rank(x.Command), rank(y.Command)) })
	return out[:min(len(out), max(1, min(cfg.GetInt(telegramconfig.MenuSize), menuMost)))], spelled
}

// Lists the commands a person may run in the menu of the bot under the slash, in every chat, in chats of one person and in groups. A
// forum, whose topics show none of the menu of groups, has the menu set for it alone the next time something is written there. Every
// command, those the menu leaves out among them, is kept for what a person types after the bot's handle
func (b *bot) Menu(ctx context.Context, commands []gateway.Command) error {
	menu, spelled := b.listed(commands)
	b.mu.Lock()
	b.commands, b.menu, b.spelled, b.forums = slices.Clone(commands), menu, spelled, map[int64]bool{}
	b.mu.Unlock()
	var failed []error
	for _, scope := range menuScopes {
		if err := b.call(ctx, "setMyCommands", map[string]any{"commands": menu, "scope": map[string]any{"type": scope}}, nil); err != nil {
			failed = append(failed, err)
		}
	}
	return errors.Join(failed...)
}

// Sets the menu of the bot for a forum the first time something is written there since the menu changed, as Telegram shows the topics of
// a forum none of the menu of groups
func (b *bot) forum(id int64) {
	b.mu.Lock()
	menu, done := b.menu, b.forums[id]
	if menu == nil || done {
		b.mu.Unlock()
		return
	}
	b.forums[id] = true
	b.mu.Unlock()
	go func() {
		params := map[string]any{"commands": menu, "scope": map[string]any{"type": "chat", "chat_id": id}}
		if err := b.call(b.link.Context(), "setMyCommands", params, nil); err != nil {
			b.link.Log().Debug().Int64("chat", id).Err(err).Msg("The menu of the bot could not be set for a forum")
			b.mu.Lock()
			delete(b.forums, id)
			b.mu.Unlock()
		}
	}()
}

// The text with the command it starts with named as the host knows it, where the menu lists it under another name Telegram lets it have
func (b *bot) unspelled(text string) string {
	word, rest := command(text)
	if word == "" {
		return text
	}
	b.mu.Lock()
	original, ok := b.spelled[word]
	b.mu.Unlock()
	if !ok || strings.EqualFold(original, word) {
		return text
	}
	return strings.TrimSpace("/" + original + " " + rest)
}

// Answers what a person typed after the bot's handle, in any chat, with the commands they may pick, a page at a time from where Telegram
// asks: those whose name starts with the first word typed, then those whose name holds it, then those whose description does, and every
// command for no word. Picking one sends the command with what was typed after the first word. Someone the profile does not let in is
// answered with nothing
func (b *bot) inline(id string, from *user, query, offset string) {
	results := []map[string]any{}
	next := ""
	if from != nil && b.link.Lets(gateway.Chat{ID: strconv.FormatInt(from.ID, 10), Kind: gateway.Direct}, from.person()) {
		results, next = b.picks(query, offset)
	}
	params := map[string]any{"inline_query_id": id, "results": results, "cache_time": inlineKept, "is_personal": true, "next_offset": next}
	if err := b.call(b.link.Context(), "answerInlineQuery", params, nil); err != nil {
		b.link.Log().Debug().Err(err).Msg("Telegram did not take the commands offered for what a person typed")
	}
}

// The commands that fit what a person typed, one page of them from the offset as inline answers, and the offset of the next page, empty
// when this is the last
func (b *bot) picks(query, offset string) ([]map[string]any, string) {
	term, args, _ := strings.Cut(strings.TrimSpace(query), " ")
	term, args = strings.TrimLeft(strings.ToLower(term), "/"), strings.TrimSpace(args)
	wanted := strings.ReplaceAll(term, "-", "_")
	b.mu.Lock()
	commands := b.commands
	b.mu.Unlock()
	var starts, holds, says []gateway.Command
	for _, command := range commands {
		name := strings.ReplaceAll(strings.ToLower(command.Name), "-", "_")
		switch {
		case strings.HasPrefix(name, wanted):
			starts = append(starts, command)
		case strings.Contains(name, wanted):
			holds = append(holds, command)
		case strings.Contains(strings.ToLower(command.Help), term):
			says = append(says, command)
		}
	}
	found := slices.Concat(starts, holds, says)
	start, _ := strconv.Atoi(offset)
	start = min(max(start, 0), len(found))
	end := min(start+inlinePage, len(found))
	next := ""
	if end < len(found) {
		next = strconv.Itoa(end)
	}
	results := []map[string]any{}
	for i, command := range found[start:end] {
		text := strings.TrimSpace("/" + command.Name + " " + args)
		results = append(results, map[string]any{"type": "article", "id": strconv.Itoa(start + i), "title": "/" + command.Name,
			"description":           strs.Fit(strs.Filled(command.Help, command.Usage), inlineAbout, "…"),
			"input_message_content": map[string]any{"message_text": strs.Fit(text, messageLimit, "…")}})
	}
	return results, next
}
