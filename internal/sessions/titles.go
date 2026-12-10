package sessions

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/rs/zerolog/log"
	"golang.org/x/text/unicode/norm"

	"github.com/nickheyer/icebath/v2/internal/auxiliary"
	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/internal/tools/redact"
	"github.com/nickheyer/icebath/v2/internal/transport"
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
	titleWords = 12
	// Han, kana and Hangul have no spaces between words, so a reply in them is told by its characters: past titleCJK with sentence
	// punctuation, and past titleCJKRun with none
	titleCJK       = 20
	titleCJKRun    = 40
	titleMaxTokens = 512
	pasteLabel     = "\n\nPasted content:\n"
)

// Helper task that titles sessions, and the settings it keeps besides those of every task
const (
	TitleTask     = "title_generation"
	TitleEnabled  = "enabled"
	TitleUpgrade  = "model_upgrade_enabled"
	TitleRetitle  = "retitle"
	TitleHelper   = "use_helper_model"
	TitleLanguage = "language"
)

var (
	// C0 and C1 control characters and DEL. Tab, line ends and the next line character stay for strs.Line to make spaces
	titleControl = regexp.MustCompile(`[\x00-\x08\x0b\x0c\x0e-\x1f\x{7f}-\x{84}\x{86}-\x{9f}]`)
	// Characters that show as nothing or change how the text around them shows: format characters, bidirectional marks, zero width
	// characters and tag characters among them, line and paragraph separators, the object replacement character, blank fillers and
	// variation selectors
	titleInvisible = regexp.MustCompile(`[\p{Cf}\x{034f}\x{115f}\x{1160}\x{17b4}\x{17b5}\x{180b}-\x{180f}\x{2028}\x{2029}\x{2800}\x{3164}` +
		`\x{fe00}-\x{fe0f}\x{ffa0}\x{fffc}\x{e0000}-\x{e007f}\x{e0100}-\x{e01ef}]`)
	numberedTitle = regexp.MustCompile(`^(.*?) #(\d+)$`)
	// A path runs to the first character of any script that is white space
	attachmentRef = regexp.MustCompile(`@(?:file|folder):[^\s\v\x{1c}-\x{1f}\x{85}\p{Z}]+`)
	contextFooter = regexp.MustCompile(`(?s)\n+--- (?:Context Warnings|Attached Context) ---\n.*`)
	// @file: and @folder: references, quoted or bare, with a line range, not after a letter or digit of any script, an underscore or a slash
	contextReference = regexp.MustCompile("(^|[^\\p{L}\\p{N}_/])@(?:file|folder):(?:(?:`[^`\\n]+`|\"[^\"\\n]+\"|'[^'\\n]+')(?::\\d+(?:-\\d+)?)?|" +
		"[^\\s\\v\\x{1c}-\\x{1f}\\x{85}\\p{Z}]+)")
	fencedTitle = regexp.MustCompile("(?s)^```(?:json)?\\s*(.*?)\\s*```$")
	looseTitle  = regexp.MustCompile(`"title"\s*:\s*"((?:[^"\\]|\\.)*)"`)
	// What a title is compared without at its ends: anything but a letter or a digit of any script
	titleEdge = regexp.MustCompile(`^[^\p{L}\p{N}]+|[^\p{L}\p{N}]+$`)
	// Sentence punctuation once fullwidth marks are folded to ASCII: the ideographic full stop, ! ? and the comma, and a full stop that ends
	// a sentence, so Node.js has none. The enumeration comma and a colon are title shapes
	sentenceMark = regexp.MustCompile(`[\x{3002}!?,]|\.(?:[\s\v\x{1c}-\x{1f}\x{85}\p{Z}]|$)`)
	// Markdown links and images, of which a title keeps the label
	titleLink = regexp.MustCompile(`!?\[([^\[\]\n]*)\]\([^()\s]*(?:\s+"[^"\n]*")?\)`)
	// What a chat app reads in angle brackets as a mention, a call of a channel or of everyone, or a link, of which a title keeps the label
	// a | gives it: <@123>, <!here>, <#general>, <https://example.com|text>
	chatToken = regexp.MustCompile(`<(?:[@#!][^<>|\s]*|[A-Za-z][A-Za-z0-9+.-]*:[^<>|\s]*)(?:\|([^<>]*))?>`)
	// Marks a title starts with, such as the warning and check marks icebath starts its own notices with, with the joiners, keycaps,
	// selectors and skin tones of an emoji
	leadingMarks = regexp.MustCompile(`^[\p{So}\x{2190}-\x{21ff}\x{22ef}\x{200d}\x{20e3}\x{fe00}-\x{fe0f}\x{1f3fb}-\x{1f3ff}\s]+`)
)

