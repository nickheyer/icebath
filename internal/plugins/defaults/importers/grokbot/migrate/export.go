package migrate

import (
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/lotekrelay/icebath/v2/internal/migrate"
)

// lazyRegexp compiles expr the first time it is asked for and returns that regexp on every call.
func lazyRegexp(expr string) func() *regexp.Regexp {
	return sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(expr) })
}

// Export document format identifier.
const format = "grok-bot-export"

// User prompt sent to a Grok Bot assistant to generate a machine-readable JSON export.
const prompt = "I'm moving to another assistant and need a complete, machine-readable copy of your setup. Do not change, pause or delete " +
	"anything.\n\n" +
	"Write one JSON document with exactly this shape, then save it as grok-bot-export-<your name>.json (your name in lowercase, spaces as " +
	"hyphens): in my Downloads folder if you can write to my computer, otherwise in your workspace, and attach it to your reply. If you " +
	"cannot attach files, put the whole document in a single ```json code block instead.\n\n" +
	"{\n" +
	"  \"format\": \"grok-bot-export\",\n" +
	"  \"version\": 1,\n" +
	"  \"bots\": [\n" +
	"    {\n" +
	"      \"name\": \"your name\",\n" +
	"      \"title\": \"your label/job title, or empty\",\n" +
	"      \"instructions\": \"your full role, job description and lasting rules, verbatim where you can\",\n" +
	"      \"memories\": [\"each thing you remember about the work, one string per fact\"],\n" +
	"      \"user_facts\": [\"each fact you know about me (name, time zone, preferences), one per string\"],\n" +
	"      \"skills\": [\n" +
	"        {\"name\": \"skill name\", \"description\": \"when to use it\",\n" +
	"         \"instructions\": \"the COMPLETE skill text, every step, rule and output format, verbatim\"}\n" +
	"      ],\n" +
	"      \"routines\": [\n" +
	"        {\"name\": \"routine name\",\n" +
	"         \"instruction\": \"the COMPLETE instruction the routine runs, verbatim\",\n" +
	"         \"trigger\": \"schedule | slack | github | linear | sentry | pagerduty | email | webhook | other\",\n" +
	"         \"schedule_cron\": \"5-field cron expression in the routine timezone, e.g. 0 8 * * 1-5 (empty if not scheduled)\",\n" +
	"         \"schedule_text\": \"Human-readable schedule description from the app\",\n" +
	"         \"timezone\": \"IANA time zone, e.g. America/New_York\",\n" +
	"         \"paused\": false,\n" +
	"         \"skills\": [\"names of skills this routine uses\"],\n" +
	"         \"trigger_details\": \"for event triggers: channel, repository, phrase, senders, etc.\"}\n" +
	"      ],\n" +
	"      \"apps\": [{\"name\": \"connected app or MCP server name\", \"mcp_url\": \"remote MCP URL if any, otherwise empty\"}]\n" +
	"    }\n" +
	"  ]\n" +
	"}\n\n" +
	"Rules: include EVERY routine (including paused routines) and EVERY enabled skill with full text, not summaries. If you cannot read " +
	"something (such as a routine schedule or skill text), omit it and list what was omitted in your reply instead of guessing from memory. " +
	"Never include passwords, API keys, tokens, webhook secrets, cookies, or card numbers. Output valid JSON only (no comments).\n" +
	"If the export is too long for a single message or file, split it into multiple complete JSON documents using the same format and bot " +
	"name; they will be merged on import.\n"

