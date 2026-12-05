package sessions

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/nickheyer/icebath/v2/internal/auxiliary"
	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/provider"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

const (
	// Longest title a session keeps
	MaxTitle = 100
	// Characters of the opening message the title model reads, its budget in the helper's request: a longer message is cut and marked "..."
	// for it, as a title needs only the start
	titleInput = 1000
	// More words than this is an answer, not a title
	titleWords     = 12
	titleMaxTokens = 512
	pasteLabel     = "\n\nPasted content:\n"
)

// Helper task that titles sessions, and the settings it keeps besides those of every task
const (
	TitleTask       = "title_generation"
	TitleEnabled    = "enabled"
	TitleUpgrade    = "model_upgrade_enabled"
	TitleRetitle    = "retitle"
	TitlePreferFast = "prefer_fast_model"
	TitleLanguage   = "language"
)

var (
	titleControl   = regexp.MustCompile(`[\x00-\x08\x0b\x0c\x0e-\x1f\x7f]`)
	titleInvisible = regexp.MustCompile(`[\x{200b}-\x{200f}\x{2028}-\x{202e}\x{2060}-\x{2069}\x{feff}\x{fffc}\x{fff9}-\x{fffb}]`)
	numberedTitle  = regexp.MustCompile(`^(.*?) #(\d+)$`)
	attachmentRef  = regexp.MustCompile(`@(?:file|folder):\S+`)
	contextFooter  = regexp.MustCompile(`(?s)\n+--- (?:Context Warnings|Attached Context) ---\n.*`)
	// @file: and @folder: references, quoted or bare, with a line range
	contextReference = regexp.MustCompile("(^|[^\\w/])@(?:file|folder):(?:(?:`[^`\\n]+`|\"[^\"\\n]+\"|'[^'\\n]+')(?::\\d+(?:-\\d+)?)?|\\S+)")
	fencedTitle      = regexp.MustCompile("(?s)^```(?:json)?\\s*(.*?)\\s*```$")
	looseTitle       = regexp.MustCompile(`"title"\s*:\s*"((?:[^"\\]|\\.)*)"`)
	titleEdge        = regexp.MustCompile(`^[\W_]+|[\W_]+$`)
	thinkBlock       = regexp.MustCompile(`(?s)<think>.*?</think>|<thinking>.*?</thinking>|<reasoning>.*?</reasoning>|<thought>.*?</thought>|` +
		`<REASONING_SCRATCHPAD>.*?</REASONING_SCRATCHPAD>|<思考>.*?</思考>|<反思>.*?</反思>|<推理>.*?</推理>|<推敲>.*?</推敲>`)
)

// Tags of the wrappers a slash command or an editor puts around what was typed
var controlWrappers = []string{"command-message", "command-name", "command-args", "local-command-caveat", "local-command-stderr", "local-command-stdout",
	"task-notification", "system-reminder", "ide_opened_file", "ide_selection"}

// Starts of user messages icebath writes itself, which are never titled
var machinePrefixes = []string{SummaryPrefix, "[Runtime note:", "[System note:", "[SYSTEM]"}

var (
	goodExamples = []string{"Fix login button on mobile", "Postgres connection pool exhaustion", "Friendly greeting"}
	vagueExample = "Code changes"
	// Titles the model echoed from the prompt, the greeting excepted
	echoes = []string{"code changes", "fix login button on mobile", "postgres connection pool exhaustion"}
	// Title asked for on a bare greeting, which a later message may replace
	greetings = []string{"friendly greeting", "friendly greeting in chat"}
)

// Helper task that titles sessions, registered with the helper models by the sessions host
type Titles struct{}

// Tasks session titling runs on, with the settings titles keep
func (Titles) Tasks() []auxiliary.Task {
	return []auxiliary.Task{{
		Name: TitleTask, Title: "Session titles", About: "The model that names new sessions", Order: 10, Timeout: 30, Critical: true,
		Settings: []config.Setting{
			{Key: TitleEnabled, Title: "Name new sessions", About: "Give each new session a title made from its first message.", Default: true},
			{Key: TitleUpgrade, Title: "Model titles", About: "Replace the first title with one the model writes, in a call that costs a little.",
				Default: false},
			{Key: TitleRetitle, Title: "Retitle", About: "Title the session again from its second and third messages.", Default: false},
			{Key: TitleLanguage, Title: "Language", About: "The language for session titles.", Default: "", Empty: true},
			{Key: TitlePreferFast, Title: "Fast model", About: "Use a faster model from the session's provider when one is available.", Default: false,
				Advanced: true},
		},
	}}
}

