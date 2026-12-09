package gateway

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	gatewayconfig "github.com/nickheyer/icebath/v2/internal/gateway/config"
	"github.com/nickheyer/icebath/v2/internal/runner"
	"github.com/nickheyer/icebath/v2/internal/terminal"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/lang"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// A send the app refused for good, such as to a chat that is gone or by a bot the user blocked: trying it again changes nothing
type Refusal struct {
	Err error
}

func (r *Refusal) Error() string { return r.Err.Error() }

func (r *Refusal) Unwrap() error { return r.Err }

// Marks the failure as permanent, so no later retry happens. Returns nil when err is nil
func Refuse(err error) error {
	if err == nil {
		return nil
	}
	return &Refusal{Err: err}
}

// A file named in a reply for the chat to be sent: MEDIA: and a path or an address, in quotes or backticks when it holds spaces
var mediaTag = regexp.MustCompile("[`\"']?MEDIA:\\s*(?:\"([^\"\\n]+)\"|'([^'\\n]+)'|`([^`\\n]+)`|(\\S+))[`\"']?")

// Marks in a reply that say its audio files are to be heard as voice messages, and that its images go as documents, which an app sends
// as they are rather than shrunk
const (
	asVoice    = "[[audio_as_voice]]"
	asDocument = "[[as_document]]"
)

// Characters at the end of an unquoted path that belong to the surrounding sentence rather than to the path
const trailing = ".,;:!?)]}>*_"

// Replaces each file reference a reply makes for the user with the text from replace. Replace gets the MEDIA: tag as written, the path
// or address in the tag, and that path without trailing sentence punctuation. The trimmed path equals the full path when the tag quotes
// the path or the path ends without punctuation
func MediaTags(markdown string, replace func(tag, named, cut string) string) string {
	return mediaTag.ReplaceAllStringFunc(markdown, func(tag string) string {
		groups := mediaTag.FindStringSubmatch(tag)
		inQuotes := strs.Filled(groups[1], groups[2], groups[3])
		named := strings.TrimSpace(strs.Filled(inQuotes, groups[4]))
		cut := named
		if short := strings.TrimRight(named, trailing); inQuotes == "" && short != "" {
			cut = short
		}
		return replace(tag, named, cut)
	})
}

// Kinds of file by the end of their names
var kinds = map[string]string{
	".png": Image, ".jpg": Image, ".jpeg": Image, ".webp": Image, ".bmp": Image, ".heic": Image, ".avif": Image, ".tiff": Image,
	".gif": Animation,
	".mp3": Audio, ".wav": Audio, ".m4a": Audio, ".flac": Audio, ".aac": Audio, ".ogg": Audio, ".opus": Audio, ".oga": Audio,
	".mp4": Video, ".mov": Video, ".webm": Video, ".mkv": Video, ".avi": Video, ".m4v": Video,
}

// File kind for the name, by its extension, or Document for any other extension
func KindOf(name string) string {
	if kind, ok := kinds[strings.ToLower(filepath.Ext(name))]; ok {
		return kind
	}
	return Document
}