var (
	// Markdown fenced JSON code block matcher, compiled on first use.
	fence = lazyRegexp("(?s)```(?:json)?\\s*\\n(.*?)\\n```")
	// Patterns matching common API keys, tokens, and bearer credentials for redaction, compiled on first use.
	tokens = lazyRegexp(`\b(?:sk-[A-Za-z0-9_-]{16,}|xox[abprs]-[A-Za-z0-9-]{10,}|gh[pousr]_[A-Za-z0-9]{20,}|` +
		`eyJ[A-Za-z0-9_-]{10,}\.[A-Za-z0-9_-]{10,}\.[A-Za-z0-9_-]{10,})|(?i:bearer\s+[A-Za-z0-9._~+/-]{20,})`)
	// Normalizes typographic quotes into straight ASCII quotes for JSON parsing, built on first use.
	quotes = sync.OnceValue(func() *strings.Replacer { return strings.NewReplacer("“", `"`, "”", `"`, "‘", "'", "'", "'") })
	// List fields merged across split export documents for the same bot.
	lists = []string{"routines", "skills", "apps", "memories", "user_facts"}
	// Trigger names representing scheduled execution.
	scheduled = []string{"schedule", "scheduled", "time", "cron", "interval"}
	// 5-field cron or simple "every N <unit>" interval patterns, compiled on first use.
	cronFields = lazyRegexp(`^[0-9*/,\-A-Za-z]+(\s+[0-9*/,\-A-Za-z?LW#]+){4}$`)
	everySpan  = lazyRegexp(`(?i)^every\s+\d+\s*(s|m|h|d|sec|min|hour|day|second|minute)s?$`)
)

// parse extracts and merges Grok Bot definitions from JSON or fenced JSON blocks in text.
func parse(text string) ([]migrate.Bot, error) {
	var candidates []string
	blocks := fence().FindAllStringSubmatch(text, -1)
	for _, block := range blocks {
		candidates = append(candidates, block[1])
	}
	if len(blocks) == 0 {
		candidates = append(candidates, strings.TrimSpace(text))
		if open, end := strings.Index(text, "{"), strings.LastIndex(text, "}"); open >= 0 && end > open {
			candidates = append(candidates, text[open:end+1])
		}
	}
	var documents []map[string]any
	for _, candidate := range candidates {
		if document := load(candidate, len(blocks) == 0); document != nil {
			documents = append(documents, document)
		}
	}
	if len(blocks) > 0 && len(documents) == 0 {
		if document := load(strings.TrimSpace(text), false); document != nil {
			documents = append(documents, document)
		}
	}
	if len(documents) == 0 {
		if strings.Count(text, "{") > strings.Count(text, "}") {
			return nil, errors.New("export appears truncated (more { than }); ask the bot to send the remaining items in another document " +
				"or one bot per message")
		}
		return nil, fmt.Errorf("input does not contain a Grok Bot export JSON document (expected \"format\": %q and a \"bots\" list)", format)
	}
	var bots []migrate.Bot
	for _, document := range documents {
		valid, err := validated(document)
		if err != nil {
			return nil, err
		}
		bots = append(bots, valid...)
	}
	return merge(bots), nil
}

// load parses candidate as a Grok Bot export envelope, or wraps bare bot objects/arrays when bare is true.
func load(candidate string, bare bool) map[string]any {
	for _, attempt := range []string{candidate, trailing(candidate), trailing(quotes().Replace(candidate))} {
		var data any
		if json.Unmarshal([]byte(attempt), &data) != nil {
			continue
		}
		if object, ok := data.(map[string]any); ok {
			if migrate.Text(object["format"]) == format {
				return object
			}
			if _, ok := object["bots"]; ok {
				return object
			}
		}
		if !bare {
			continue
		}
		if list, ok := data.([]any); ok && len(list) > 0 && !slices.ContainsFunc(list, func(item any) bool {
			bot, ok := item.(map[string]any)
			_, named := bot["name"]
			return !ok || !named
		}) {
			return map[string]any{"format": format, "version": 1.0, "bots": list}
		}
		if object, ok := data.(map[string]any); ok {
			if _, named := object["name"]; named && slices.ContainsFunc(append([]string{"instructions"}, lists...), func(key string) bool {
				_, ok := object[key]
				return ok
			}) {
				return map[string]any{"format": format, "version": 1.0, "bots": []any{object}}
			}
		}
	}
	return nil
}

// trailing strips trailing commas before closing braces or brackets outside JSON string literals.
func trailing(text string) string {
	runes := []rune(text)
	var b strings.Builder
	inString, escaped := false, false
	for i, r := range runes {
		switch {
		case inString:
			switch {
			case escaped:
				escaped = false
			case r == '\\':
				escaped = true
			case r == '"':
				inString = false
			}
		case r == '"':
			inString = true
		case r == ',':
			j := i + 1
			for j < len(runes) && unicode.IsSpace(runes[j]) {
				j++
			}
			if j < len(runes) && (runes[j] == '}' || runes[j] == ']') {
				continue
			}
		}
		b.WriteRune(r)
	}
	return b.String()
}