// Title as a session keeps it: control and invisible characters dropped, whitespace collapsed. Empty clears the title
func SanitizeTitle(title string) (string, error) {
	title = strings.ToValidUTF8(title, "\uFFFD")
	title = titleInvisible.ReplaceAllString(titleControl.ReplaceAllString(title, ""), "")
	title = strs.Line(title)
	if n := utf8.RuneCountInString(title); n > MaxTitle {
		return "", fmt.Errorf("A title can be at most %s, and this one has %s.", strs.Counted(MaxTitle, "characters"), strs.Number(float64(n)))
	}
	return title, nil
}

// Rank of a title source, an unknown one ranking lowest
func TitleRank(source string) int {
	return slices.Index([]string{TitleDerived, TitleLLM, TitleUser}, source)
}

// Base of a numbered title and its number, false for one not numbered
func NumberedTitle(title string) (string, int, bool) {
	match := numberedTitle.FindStringSubmatch(title)
	if match == nil {
		return "", 0, false
	}
	n, err := strconv.Atoi(match[2])
	return match[1], n, err == nil
}

// Whether a user wrote the message, rather than icebath or an attachment alone
func Titleable(message string) bool {
	trimmed := strings.TrimLeftFunc(message, unicode.IsSpace)
	if trimmed == "" {
		return false
	}
	for _, prefix := range machinePrefixes {
		if strings.HasPrefix(trimmed, prefix) {
			return false
		}
	}
	return strings.TrimSpace(typed(message)) != "" && !attachmentOnly(message)
}

// What the user typed: a skill turn as its command and instruction, without the wrappers a slash command puts around it
func typed(message string) string {
	if described, ok := DescribeSkill(message, " "); ok {
		message = described
	}
	current := strings.TrimSpace(message)
	for range len(controlWrappers) * 2 {
		stripped := unwrap(current)
		if stripped == current {
			break
		}
		current = stripped
	}
	return current
}

// Text without one leading wrapper, what follows it kept over what it holds
func unwrap(text string) string {
	lowered := strings.ToLower(text)
	for _, tag := range controlWrappers {
		open, closing := "<"+tag+">", "</"+tag+">"
		if !strings.HasPrefix(lowered, open) {
			continue
		}
		at := strings.Index(lowered, closing)
		if at < 0 {
			return strings.TrimSpace(text[len(open):])
		}
		if kept := strings.TrimSpace(text[at+len(closing):]); kept != "" {
			return kept
		}
		return strings.TrimSpace(text[len(open):at])
	}
	return text
}

// Whether only references to files and their attached text are left of the message
func attachmentOnly(message string) bool {
	return strings.TrimSpace(contextReference.ReplaceAllString(contextFooter.ReplaceAllString(message, ""), "$1")) == ""
}

// titleSource returns the text a title is made from: what was typed, with the start of a paste after it when there is one, within
// titleInput characters, each part cut there marked "...".
func titleSource(message, preview string) string {
	message = typed(message)
	if preview = strings.TrimSpace(preview); preview == "" {
		return strs.Clip(message, titleInput)
	}
	message = strings.TrimSpace(contextFooter.ReplaceAllString(message, ""))
	if strings.TrimSpace(attachmentRef.ReplaceAllString(message, "")) == "" {
		return strs.Clip(preview, titleInput)
	}
	budget := min(utf8.RuneCountInString(message), titleInput/2)
	rest := titleInput - budget - utf8.RuneCountInString(pasteLabel)
	if rest <= 0 {
		return strs.Clip(message, titleInput)
	}
	return strs.Clip(message, budget) + pasteLabel + strs.Clip(preview, rest)
}

// DeriveTitle returns the instant title, always a whole text: the message's first line fit to title a session when it is at most
// MaxTitle characters, otherwise that line's first sentence when that is. It is empty when nothing can be titled that way, and the session
// waits for a title the model writes or the user gives.
func DeriveTitle(message, preview string) string {
	if strings.TrimSpace(preview) == "" && attachmentOnly(message) {
		return ""
	}
	// A title is looked for in what was typed, then in the paste after it, in titleSource's order
	lines := strings.Split(typed(message), "\n")
	if strings.TrimSpace(preview) != "" {
		lines = nil
		stripped := strings.TrimSpace(contextFooter.ReplaceAllString(typed(message), ""))
		if strings.TrimSpace(attachmentRef.ReplaceAllString(stripped, "")) != "" {
			lines = strings.Split(stripped, "\n")
		}
		lines = append(lines, strings.Split(preview, "\n")...)
	}
	for _, candidate := range lines {
		if candidate = strs.Line(candidate); !titleWorthy(candidate) {
			continue
		}
		for _, whole := range []string{candidate, strs.Opening(candidate)} {
			if utf8.RuneCountInString(whole) <= MaxTitle {
				return whole
			}
		}
		return ""
	}
	return ""
}