// Splits a reply into its text and the files it names for the chat. Each MEDIA: tag leaves the text and its file is checked. A file that
// is missing, blocked by the profile guards or not allowed in a chat (files.go) is replaced by a line explaining why. Each file goes once,
// even when the reply mentions it several times
func (g *Gateway) media(cfg *config.Config, markdown string) (string, []File) {
	voiced, whole := strings.Contains(markdown, asVoice), strings.Contains(markdown, asDocument)
	markdown = strings.NewReplacer(asVoice, "", asDocument, "").Replace(markdown)
	var files []File
	var problems []string
	// Files keyed by resolved link target or by address, and the notes for files that cannot go, each recorded once
	seen := map[string]bool{}
	add := func(file File, key string) {
		if seen[key] {
			return
		}
		seen[key] = true
		switch {
		case voiced && file.Kind == Audio:
			file.Kind = Voice
		case whole && (file.Kind == Image || file.Kind == Animation):
			file.Kind = Document
		}
		files = append(files, file)
	}
	refuse := func(line string) {
		if !slices.Contains(problems, line) {
			problems = append(problems, line)
		}
	}
	text := MediaTags(markdown, func(_, named, cut string) string {
		if parsed, err := url.Parse(named); err == nil && (parsed.Scheme == "http" || parsed.Scheme == "https") && parsed.Host != "" {
			add(File{Kind: KindOf(parsed.Path), Name: filepath.Base(parsed.Path), URL: named}, named)
			return ""
		}
		path := fsx.ExpandHome(named)
		// An unquoted path may absorb sentence punctuation, which is dropped unless a file with that exact name exists
		if short := fsx.ExpandHome(cut); cut != named && !fsx.IsFile(path) && fsx.IsFile(short) {
			path = short
		}
		switch refusal := g.unreadable(cfg, path); {
		case !filepath.IsAbs(path):
			refuse(fmt.Sprintf("%s was not sent: files sent to a chat need an absolute path.", named))
		case !fsx.IsFile(path):
			refuse(fmt.Sprintf("%s was not sent: there is no such file.", named))
		case refusal != "":
			refuse(fmt.Sprintf("%s was not sent: %s", named, refusal))
		default:
			if refusal = g.barred(cfg, path); refusal != "" {
				refuse(fmt.Sprintf("%s was not sent: %s", named, refusal))
				break
			}
			file := File{Kind: KindOf(path), Name: called(path), Path: path}
			if info, err := os.Stat(path); err == nil {
				file.Size = info.Size()
			}
			add(file, fsx.Resolved(path))
		}
		return ""
	})
	text = strings.TrimSpace(blank.ReplaceAllString(text, "\n\n"))
	if len(problems) > 0 {
		text = strings.TrimSpace(text + "\n\n" + strings.Join(problems, "\n"))
	}
	return text, files
}

// Text for a reply still being written, without the files it names. When the profile runs commands in a sandbox, file paths in the
// reply point into the sandbox, and those files are available only after the reply is complete (sandbox.go), so the draft omits the
// files
func (g *Gateway) draft(cfg *config.Config, markdown string) string {
	if g.terminal == nil || !g.terminal.Sandboxed(cfg) {
		text, _ := g.media(cfg, markdown)
		return text
	}
	text := mediaTag.ReplaceAllString(strings.NewReplacer(asVoice, "", asDocument, "").Replace(markdown), "")
	return strings.TrimSpace(blank.ReplaceAllString(text, "\n\n"))
}

// Three line ends or more in a row, which taking a tag out of a reply leaves behind
var blank = regexp.MustCompile(`\n{3,}`)

// The reason the profile may not read a file to send it to a chat, empty when reading is allowed
func (g *Gateway) unreadable(cfg *config.Config, path string) string {
	if g.guard == nil {
		return ""
	}
	return g.guard.Unreadable(cfg, path)
}

// Posts a reply in the chat in the app format. The text is split into as many messages as the app limit requires, and the first message
// answers the given message. Each file the reply names follows. Silent when quiet is true
func (g *Gateway) post(ctx context.Context, link *Link, chat Chat, markdown, reply string, quiet bool, spoken ...File) (Sent, error) {
	sent, _, err := g.posts(ctx, link, chat, markdown, sending{reply: reply, quiet: quiet}, spoken...)
	return sent, err
}

// Options for a post: the message it answers, whether it is silent, its role in the session work, whether only one user sees it and
// who that user is when it does not answer a command, and the progress an earlier attempt at the same post made
type sending struct {
	reply   string
	quiet   bool
	role    string
	private bool
	to      Person
	from    progress
}