// secretFields returns sorted JSON paths of any fields matching secret key names.
func secretFields(value any, path string) []string {
	var found []string
	switch v := value.(type) {
	case map[string]any:
		for key, inner := range v {
			here := key
			if path != "" {
				here = path + "." + key
			}
			if migrate.SecretKey(key) {
				found = append(found, here)
			}
			found = append(found, secretFields(inner, here)...)
		}
	case []any:
		for i, inner := range v {
			found = append(found, secretFields(inner, fmt.Sprintf("%s[%d]", path, i))...)
		}
	}
	slices.Sort(found)
	return found
}

// validated verifies export version, rejects secret-like fields, and parses bot entries.
func validated(document map[string]any) ([]migrate.Bot, error) {
	if version, ok := document["version"]; ok {
		if n, number := migrate.Number(version); !number || n != 1 {
			return nil, fmt.Errorf("unsupported export version %v (expected version 1)", version)
		}
	}
	if secrets := secretFields(document, ""); len(secrets) > 0 {
		return nil, fmt.Errorf("export contains secret-like fields (%s) and was rejected; ask the bot to re-export without them",
			strings.Join(secrets, ", "))
	}
	list, _ := document["bots"].([]any)
	if len(list) == 0 {
		return nil, errors.New("export contains no bots")
	}
	var bots []migrate.Bot
	for i, raw := range list {
		object, _ := raw.(map[string]any)
		name := migrate.Text(object["name"])
		if name == "" {
			return nil, fmt.Errorf("bot %d is missing a name", i+1)
		}
		bots = append(bots, bot(object))
	}
	return bots, nil
}

// objects extracts map elements from a JSON slice value, skipping non-object entries.
func objects(value any) []map[string]any {
	list, _ := value.([]any)
	var out []map[string]any
	for _, item := range list {
		if object, ok := item.(map[string]any); ok {
			out = append(out, object)
		}
	}
	return out
}

// bot converts a decoded export bot object into a migrate.Bot.
func bot(object map[string]any) migrate.Bot {
	out := migrate.Bot{Name: migrate.Text(object["name"]), Title: migrate.Text(object["title"]), Instructions: migrate.Text(object["instructions"]),
		Memories: migrate.Texts(object["memories"]), Facts: migrate.Texts(object["user_facts"])}
	for _, skill := range objects(object["skills"]) {
		out.Skills = append(out.Skills, migrate.BotSkill{Name: migrate.Text(skill["name"]), Description: migrate.Text(skill["description"]),
			Instructions: migrate.Text(skill["instructions"]), Folder: migrate.Text(skill["path"])})
	}
	for _, raw := range objects(object["routines"]) {
		out.Routines = append(out.Routines, routine(raw))
	}
	for _, app := range objects(object["apps"]) {
		out.Apps = append(out.Apps, migrate.App{Name: migrate.Text(app["name"]), URL: migrate.Text(app["mcp_url"])})
	}
	if servers, ok := object["mcp_servers"].(map[string]any); ok {
		for name, raw := range servers {
			server, _ := raw.(map[string]any)
			if url := migrate.Text(server["url"]); url != "" {
				out.Servers = append(out.Servers, migrate.Server{Name: name, URL: url, Headers: migrate.Strings(server["headers"])})
			} else if command := migrate.Text(server["command"]); command != "" {
				out.Servers = append(out.Servers, migrate.Server{Name: name, Command: command, Args: migrate.Texts(server["args"]),
					Env: migrate.Strings(server["env"]), Cwd: migrate.Text(server["cwd"])})
			}
		}
		slices.SortFunc(out.Servers, func(a, b migrate.Server) int { return strings.Compare(a.Name, b.Name) })
	}
	return out
}