// Blocks of Han, its extensions included, kana, Hangul syllables and the CJK punctuation, fullwidth and halfwidth forms a reply in them is
// written with
var titleCJKBlocks = [][2]rune{{0x3000, 0x303f}, {0x3040, 0x30ff}, {0x3400, 0x4dbf}, {0x4e00, 0x9fff}, {0xac00, 0xd7af}, {0xff01, 0xff9f},
	{0x20000, 0x3134f}}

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
			{Key: TitleHelper, Title: "Helper model", About: "Write titles with the session provider's helper model instead of the " +
				"session's model.", Help: "The helper model is the cheapest model the provider lists that calls tools.", Default: false,
				Advanced: true},
		},
	}}
}

// Title as a session keeps it: control and invisible characters dropped, the values held for any profile and every secret masked,
// whitespace collapsed. Empty clears the title
func SanitizeTitle(title string) (string, error) {
	title = titleText(title)
	if n := utf8.RuneCountInString(title); n > MaxTitle {
		return "", fmt.Errorf("A title can be at most %s, and this one has %s.", strs.Counted(MaxTitle, "characters"), strs.Number(float64(n)))
	}
	return title, nil
}

// Text as a title shows it: bytes that are no UTF-8 one replacement character each, control and invisible characters dropped, so no
// secret split by one escapes the masking that follows, the values held for any profile and every secret masked whatever a profile says,
// the credentials of addresses included, and whitespace collapsed
func titleText(text string) string {
	text = strings.ToValidUTF8(text, "�")
	text = titleInvisible.ReplaceAllString(titleControl.ReplaceAllString(text, ""), "")
	return strs.Line(redact.Text("", text, redact.Mode{Force: true, URLs: true, Phones: true}))
}

// plainTitle returns a title made from what a model, a goal or a message wrote with nothing a chat app could show as icebath's own words:
// control and invisible characters dropped first, so none hides what follows, a Markdown link or image as its label, the mentions, calls
// of everyone and links a chat app reads in angle brackets dropped or as their label, and no mark at its start, such as those icebath
// starts its own notices with
func plainTitle(title string) string {
	title = titleInvisible.ReplaceAllString(titleControl.ReplaceAllString(title, ""), "")
	title = chatToken.ReplaceAllString(titleLink.ReplaceAllString(title, "$1"), "$1")
	return strs.Line(leadingMarks.ReplaceAllString(strs.Line(title), ""))
}