// Progress in posting a session message: the voice messages, text parts and file messages that reached the chat or were reported as
// refused, with files grouped the way Platform.bundles groups them, whether the app showed the full text as Markdown, and the thread
// that the post started
type progress struct {
	Message int64 `json:"message"`
	Voice   int   `json:"voice,omitempty"`
	Parts   int   `json:"parts,omitempty"`
	Files   int   `json:"files,omitempty"`
	// Files of the next group that went one at a time after the app refused them together
	Singles int    `json:"singles,omitempty"`
	Rich    bool   `json:"rich,omitempty"`
	Thread  string `json:"thread,omitempty"`
	// Text posted above and below the message text, for example the model thinking and the line naming the answering model
	Above string `json:"above,omitempty"`
	Below string `json:"below,omitempty"`
	// Checked copies of the local files the post sends, by the path the reply gave, which a later attempt sends instead of making new
	// copies
	Copies map[string]string `json:"copies,omitempty"`
}

// Posts the Markdown like post, with each message marked by its role in the session work: the answer, text written on the way to an
// answer, or a notice next to the reply, and with mentions for the people the text calls. Parts that reached the chat in an earlier
// attempt are skipped, and the function returns the progress from this attempt, so a post that fails partway resumes later where it
// stopped. Messages after the first quote the answered message as the app quoting setting says, and a post that starts a thread, for
// example in a forum, continues in that thread. Each local file goes as the checked copy of its bytes (sealFiles), never the file
// itself. The copies are deleted once the post succeeds or fails permanently, and a post resumed from an earlier attempt keeps them for
// its next attempt
func (g *Gateway) posts(ctx context.Context, link *Link, chat Chat, markdown string, how sending, spoken ...File) (Sent, progress, error) {
	// What the chat is sent has every secret in it masked, as all text a chat is sent has, before the app's markup could hide one
	text, named := g.media(link.Config, terminal.RedactChat(link.Config, markdown))
	// The chat records the files as they were before any of their bytes were read for sending
	before := sentFilesOf(link.Config, named)
	sealed := g.sealFiles(link.Config, named, how.from.Copies)
	how.from.Copies = sealed.copies
	sent, made, err := g.postSealed(ctx, link, chat, text, named, sealed, before, how, spoken...)
	var refusal *Refusal
	keep := err != nil && !errors.As(err, &refusal) && how.from.Message != 0
	g.unseal(link.Config, sealed, keep)
	if !keep {
		made.Copies = nil
	}
	return sent, made, err
}