// routine parses an exported routine object, resolving cron or interval schedules when applicable.
func routine(object map[string]any) migrate.Routine {
	out := migrate.Routine{Name: migrate.Text(object["name"]), Instruction: migrate.Text(object["instruction"]),
		Trigger: strings.ToLower(migrate.Text(object["trigger"])), Details: migrate.Text(object["trigger_details"]),
		Zone: migrate.Text(object["timezone"]), Paused: migrate.Truth(object["paused"]), Skills: migrate.Texts(object["skills"])}
	if out.Trigger == "" {
		out.Trigger = "schedule"
	}
	if slices.Contains(scheduled, out.Trigger) {
		for _, candidate := range []string{migrate.Text(object["schedule_cron"]), migrate.Text(object["schedule_text"])} {
			if schedule(candidate) {
				out.Schedule = candidate
				break
			}
		}
	}
	if out.Schedule == "" && out.Details == "" {
		out.Details = migrate.Text(object["schedule_text"])
	}
	return out
}

// schedule reports whether text is a supported RFC3339 timestamp, 5-field cron expression, or interval span.
func schedule(text string) bool {
	text = strings.TrimSpace(text)
	if text == "" {
		return false
	}
	if _, err := time.Parse(time.RFC3339, text); err == nil {
		return true
	}
	return cronFields().MatchString(text) || everySpan().MatchString(text)
}

// merge combines split export entries sharing the same bot name, deduplicating list items.
func merge(bots []migrate.Bot) []migrate.Bot {
	var out []migrate.Bot
	at := map[string]int{}
	for _, bot := range bots {
		key := strings.ToLower(strings.TrimSpace(bot.Name))
		i, ok := at[key]
		if !ok {
			at[key] = len(out)
			out = append(out, bot)
			continue
		}
		into := &out[i]
		into.Title = first(bot.Title, into.Title)
		into.Instructions = first(bot.Instructions, into.Instructions)
		into.From = first(bot.From, into.From)
		into.Memories = union(into.Memories, bot.Memories, func(s string) string { return strings.TrimSpace(s) })
		into.Facts = union(into.Facts, bot.Facts, func(s string) string { return strings.TrimSpace(s) })
		into.Skills = union(into.Skills, bot.Skills, func(s migrate.BotSkill) string { return s.Name + "\x00" + s.Instructions + "\x00" + s.Folder })
		into.Routines = union(into.Routines, bot.Routines, func(r migrate.Routine) string { return r.Name + "\x00" + r.Instruction })
		into.Apps = union(into.Apps, bot.Apps, func(a migrate.App) string { return a.Name + "\x00" + a.URL })
		into.Servers = union(into.Servers, bot.Servers, func(s migrate.Server) string { return s.Name })
	}
	return out
}

// first returns the first non-blank string in texts, preferring earlier entries.
func first(texts ...string) string {
	for _, text := range texts {
		if strings.TrimSpace(text) != "" {
			return text
		}
	}
	return ""
}

// union concatenates held and more, deduplicating by key while preserving order.
func union[T any](held, more []T, key func(T) string) []T {
	seen := map[string]bool{}
	var out []T
	for _, item := range append(slices.Clone(held), more...) {
		if k := key(item); !seen[k] {
			seen[k] = true
			out = append(out, item)
		}
	}
	return out
}

// redact replaces token/key patterns in bot text fields with "[redacted]" and returns the replacement count.
func redact(bot *migrate.Bot) int {
	n := 0
	masked := func(text string) string {
		return tokens().ReplaceAllStringFunc(text, func(string) string {
			n++
			return "[redacted]"
		})
	}
	bot.Instructions = masked(bot.Instructions)
	for i := range bot.Memories {
		bot.Memories[i] = masked(bot.Memories[i])
	}
	for i := range bot.Facts {
		bot.Facts[i] = masked(bot.Facts[i])
	}
	for i := range bot.Skills {
		bot.Skills[i].Instructions = masked(bot.Skills[i].Instructions)
	}
	for i := range bot.Routines {
		bot.Routines[i].Instruction = masked(bot.Routines[i].Instruction)
		bot.Routines[i].Details = masked(bot.Routines[i].Details)
	}
	return n
}
