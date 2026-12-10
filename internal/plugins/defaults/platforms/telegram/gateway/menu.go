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

// Telegram bot menu and inline query limits.
const (
	commandName  = 32
	commandAbout = 256
	inlinePage   = 50
	inlineKept   = 10
)

// Patterns for sanitizing Telegram slash command names (lowercase ASCII letters, digits, single underscores).
var (
	unnamed = regexp.MustCompile(`[^a-z0-9_]`)
	doubled = regexp.MustCompile(`_{2,}`)
)

// dashes normalizes Unicode dashes that Telegram rejects in command descriptions to ASCII hyphens.
var dashes = strings.NewReplacer("‒", "-", "–", "-", "—", "-", "―", "-", "−", "-")

// menuScopes lists the chat scopes where the bot command menu is registered.
var menuScopes = []string{"default", "all_private_chats", "all_group_chats"}

// listing represents one entry in Telegram's BotCommand list.
type listing struct {
	Command     string `json:"command"`
	Description string `json:"description"`
}

// menuName normalizes a command name to Telegram's [a-z0-9_] format up to commandName chars,
// returning empty if non-ASCII letters/digits would be lost or the name exceeds the length limit.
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

// listed builds the prioritized Telegram command menu up to MenuSize along with a map back to original command names.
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
		// Truncate descriptions to Telegram's 256-character limit.
		about := strs.Fit(strs.Line(dashes.Replace(strs.Filled(command.Help, command.Usage, "/"+command.Name))), commandAbout, "...")
		out = append(out, listing{Command: name, Description: about})
	}
	slices.SortStableFunc(out, func(x, y listing) int { return cmp.Compare(rank(x.Command), rank(y.Command)) })
	return out[:min(len(out), cfg.GetInt(telegramconfig.MenuSize))], spelled
}

// Menu registers the bot's slash-command menu across default, private, and group scopes.
// Forum supergroups receive per-chat menu registration lazily on their first incoming message.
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

// forum registers the bot command menu for a specific forum supergroup because group-scoped menus do not appear inside forum topics.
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
			b.link.Log().Debug().Int64("chat", id).Err(err).Msg("Failed to set forum bot command menu")
			b.mu.Lock()
			delete(b.forums, id)
			b.mu.Unlock()
		}
	}()
}

// unspelled maps a sanitized Telegram menu command name back to the host's original command name.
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

// inline responds to an inline query with matching slash commands for authorized users.
func (b *bot) inline(id string, from *user, query, offset string) {
	results := []map[string]any{}
	next := ""
	if from != nil && b.link.Lets(gateway.Chat{ID: strconv.FormatInt(from.ID, 10), Kind: gateway.Direct}, from.person()) {
		results, next = b.picks(query, offset)
	}
	params := map[string]any{"inline_query_id": id, "results": results, "cache_time": inlineKept, "is_personal": true, "next_offset": next}
	if err := b.call(b.link.Context(), "answerInlineQuery", params, nil); err != nil {
		b.link.Log().Debug().Err(err).Msg("Failed to answer inline query")
	}
}

// picks filters and paginates commands matching query, ranked by prefix, substring, then description match.
func (b *bot) picks(query, offset string) ([]map[string]any, string) {
	term, args, _ := strings.Cut(strings.TrimSpace(query), " ")
	term, args = strings.TrimLeft(strings.ToLower(term), "/"), strings.TrimSpace(args)
	wanted := strings.ReplaceAll(term, "-", "_")
	b.mu.Lock()
	commands := b.commands
	b.mu.Unlock()
	var starts, contains, descMatches []gateway.Command
	for _, command := range commands {
		name := strings.ReplaceAll(strings.ToLower(command.Name), "-", "_")
		switch {
		case strings.HasPrefix(name, wanted):
			starts = append(starts, command)
		case strings.Contains(name, wanted):
			contains = append(contains, command)
		case strings.Contains(strings.ToLower(command.Help), term):
			descMatches = append(descMatches, command)
		}
	}
	found := slices.Concat(starts, contains, descMatches)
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
			"description":           strs.Filled(command.Help, command.Usage),
			"input_message_content": map[string]any{"message_text": text}})
	}
	return results, next
}