// Posts reply text and files like posts, sending the files that sealFiles prepared
func (g *Gateway) postSealed(ctx context.Context, link *Link, chat Chat, text string, named []File, sealed sealedFiles, before sentFiles,
	how sending, spoken ...File) (Sent, progress, error) {
	made := how.from
	conn, err := link.connection()
	if err != nil {
		return Sent{}, made, err
	}
	// The chat recorded by its routes. The routes learn which files the chat received
	place := chat
	if made.Thread != "" && chat.Thread == "" {
		chat.Thread = made.Thread
	}
	// Voice messages go out in the format the app plays as voice messages, and a reply read aloud is always a voice message, regardless
	// of its recording format
	spoken, drop := g.voiceNotes(ctx, link, spoken, true)
	defer drop()
	files, drop := g.voiceNotes(ctx, link, sealed.files, false)
	defer drop()
	parts := link.split(text)
	calls := g.calls(ctx, link, chat, text)
	mode := link.Config.GetString(gatewayconfig.ReplyMode(link.Platform.Name))
	quoted := made.Voice > 0 || made.Parts > 0 || made.Rich
	// The message answered, for the first message posted and, where the profile has every message quote it, for each
	quote := func() string {
		if how.reply == "" || mode == gatewayconfig.QuoteOff || quoted && mode != gatewayconfig.QuoteAll {
			return ""
		}
		quoted = true
		return how.reply
	}
	var sent Sent
	send := func(out Outgoing) error {
		out.Silent, out.Role, out.Private, out.To = how.quiet, how.role, how.private, how.to
		posted, err := conn.Send(ctx, chat, out)
		if err != nil {
			return link.sayErr(err)
		}
		sent.IDs = append(sent.IDs, posted.IDs...)
		if posted.Thread != "" && chat.Thread == "" {
			chat.Thread, made.Thread = posted.Thread, posted.Thread
		}
		return nil
	}
	// A reply read aloud goes as the voice message with its text beside it where the text is one message nothing of which was posted
	// yet, which an app with captions shows as one. A longer reply is heard first and read after
	if len(spoken) > 0 {
		was := quoted
		lead := Outgoing{Files: spoken[:1], Reply: quote()}
		if len(parts) == 1 && made.Parts == 0 {
			lead.Text, lead.Mentions = parts[0], within(calls, parts[0])
			if made.Voice > 0 {
				made.Parts = 1
			}
			parts = nil
		}
		for i, file := range spoken {
			if i < made.Voice {
				continue
			}
			out := Outgoing{Files: []File{file}, Reply: quote()}
			if i == 0 {
				out = lead
			}
			if err := send(out); err != nil {
				// The reply still goes as text when its voice message was not taken
				link.Log().Warn().Str("chat", chat.ID).Err(err).Msg("A reply read aloud could not be posted as a voice message")
				if i == 0 {
					// The text that goes instead quotes the message answered as the voice message would have
					quoted = was
					if lead.Text != "" {
						parts = []string{lead.Text}
					}
				}
				break
			}
			if made.Voice = i + 1; i == 0 && lead.Text != "" {
				made.Parts = 1
			}
		}
	}
	// An app that renders Markdown itself receives the whole reply in one piece when its own markup would lose part of the formatting and
	// no part of the text was posted yet
	if richer, ok := conn.(Richer); ok && len(parts) > 0 {
		switch {
		case made.Rich:
			parts = nil
		case made.Parts == 0:
			was := quoted
			posted, done, err := richer.Rich(ctx, chat, "", text, Outgoing{Reply: quote(), Silent: how.quiet, Role: how.role,
				Private: how.private, To: how.to, Mentions: calls})
			switch {
			case done && err != nil:
				// The app result for the reply is unknown, so the send fails and is retried later instead of posting twice
				return sent, made, link.sayErr(err)
			case done:
				sent.IDs, parts, made.Rich = append(sent.IDs, posted.IDs...), nil, true
				if posted.Thread != "" && chat.Thread == "" {
					chat.Thread, made.Thread = posted.Thread, posted.Thread
				}
			default:
				// The parts that go instead quote the message answered as the whole would have
				quoted = was
				if err != nil {
					link.Log().Debug().Str("chat", chat.ID).Err(link.sayErr(err)).
						Msg("A reply could not be shown as Markdown, so it goes in the app's own markup")
				}
			}
		}
	}
	for i, part := range parts {
		if i < made.Parts {
			continue
		}
		if err := send(Outgoing{Text: part, Reply: quote(), Mentions: within(calls, part)}); err != nil {
			return sent, made, err
		}
		made.Parts = i + 1
	}
	var failed []error
	// When the app refuses a file, the post recipients get a notice with the file location, sent as silently as the post. The remaining
	// files still go
	refused := func(file File, err error) {
		failed = append(failed, fmt.Errorf("%s could not be sent: %w", file.Name, err))
		// What the app said of the failure may quote a secret, such as an address with a token in it, which is masked
		said := fmt.Sprintf("%s could not be sent here: %s", whence(file, files, named), strs.Full(err.Error()))
		notice := Outgoing{Text: link.Platform.render(terminal.RedactChat(link.Config, said)), Silent: how.quiet, Private: how.private, To: how.to}
		if _, err := conn.Send(ctx, chat, notice); err != nil {
			link.Log().Warn().Str("chat", chat.ID).Err(link.sayErr(err)).Msg("A chat was not notified about a reply file that failed to send")
		}
	}
	// Files that reached the chat, in the form the reply named them
	var delivered []File
	// The files of a reply each wait the one pause drawn for it, which nothing else posted waits
	var wait time.Duration
	if len(files) > 0 && (how.role == Answer || how.role == Interim) {
		wait = link.pace()
	}
	// Sends one message of files after the pause. Only the end of the context stops it: a file the app refused is told in the chat and
	// the rest still go
	group := func(bundle []File) error {
		// The pause before a group the app refused stands for the pause before the first of its files sent alone
		due := true
		if made.Singles == 0 {
			if err := paced(ctx, wait); err != nil {
				return err
			}
			due = false
			err := send(Outgoing{Files: bundle, Reply: quote()})
			switch {
			case err == nil:
				delivered = append(delivered, reachedOf(bundle, files, named)...)
				return nil
			case ctx.Err() != nil:
				return ctx.Err()
			case len(bundle) == 1:
				refused(bundle[0], err)
				return nil
			}
		}
		// Images the app would not take together go one at a time, so one it refuses keeps none of the others back
		for j := made.Singles; j < len(bundle); j++ {
			if due {
				if err := paced(ctx, wait); err != nil {
					return err
				}
			}
			due = true
			file := bundle[j]
			if err := send(Outgoing{Files: []File{file}, Reply: quote()}); err != nil {
				if ctx.Err() != nil {
					return ctx.Err()
				}
				refused(file, err)
			} else {
				delivered = append(delivered, reachedOf([]File{file}, files, named)...)
			}
			made.Singles = j + 1
		}
		return nil
	}
	var stopped error
	for i, bundle := range link.Platform.bundles(files) {
		if i < made.Files {
			continue
		}
		// A file withheld while its copy was made goes in a separate message, which explains the reason instead of carrying the file
		if why, ok := sealed.withheld[bundle[0].Path]; ok && len(bundle) == 1 {
			refused(bundle[0], Refuse(errors.New(why)))
			made.Files, made.Singles = i+1, 0
			continue
		}
		if stopped = group(bundle); stopped != nil {
			break
		}
		made.Files, made.Singles = i+1, 0
	}
	sent.Thread = made.Thread
	if stopped == nil && len(sent.IDs) == 0 && len(failed) > 0 {
		return sent, made, errors.Join(failed...)
	}
	// The chat now has the files, so a later answer there that names one of them without a tag does not send it again while the file is
	// unchanged, also when the context ended before the rest went. A file only one user received does not count as received by the chat
	if !how.private {
		g.remember(context.WithoutCancel(ctx), link, place, before.reached(delivered))
	}
	return sent, made, stopped
}

