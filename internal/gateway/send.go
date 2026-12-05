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

// The failure as one no later try mends, nil for none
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

// What ends a path named bare that is punctuation of the sentence around it rather than part of the path
const trailing = ".,;:!?)]}>*_"

// Puts what replace gives in the place of each file a reply names for the user: it is handed the MEDIA: tag as written, the path or
// address the tag names, and that name without the punctuation of the sentence a bare name may run into, which is the name itself where
// it stood in quotes or backticks or ends in none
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

// Kind of the file of the name, a document when its end tells no other
func KindOf(name string) string {
	if kind, ok := kinds[strings.ToLower(filepath.Ext(name))]; ok {
		return kind
	}
	return Document
}

// Splits a reply into its text and the files it names for the chat: each MEDIA: tag is taken out of the text and its file checked, one
// that is missing, that the profile's guards keep from being read or that may not go to a chat (files.go) left out with a line saying so.
// Each file goes once, however often the reply names it
func (g *Gateway) media(cfg *config.Config, markdown string) (string, []File) {
	voiced, whole := strings.Contains(markdown, asVoice), strings.Contains(markdown, asDocument)
	markdown = strings.NewReplacer(asVoice, "", asDocument, "").Replace(markdown)
	var files []File
	var problems []string
	// Files by where their links lead and addresses as they are, and what is said of those that do not go, each once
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
		// A bare path may run into the punctuation of its sentence, which is dropped unless the file is named so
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

// The text of a reply that is still being written, without the files it names. Where the profile's commands run in a sandbox, a path
// the reply names is one of the sandbox, which is had only once the reply is whole (sandbox.go), so nothing is said of the files yet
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

// Why a file of the profile may not be read to be sent to a chat, empty when it may
func (g *Gateway) unreadable(cfg *config.Config, path string) string {
	if g.guard == nil {
		return ""
	}
	return g.guard.Unreadable(cfg, path)
}

// Posts a reply in the chat as the app shows it: its text in as many messages as the app's limit asks for, the first answering the message
// named, then each file it names. Without a sound when quiet
func (g *Gateway) post(ctx context.Context, link *Link, chat Chat, markdown, reply string, quiet bool, spoken ...File) (Sent, error) {
	sent, _, err := g.posts(ctx, link, chat, markdown, sending{reply: reply, quiet: quiet}, spoken...)
	return sent, err
}

// How a post goes: the message it answers, whether it makes no sound, what it is of the session's doing, whether it goes to one person
// alone and who that is where it answers no command, and how far an earlier try of the same post got
type sending struct {
	reply   string
	quiet   bool
	role    string
	private bool
	to      Person
	from    progress
}

// How far the post of a message of the session got: the voice messages, the parts of its text and the messages of its files that reached
// the chat or were told refused, as Platform.bundles groups the files, whether the app showed the text whole as Markdown, and the thread
// the post started
type progress struct {
	Message int64  `json:"message"`
	Voice   int    `json:"voice,omitempty"`
	Parts   int    `json:"parts,omitempty"`
	Files   int    `json:"files,omitempty"`
	Rich    bool   `json:"rich,omitempty"`
	Thread  string `json:"thread,omitempty"`
	// What the message was posted with above and below its text, such as the model's thinking and the line that says what answered
	Above string `json:"above,omitempty"`
	Below string `json:"below,omitempty"`
	// The copies of the files of this computer the post sends, checked as they were made, by the path of the file the reply named, which a
	// later try sends in place of making them again
	Copies map[string]string `json:"copies,omitempty"`
}

// Posts the Markdown as post does, each message saying what it is of the session's doing: its answer, something written on the way to
// one, or something told beside the reply, and carrying the people its words call. What reached the chat in an earlier try is left out,
// and how far this one got is given back, so a post that fails partway goes on later where it stopped. The messages after the first
// quote the message answered as the app's quoting setting says, and a post that starts a thread, such as one in a forum, goes on in it.
// Each file of this computer goes as the copy of its bytes that was checked (sealFiles), never the file itself. The copies go once the post
// is done or failed for good, and a post an earlier try of which is taken up again keeps them for its next try
func (g *Gateway) posts(ctx context.Context, link *Link, chat Chat, markdown string, how sending, spoken ...File) (Sent, progress, error) {
	text, named := g.media(link.Config, markdown)
	// What the chat is told it has of the files is the files as they were before any of their bytes were read to be sent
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

// Posts the text and the files of a reply as posts does, the files as sealFiles made them
func (g *Gateway) postSealed(ctx context.Context, link *Link, chat Chat, text string, named []File, sealed sealedFiles, before sentFiles,
	how sending, spoken ...File) (Sent, progress, error) {
	made := how.from
	conn, err := link.connection()
	if err != nil {
		return Sent{}, made, err
	}
	// The chat as its routes know it, which are told of the files it was sent
	place := chat
	if made.Thread != "" && chat.Thread == "" {
		chat.Thread = made.Thread
	}
	// The voice messages among what is sent are of the kind the app plays as one, a reply read aloud being one whatever it was read into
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
	// An app that shows Markdown itself takes a reply its own markup would lose some of, whole, when nothing of its text was posted yet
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
				// What the app made of the reply is not known, so the send fails to be tried again later rather than post it twice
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
	// A file the app would not take is said by where it is to those the post goes to, as quietly as the post, the rest still going
	refused := func(file File, err error) {
		failed = append(failed, fmt.Errorf("%s could not be sent: %w", file.Name, err))
		notice := Outgoing{Text: link.Platform.render(fmt.Sprintf("%s could not be sent here: %s", whence(file, files, named),
			strs.Full(err.Error()))), Silent: how.quiet, Private: how.private, To: how.to}
		if _, err := conn.Send(ctx, chat, notice); err != nil {
			link.Log().Warn().Str("chat", chat.ID).Err(link.sayErr(err)).Msg("A chat was not notified about a reply file that failed to send")
		}
	}
	// The files that reached the chat, as the reply named them
	var delivered []File
	for i, bundle := range link.Platform.bundles(files) {
		if i < made.Files {
			continue
		}
		// A file held back as its copy was made goes alone in its message, which tells why in its place
		if why, ok := sealed.withheld[bundle[0].Path]; ok && len(bundle) == 1 {
			refused(bundle[0], Refuse(errors.New(why)))
			made.Files = i + 1
			continue
		}
		switch err := send(Outgoing{Files: bundle, Reply: quote()}); {
		case err == nil:
			delivered = append(delivered, reachedOf(bundle, files, named)...)
		case len(bundle) == 1:
			refused(bundle[0], err)
		default:
			// Images the app would not take together go one at a time, so one it refuses keeps none of the others back
			for _, file := range bundle {
				if err := send(Outgoing{Files: []File{file}, Reply: quote()}); err != nil {
					refused(file, err)
					continue
				}
				delivered = append(delivered, reachedOf([]File{file}, files, named)...)
			}
		}
		made.Files = i + 1
	}
	sent.Thread = made.Thread
	if len(sent.IDs) == 0 && len(failed) > 0 {
		return sent, made, errors.Join(failed...)
	}
	// The chat has the files now, which an answer there that names one bare does not send again while it is as it was. One person alone
	// having them is not the chat
	if !how.private {
		g.remember(ctx, link, place, before.reached(delivered))
	}
	return sent, made, nil
}

// Opening of a fenced block of code at the start of a line, with what follows the fence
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

// The text with the fence that closes the block of code it ends inside, as it is when it ends outside one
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

// The fence that opened a block of code the text ends inside, with what followed it on its line, empty when the text ends outside one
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
		if !g.wanted(cfg, platform) {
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

// The chat an address of the app names: the home chat for none, otherwise the chat with the thread after its colon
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

// Posts the result of a run in the chat the address names on the app of the profile of the settings, under a heading saying what it is of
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
	// What is posted speaks the language of the chat it goes to
	ctx = lang.With(ctx, g.chatLanguage(ctx, link, chat))
	// The files the run names are those of the sandbox it ran in, where the profile's commands run in one
	text := g.fetched(ctx, cfg, delivery.Session, delivery.Text)
	if heading := delivery.Heading(); heading != "" {
		text = "**" + heading + "**\n\n" + text
	}
	if _, err := g.post(ctx, link, chat, text, "", false); err != nil {
		var refused *Refusal
		if errors.As(err, &refused) {
			return runner.Permanent(err)
		}
		// The wait the app asked for, such as a flood wait, is the one the runner takes before it tries again
		if later, ok := errors.AsType[*Later](err); ok {
			return runner.Later(err, time.Until(later.Until))
		}
		return err
	}
	return nil
}

// Posts text in a chat of the profile's app, for a feature that writes there on its own, such as a tool the agent sends messages with
func (g *Gateway) Say(ctx context.Context, profile, name string, chat Chat, markdown string) (Sent, error) {
	return g.SayFrom(ctx, profile, name, chat, "", markdown)
}

// Posts a line in a chat of the app of the profile of the settings through the connection this icebath holds to it: the chat the address
// names, the home chat of the app for none. The error says why nothing was posted, such as no connection to the app being held here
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

// Posts text a session wrote in a chat of the profile's app, as a tool the agent sends messages with does. The files the text names are
// files as the agent's commands see them: where they run in a sandbox, those of the profile's caches, of the folder the sandbox shares
// with this computer, and of the sandbox the session's commands run in, none of the last for no session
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
	// What is posted speaks the language of the chat it goes to
	ctx = lang.With(ctx, g.chatLanguage(ctx, link, chat))
	return g.post(ctx, link, chat, g.fetched(ctx, cfg, session, markdown), "", false)
}