// Named returns the name that the running sessions list gives the session: its title, otherwise the opening words in the first message
// the user sent it. When the session has neither, the name is empty, and the list then calls the session by its place.
func Named(session *sessionsv1.Session) string {
	if title := strs.Line(session.GetTitle()); title != "" {
		return title
	}
	return openingWords(session.GetPreview())
}

// inlineFooter matches the context attached after a message once the message is on one line.
var inlineFooter = regexp.MustCompile(`(?s)\s*--- (?:Context Warnings|Attached Context) ---.*`)

// openingWords returns the first words in a message the user wrote, on one line: whole words within MaxTitle characters, and the first
// word whole even when it is longer. The references to attached files and the context attached after the message are left out, and when
// icebath wrote the message the result is empty.
func openingWords(message string) string {
	if !Titleable(message) {
		return ""
	}
	text := inlineFooter.ReplaceAllString(contextFooter.ReplaceAllString(typed(message), ""), "")
	text = contextReference.ReplaceAllString(text, "$1")
	var b strings.Builder
	length := 0
	for _, word := range strings.Fields(text) {
		size := utf8.RuneCountInString(word)
		if length > 0 {
			if length+1+size > MaxTitle {
				break
			}
			b.WriteByte(' ')
			length++
		}
		b.WriteString(word)
		length += size
	}
	return b.String()
}

// titleWorthy reports whether a line is fit to title a session.
// Such a line holds a letter or a digit, and it is not a code fence or a paste heading.
func titleWorthy(line string) bool {
	if line == "" || strings.HasPrefix(line, "```") || strings.HasPrefix(line, "~~~") || line == strings.TrimSpace(pasteLabel) {
		return false
	}
	return strings.IndexFunc(line, func(r rune) bool { return unicode.IsLetter(r) || unicode.IsDigit(r) }) >= 0
}

// System prompt of the title model, in the language asked for or the user's
func titlePrompt(language string) string {
	rule := "- Write the title in the same language as the user's message."
	if language = strings.TrimSpace(language); language != "" {
		rule = "- Write the title in " + language + "."
	}
	var b strings.Builder
	b.WriteString("You name sessions. Given the user's opening message, write a title that lets them find this session again in a list.\n\n" +
		"Rules:\n" +
		"- 3 to 7 words, sentence case (capitalize only the first word and proper nouns).\n" +
		"- Describe what the user wants DONE, not that they asked a question.\n" +
		"- Keep technical terms, filenames, numbers, and error codes exact.\n" +
		"- Drop filler words: the, this, my, a, an.\n" +
		"- No trailing punctuation, no quotes, no tool names, no 'Title:' prefix.\n" +
		"- Never answer the message. Title it.\n" +
		"- Always produce something, even for a bare greeting.\n" +
		rule + "\n")
	for _, title := range goodExamples {
		b.WriteString(`Good: {"title": "` + title + "\"}\n")
	}
	b.WriteString(`Too vague: {"title": "` + vagueExample + "\"}\n" +
		`Too long: {"title": "Investigate and fix the issue where the login button does not respond on mobile devices"}` + "\n\n" +
		`Reply with JSON only: {"title": "..."}`)
	return b.String()
}

// Title of a JSON reply, strictly parsed then by its field alone, false when it holds none
func jsonTitle(raw string) (string, bool) {
	var parsed struct {
		Title *string `json:"title"`
	}
	if json.Unmarshal([]byte(raw), &parsed) == nil && parsed.Title != nil {
		return strings.TrimSpace(*parsed.Title), true
	}
	match := looseTitle.FindStringSubmatch(raw)
	if match == nil {
		return "", false
	}
	var unquoted string
	if json.Unmarshal([]byte(`"`+match[1]+`"`), &unquoted) == nil {
		return strings.TrimSpace(unquoted), true
	}
	return strings.TrimSpace(match[1]), true
}