// A code fence opening at the start of a line, and the text after the fence
var fence = regexp.MustCompile("(?m)^(```+|~~~+)([^\\n`]*)$")

// split returns the Markdown in parts that each fit one of the app's messages for the profile. When there are several, each part ends with
// its position, such as (2/3), so a reader knows more parts belong to it. Room for that is made before the text is split again, and a
// part that ends a block of code has the position on its own line, where it can't break the fence.
func (l *Link) split(markdown string) []string {
	limit, render, measure := l.Platform.limit(l.Config), l.Platform.render, l.Platform.measure
	parts := Split(markdown, limit, render, measure)
	if len(parts) < 2 {
		return parts
	}
	if limit > 0 {
		widest := fmt.Sprintf("\n(%d/%d)", 10*len(parts), 10*len(parts))
		parts = Split(markdown, max(limit-measure(render(widest)), 1), render, measure)
	}
	for i, part := range parts {
		place := fmt.Sprintf("(%d/%d)", i+1, len(parts))
		if strings.HasSuffix(part, "```") || strings.HasSuffix(part, "~~~") {
			parts[i] = part + "\n" + place
		} else {
			parts[i] = part + " " + place
		}
	}
	return parts
}

// Split cuts Markdown into parts that each fit the limit once rendered the way the app shows them, measured by measure, and returns them
// rendered. No character is lost: each cut falls at a blank line where one is near, otherwise at the end of a line, otherwise at a space,
// and a block of code cut in two is closed in the part it starts in and opened again in the next. No limit, or text within it, gives the
// text rendered whole. Empty text gives nothing.
func Split(markdown string, limit int, render func(string) string, measure func(string) int) []string {
	parts := pieces(markdown, limit, render, measure)
	for i, part := range parts {
		parts[i] = render(part)
	}
	return parts
}