// ShownTitle returns a name made from what someone wrote, such as the name of a chat app's thread started by a message, as a title shows
// it: control and invisible characters dropped, the values held for any profile and every secret masked, and nothing a chat app could
// show as icebath's own words. It is not cut to any length
func ShownTitle(text string) string {
	return plainTitle(titleText(text))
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
		return strs.Fit(message, titleInput, "...")
	}
	message = strings.TrimSpace(contextFooter.ReplaceAllString(message, ""))
	if strings.TrimSpace(attachmentRef.ReplaceAllString(message, "")) == "" {
		return strs.Fit(preview, titleInput, "...")
	}
	budget := min(utf8.RuneCountInString(message), titleInput/2)
	rest := titleInput - budget - utf8.RuneCountInString(pasteLabel)
	if rest <= 0 {
		return strs.Fit(message, titleInput, "...")
	}
	return strs.Fit(message, budget, "...") + pasteLabel + strs.Fit(preview, rest, "...")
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
		if candidate = plainTitle(candidate); !titleWorthy(candidate) {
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
	return titleText(openingWords(session.GetPreview()))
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
	text = plainTitle(contextReference.ReplaceAllString(text, "$1"))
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

// Title of a JSON reply, strictly parsed then by its field alone, false when it holds none. The field is title exactly, in that case
func jsonTitle(raw string) (string, bool) {
	var parsed map[string]any
	if json.Unmarshal([]byte(raw), &parsed) == nil {
		if title, ok := parsed["title"].(string); ok {
			return strings.TrimSpace(title), true
		}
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
			raw = strings.TrimSpace(transport.StripReasoning(raw))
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

// Title a model wrote as JSON in its reasoning alone, leaving its reply empty. Reasoning in words never titles a session
func reasoningTitle(reasoning string) string {
	if reasoning = strings.TrimSpace(reasoning); reasoning == "" {
		return ""
	}
	title, _ := jsonTitle(reasoning)
	return title
}

// cleanTitle returns the model's title tidied and whole: UTF-8 the model's bytes went through a code page for restored, then each
// character of the source the model spelled out byte by byte, whitespace collapsed, nothing a chat app could show as icebath's own words,
// quotes, a Title: prefix and trailing punctuation dropped. False when the spelled bytes leave residue the user never typed, so the title
// made from the user's own words stays. source is the text the title was made from, and without one nothing is spelled back
func cleanTitle(text, source string) (string, bool) {
	var typed map[rune]bool
	if source != "" {
		typed = typedRunes(source)
	}
	text = repairMojibake(text, typed)
	if typed != nil {
		repaired, ok := repairSpelled(text, typed)
		if !ok {
			log.Debug().Msg("A title the model wrote with damaged bytes was left out")
			return "", false
		}
		text = repaired
	}
	// A mark is looked for again once the quotes and the prefix around the title are gone, so neither hides one
	return plainTitle(strings.TrimRight(dropTitlePrefix(strings.TrimSpace(strings.Trim(plainTitle(text), `"'`))), ".!,;:")), true
}

func titleEdges(title string) string {
	return strings.ToLower(titleEdge.ReplaceAllString(strings.TrimSpace(title), ""))
}

// Provisional reports whether the title is the one the title model gives a bare greeting, which the session keeps at derived authority
// until a message with a subject replaces it
func Provisional(title string) bool {
	return slices.Contains(greetings, titleEdges(title))
}

// SubagentTitle returns the title of a subagent's session made from its goal with no model call, as subagents start in bulk: Subagent:
// and the goal's instant title, otherwise its opening words, short enough that a number after it still fits. Empty for a goal that can't
// be titled
func SubagentTitle(goal string) string {
	if !Titleable(goal) {
		return ""
	}
	derived := cmp.Or(DeriveTitle(goal, ""), openingWords(goal))
	if derived == "" {
		return ""
	}
	return FitTitle("Subagent: " + derived)
}

// Characters of Han, kana and Hangul in the text once it is composed, as decomposed Hangul is conjoining jamo outside the syllables
func cjkCount(text string) int {
	n := 0
	for _, r := range norm.NFC.String(text) {
		if slices.ContainsFunc(titleCJKBlocks, func(block [2]rune) bool { return block[0] <= r && r <= block[1] }) {
			n++
		}
	}
	return n
}

// answerShaped reports whether the model answered the message instead of titling it. A title is a few words and a reply is a sentence:
// more than titleWords words, or for Han, kana and Hangul, which word counts can't see, more than titleCJKRun characters, or more than
// titleCJK with sentence punctuation. The text is judged in its compatibility form, so decomposed Hangul and fullwidth punctuation read
// as their plain forms
func answerShaped(title string) bool {
	text := norm.NFKC.String(title)
	if len(strings.FieldsFunc(text, splitsWords)) > titleWords {
		return true
	}
	n := cjkCount(title)
	return n > titleCJKRun || n > titleCJK && sentenceMark.MatchString(text)
}

// Whether a character separates words as a split on blank space does, the separators of files, groups, records and units included
func splitsWords(r rune) bool {
	return unicode.IsSpace(r) || r >= 0x1c && r <= 0x1f
}

// What asks for a title
type TitleRequest struct {
	// Message the user sent and the start of what they pasted with it
	Message, Preview string
	// Model that writes the title instead of the task's model, such as the session provider's helper model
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
	// The answer comes as the model wrote it and is read here, so a reply in words that ignored the format still titles the session, and
	// a reply cut at the cap leaves the title as it is
	answer, err := aux.Ask(ctx, auxiliary.Request{
		Task:      TitleTask,
		Messages:  auxiliary.Prompt(titlePrompt(aux.Config.GetString(task.Key(TitleLanguage))), snippet),
		Model:     request.Model,
		MaxTokens: titleMaxTokens,
		Reasoning: new("none"),
		Format: &provider.Format{Name: "session_title", Strict: true, Schema: map[string]any{
			"type": "object", "properties": map[string]any{"title": map[string]any{"type": "string"}}, "required": []string{"title"}, "additionalProperties": false,
		}},
		Raw: true,
	})
	if err != nil {
		return "", "", err
	}
	raw := cmp.Or(replyTitle(answer.Text), reasoningTitle(answer.Reasoning))
	title, ok := cleanTitle(raw, snippet)
	if !ok || title == "" {
		if answer.Finish == "length" {
			log.Warn().Msg("Title generation reached its output cap before the model gave a usable title")
		}
		return "", "", nil
	}
	// A reply that answers the message is measured as the model wrote it, so a long prefix can't hide the answer behind it
	switch {
	case answerShaped(strs.Line(raw)), utf8.RuneCountInString(title) > MaxTitle, slices.Contains(echoes, titleEdges(title)):
		return "", "", nil
	case Provisional(title):
		return title, TitleDerived, nil
	}
	return title, TitleLLM, nil
}