// Title in the model's reply: JSON, then the first line of prose, nothing of a reply cut short
func replyTitle(text string) string {
	raw := strings.TrimSpace(text)
	if match := fencedTitle.FindStringSubmatch(raw); match != nil {
		raw = strings.TrimSpace(match[1])
	}
	if raw != "" {
		if title, ok := jsonTitle(raw); ok {
			return title
		}
		truncated := strings.HasPrefix(raw, `{"`) || strings.HasPrefix(raw, `["`) || strings.HasPrefix(raw, "[{") ||
			strings.HasPrefix(raw, "```") && strings.Count(raw, "```")%2 == 1
		if !truncated {
			raw = strings.TrimSpace(thinkBlock.ReplaceAllString(raw, ""))
			for _, line := range strings.Split(raw, "\n") {
				if line = strings.TrimSpace(line); line != "" {
					if title := strings.TrimSpace(strings.Trim(dropTitlePrefix(line), `"'`)); title != "" {
						return title
					}
					break
				}
			}
		}
	}
	return ""
}

func dropTitlePrefix(text string) string {
	if strings.HasPrefix(strings.ToLower(text), "title:") {
		return strings.TrimSpace(text[len("title:"):])
	}
	return text
}

// cleanTitle returns the model's title tidied and whole: whitespace collapsed, quotes, a Title: prefix and trailing punctuation dropped.
func cleanTitle(text string) string {
	return strings.TrimRight(dropTitlePrefix(strings.TrimSpace(strings.Trim(strs.Line(text), `"'`))), ".!,;:")
}

func titleEdges(title string) string {
	return strings.ToLower(titleEdge.ReplaceAllString(strings.TrimSpace(title), ""))
}

// What asks for a title
type TitleRequest struct {
	// Message the user sent and the start of what they pasted with it
	Message, Preview string
	// Model to write the title on in place of the task's, such as a fast one of the session's provider
	Model string
}

// Title the helper model writes for the message, with the authority it is stored at: a greeting's stays derived, so a later message can
// replace it. Empty when titles are off, the message can't be titled or the model gave nothing usable
func GenerateTitle(ctx context.Context, aux *auxiliary.Client, request TitleRequest) (string, string, error) {
	task := auxiliary.Task{Name: TitleTask}
	if !aux.Config.GetBool(task.Key(TitleEnabled)) {
		return "", "", nil
	}
	snippet := titleSource(request.Message, request.Preview)
	if strings.TrimSpace(snippet) == "" || strings.TrimSpace(request.Preview) == "" && attachmentOnly(snippet) {
		return "", "", nil
	}
	reply, err := aux.Complete(ctx, auxiliary.Request{
		Task:      TitleTask,
		Messages:  auxiliary.Prompt(titlePrompt(aux.Config.GetString(task.Key(TitleLanguage))), snippet),
		Model:     request.Model,
		MaxTokens: titleMaxTokens,
		Reasoning: new("none"),
		Format: &provider.Format{Name: "session_title", Strict: true, Schema: map[string]any{
			"type": "object", "properties": map[string]any{"title": map[string]any{"type": "string"}}, "required": []string{"title"}, "additionalProperties": false,
		}},
	})
	if err != nil {
		return "", "", err
	}
	title := cleanTitle(replyTitle(reply))
	switch {
	case title == "", len(strings.Fields(title)) > titleWords, utf8.RuneCountInString(title) > MaxTitle, slices.Contains(echoes, titleEdges(title)):
		return "", "", nil
	case slices.Contains(greetings, titleEdges(title)):
		return title, TitleDerived, nil
	}
	return title, TitleLLM, nil
}

// Families of fast models, the most wanted first, and words of models that are not plain chat models
var (
	fastFamilies = []string{"gpt-mini-latest", "gpt-nano-latest", "claude-haiku-latest", "gemini-flash-latest", "gpt-5.4-nano", "gpt-5.4-mini", "gpt-5-mini",
		"haiku-4.5", "gemini-3.6-flash", "flash-lite", "-nano", "-mini", "-flash", "haiku"}
	notFast = []string{"thinking", "reason", "-r1", "minilm", ":batch", ":free", "o1-", "o3-", "o4-", "codex", "audio", "-vl", "embed", "-tts",
		"-transcribe", "-realtime", "-image", "-search-preview"}
)

// Newest model of the first fast family the list holds, empty when it holds none: the ids ordered with the numbers in them compared as
// numbers, so a family's newest release comes first
func FastModel(ids []string) string {
	ids = slices.Clone(ids)
	slices.SortStableFunc(ids, func(a, b string) int { return -strs.CompareVersions(strings.ToLower(a), strings.ToLower(b)) })
	for _, family := range fastFamilies {
		for _, id := range ids {
			lowered := strings.ToLower(id)
			if strings.Contains(lowered, family) && !slices.ContainsFunc(notFast, func(word string) bool { return strings.Contains(lowered, word) }) {
				return id
			}
		}
	}
	return ""
}