// pieces cuts Markdown the way Split does and returns the parts as Markdown, before they are rendered.
func pieces(markdown string, limit int, render func(string) string, measure func(string) int) []string {
	markdown = strings.TrimSpace(markdown)
	if markdown == "" {
		return nil
	}
	fits := func(part string) bool { return limit <= 0 || measure(render(part)) <= limit }
	var out []string
	carry := ""
	for rest := []rune(markdown); len(rest) > 0; {
		whole := carry + string(rest)
		if fits(whole) {
			out = append(out, whole)
			break
		}
		// The longest start of what is left that fits, found by halving, with the fence that closes a block of code it ends inside
		low, high := 1, len(rest)
		for low < high {
			middle := (low + high + 1) / 2
			if fits(closing(carry + string(rest[:middle]))) {
				low = middle
			} else {
				high = middle - 1
			}
		}
		cut := boundary(rest, low)
		part := carry + strings.TrimRight(string(rest[:cut]), " \n")
		rest = []rune(strings.TrimLeft(string(rest[cut:]), "\n"))
		carry = ""
		if open := opened(part); open != "" {
			carry = open + "\n"
		}
		out = append(out, closing(part))
	}
	return out
}

// The text with a closing fence added when it ends inside a code block, unchanged when it ends outside one
func closing(text string) string {
	if open := opened(text); open != "" {
		return text + "\n" + fenceOf(open)
	}
	return text
}

// Where to cut within the first so many characters: after the last blank line in their second half, otherwise after the last line end
// there, otherwise after the last space, otherwise right at the limit
func boundary(text []rune, most int) int {
	if most >= len(text) {
		return len(text)
	}
	head := string(text[:most])
	least := len([]rune(head)) / 2
	for _, mark := range []string{"\n\n", "\n", " "} {
		if at := strings.LastIndex(head, mark); at >= 0 {
			if cut := len([]rune(head[:at])) + len([]rune(mark)); cut > least {
				return cut
			}
		}
	}
	return max(most, 1)
}

// The opening fence line of the code block the text ends inside, including any text after the fence. Empty when the text ends outside
// a code block
func opened(text string) string {
	open := ""
	for _, match := range fence.FindAllStringSubmatch(text, -1) {
		switch {
		case open == "":
			open = match[0]
		case strings.TrimSpace(match[2]) == "" && strings.HasPrefix(match[1], fenceOf(open)):
			open = ""
		}
	}
	return open
}

// The run of marks a fence line starts with
func fenceOf(line string) string {
	return fence.FindStringSubmatch(line)[1]
}

// The apps the profile has turned on and set up are places results are delivered to: the app alone for its home chat, or the app, a colon
// and a chat, with a thread after another colon where the app has them
func (g *Gateway) Targets(cfg *config.Config) []runner.Target {
	var out []runner.Target
	for _, platform := range g.Platforms(cfg) {
		if !Wanted(cfg, platform) {
			continue
		}
		out = append(out, runner.Target{
			Kind:  platform.Name,
			Title: platform.Title,
			About: "A message in a " + platform.Title + " chat, or in the home chat when no chat is given",
			Deliver: func(ctx context.Context, cfg *config.Config, rest string, delivery runner.Delivery) error {
				return g.Deliver(ctx, cfg, platform.Name, rest, delivery)
			},
			Check: func(cfg *config.Config, rest string) error {
				_, err := g.address(cfg, platform, rest)
				return err
			},
		})
	}
	return out
}

// The chat an app address points to: the home chat when the address is empty, otherwise the chat with the thread after its colon
func (g *Gateway) address(cfg *config.Config, platform Platform, rest string) (Chat, error) {
	rest = strings.TrimSpace(rest)
	if rest == "" {
		if rest = strings.TrimSpace(cfg.GetString(gatewayconfig.Home(platform.Name))); rest == "" {
			return Chat{}, fmt.Errorf("%s has no home chat for deliveries. Set Home chat in /settings chat apps, or address a chat as %s:<chat>.",
				platform.Title, platform.Name)
		}
	}
	if platform.Address != nil {
		return platform.Address(rest), nil
	}
	chat, thread, _ := strings.Cut(rest, ":")
	return Chat{ID: strings.TrimSpace(chat), Thread: strings.TrimSpace(thread)}, nil
}

// Posts a run result in the chat the address gives on the profile app, under a heading that describes the run
func (g *Gateway) Deliver(ctx context.Context, cfg *config.Config, name, rest string, delivery runner.Delivery) error {
	platform, ok := g.Platform(cfg, name)
	if !ok {
		return runner.Permanent(fmt.Errorf("There is no chat app named %s.", name))
	}
	chat, err := g.address(cfg, platform, rest)
	if err != nil {
		return runner.Permanent(err)
	}
	link, ok := g.linked(cfg.Profile(), platform.Name)
	if !ok {
		return fmt.Errorf("%s is not connected in this icebath, so nothing was posted there.", platform.Title)
	}
	if chat, err = g.named(ctx, link, chat); err != nil {
		var refused *Refusal
		if errors.As(err, &refused) {
			return runner.Permanent(err)
		}
		return err
	}
	// The post uses the destination chat language
	ctx = lang.With(ctx, g.chatLanguage(ctx, link, chat))
	// File paths in the run output point into the sandbox the run used, when the profile runs commands in a sandbox
	text := g.fetched(ctx, cfg, delivery.Session, delivery.Text)
	if heading := delivery.Heading(); heading != "" {
		text = "**" + heading + "**\n\n" + text
	}
	if _, err := g.post(ctx, link, chat, text, "", false); err != nil {
		var refused *Refusal
		if errors.As(err, &refused) {
			return runner.Permanent(err)
		}
		// The runner waits as long as the app asked, for example after a flood wait, before it retries
		if later, ok := errors.AsType[*Later](err); ok {
			return runner.Later(err, time.Until(later.Until))
		}
		return err
	}
	return nil
}

// Posts text in a profile app chat, for a feature that writes there unprompted, for example the agent messaging tool
func (g *Gateway) Say(ctx context.Context, profile, name string, chat Chat, markdown string) (Sent, error) {
	return g.SayFrom(ctx, profile, name, chat, "", markdown)
}

// Posts a line in a profile app chat over the connection in this icebath: the chat the address gives, or the app home chat when the
// address is empty. The error explains why nothing was posted, for example when this icebath has no connection to the app
func (g *Gateway) Tell(ctx context.Context, cfg *config.Config, name, address, text string) error {
	platform, ok := g.Platform(cfg, name)
	if !ok {
		return fmt.Errorf("There is no chat app named %s.", name)
	}
	chat, err := g.address(cfg, platform, address)
	if err != nil {
		return err
	}
	_, err = g.Say(ctx, cfg.Profile(), platform.Name, chat, text)
	return err
}

// Posts text a session wrote in a profile app chat, the way the agent messaging tool does. File paths in the text are paths the agent
// commands see. With a sandbox, they resolve to the profile caches, the folder the sandbox shares with this computer, and the sandbox
// the session runs commands in. Without a session, only the first two apply
func (g *Gateway) SayFrom(ctx context.Context, profile, name string, chat Chat, session, markdown string) (Sent, error) {
	cfg := g.settings(profile)
	platform, ok := g.Platform(cfg, name)
	if !ok {
		return Sent{}, fmt.Errorf("There is no chat app named %s.", name)
	}
	link, ok := g.linked(cfg.Profile(), platform.Name)
	if !ok {
		return Sent{}, fmt.Errorf("%s is not connected in this icebath, so nothing was posted there.", platform.Title)
	}
	chat, err := g.named(ctx, link, chat)
	if err != nil {
		return Sent{}, err
	}
	// The post uses the destination chat language
	ctx = lang.With(ctx, g.chatLanguage(ctx, link, chat))
	return g.post(ctx, link, chat, g.fetched(ctx, cfg, session, markdown), "", false)
}
