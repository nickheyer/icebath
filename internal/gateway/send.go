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

// Refusal wraps a permanent send error (such as a deleted chat or blocked bot) that should not be retried.
type Refusal struct {
	Err error
}

func (r *Refusal) Error() string { return r.Err.Error() }

func (r *Refusal) Unwrap() error { return r.Err }

// Refuse marks err as permanent so retries are skipped. Returns nil when err is nil.
func Refuse(err error) error {
	if err == nil {
		return nil
	}
	return &Refusal{Err: err}
}

// mediaTag matches MEDIA: file references, optionally wrapped in quotes or backticks.
var mediaTag = regexp.MustCompile("[`\"']?MEDIA:\\s*(?:\"([^\"\\n]+)\"|'([^'\\n]+)'|`([^`\\n]+)`|(\\S+))[`\"']?")

// Reply directives that send audio files as voice messages or images as uncompressed documents.
const (
	asVoice    = "[[audio_as_voice]]"
	asDocument = "[[as_document]]"
)

// trailing lists sentence punctuation stripped from unquoted MEDIA: paths.
const trailing = ".,;:!?)]}>*_"

// MediaTags replaces each MEDIA: reference in markdown using replace(tag, path, trimmedPath).
// trimmedPath equals path when quoted or when path has no trailing sentence punctuation.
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

// kinds maps lowercase file extensions to gateway attachment kinds.
var kinds = map[string]string{
	".png": Image, ".jpg": Image, ".jpeg": Image, ".webp": Image, ".bmp": Image, ".heic": Image, ".avif": Image, ".tiff": Image,
	".gif": Animation,
	".mp3": Audio, ".wav": Audio, ".m4a": Audio, ".flac": Audio, ".aac": Audio, ".ogg": Audio, ".opus": Audio, ".oga": Audio,
	".mp4": Video, ".mov": Video, ".webm": Video, ".mkv": Video, ".avi": Video, ".m4v": Video,
}

// KindOf returns the attachment kind for name based on its extension, defaulting to Document.
func KindOf(name string) string {
	if kind, ok := kinds[strings.ToLower(filepath.Ext(name))]; ok {
		return kind
	}
	return Document
}

// media extracts deduplicated File attachments from MEDIA: tags in markdown
// and replaces invalid or blocked references with error lines.
func (g *Gateway) media(cfg *config.Config, markdown string) (string, []File) {
	voiced, whole := strings.Contains(markdown, asVoice), strings.Contains(markdown, asDocument)
	markdown = strings.NewReplacer(asVoice, "", asDocument, "").Replace(markdown)
	var files []File
	var problems []string
	// Deduplicate files by resolved path or URL, and deduplicate error lines.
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
		// Strip trailing sentence punctuation from unquoted paths unless the literal path exists.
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

// draft strips MEDIA: tags and directives for streaming drafts; in sandboxed profiles, files are resolved after completion (sandbox.go).
func (g *Gateway) draft(cfg *config.Config, markdown string) string {
	if g.terminal == nil || !g.terminal.Sandboxed(cfg) {
		text, _ := g.media(cfg, markdown)
		return text
	}
	text := mediaTag.ReplaceAllString(strings.NewReplacer(asVoice, "", asDocument, "").Replace(markdown), "")
	return strings.TrimSpace(blank.ReplaceAllString(text, "\n\n"))
}

// blank collapses runs of three or more newlines left after stripping tags.
var blank = regexp.MustCompile(`\n{3,}`)

// unreadable returns the guard error if path cannot be read for chat delivery, or empty if allowed.
func (g *Gateway) unreadable(cfg *config.Config, path string) string {
	if g.guard == nil {
		return ""
	}
	return g.guard.Unreadable(cfg, path)
}

// post delivers markdown and any spoken voice files to chat.
func (g *Gateway) post(ctx context.Context, link *Link, chat Chat, markdown, reply string, quiet bool, spoken ...File) (Sent, error) {
	sent, _, err := g.posts(ctx, link, chat, markdown, sending{reply: reply, quiet: quiet}, spoken...)
	return sent, err
}

// sending configures reply quoting, silence, role, privacy, and resumed progress for a post.
type sending struct {
	reply   string
	quiet   bool
	role    string
	private bool
	to      Person
	from    progress
}

// progress tracks partial delivery state (voice clips, text parts, file bundles, and sealed copies) for resumable retries.
type progress struct {
	Message int64 `json:"message"`
	Voice   int   `json:"voice,omitempty"`
	Parts   int   `json:"parts,omitempty"`
	Files   int   `json:"files,omitempty"`
	// Files in the current bundle sent individually after a bundled send failed.
	Singles int    `json:"singles,omitempty"`
	Rich    bool   `json:"rich,omitempty"`
	Thread  string `json:"thread,omitempty"`
	// Header and footer text attached to the post (for example, thinking output or model attribution).
	Above string `json:"above,omitempty"`
	Below string `json:"below,omitempty"`
	// Sealed local file copies keyed by original path for retry attempts.
	Copies map[string]string `json:"copies,omitempty"`
}

// posts redacts secrets, resolves media, seals local files, and delivers the message while returning resumable progress.
func (g *Gateway) posts(ctx context.Context, link *Link, chat Chat, markdown string, how sending, spoken ...File) (Sent, progress, error) {
	// Redact secrets before media parsing or platform markup can obscure them.
	text, named := g.media(link.Config, terminal.RedactChat(link.Config, markdown))
	// Snapshot file metadata before sealing or reading bytes.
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

// postSealed delivers text, spoken voice notes, and sealed files using resumable progress.
func (g *Gateway) postSealed(ctx context.Context, link *Link, chat Chat, text string, named []File, sealed sealedFiles, before sentFiles,
	how sending, spoken ...File) (Sent, progress, error) {
	made := how.from
	conn, err := link.connection()
	if err != nil {
		return Sent{}, made, err
	}
	// Preserve the original route chat when recording delivered files.
	place := chat
	if made.Thread != "" && chat.Thread == "" {
		chat.Thread = made.Thread
	}
	// Convert voice attachments to the platform's voice format; spoken replies always send as voice notes.
	spoken, drop := g.voiceNotes(ctx, link, spoken, true)
	defer drop()
	files, drop := g.voiceNotes(ctx, link, sealed.files, false)
	defer drop()
	parts := link.split(text)
	calls := g.calls(ctx, link, chat, text)
	mode := link.Config.GetString(gatewayconfig.ReplyMode(link.Platform.Name))
	quoted := made.Voice > 0 || made.Parts > 0 || made.Rich
	// Quote the target message on the first post, or on every post when QuoteAll is configured.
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
	// Send spoken audio with text as caption if it fits in one message; otherwise send audio first.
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
				// Fall back to text-only delivery if sending the voice clip fails.
				link.Log().Warn().Str("chat", chat.ID).Err(err).Msg("Failed to send spoken reply as voice message")
				if i == 0 {
					// Restore reply quoting for the text fallback.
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
	// Send the full reply via Richer when supported and no parts have been sent yet.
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
				// Delivery status is unknown; fail so the retry path handles it without duplicating.
				return sent, made, link.sayErr(err)
			case done:
				sent.IDs, parts, made.Rich = append(sent.IDs, posted.IDs...), nil, true
				if posted.Thread != "" && chat.Thread == "" {
					chat.Thread, made.Thread = posted.Thread, posted.Thread
				}
			default:
				// Restore reply quoting for the standard text fallback.
				quoted = was
				if err != nil {
					link.Log().Debug().Str("chat", chat.ID).Err(link.sayErr(err)).
						Msg("Rich markdown send failed; falling back to platform markup")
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
	// Post an error notice when a file send fails, then continue with remaining files.
	refused := func(file File, err error) {
		failed = append(failed, fmt.Errorf("%s could not be sent: %w", file.Name, err))
		// Redact secrets from platform error strings (such as tokenized URLs).
		said := fmt.Sprintf("%s could not be sent here: %s", whence(file, files, named), strs.Full(err.Error()))
		notice := Outgoing{Text: link.Platform.render(terminal.RedactChat(link.Config, said)), Silent: how.quiet, Private: how.private, To: how.to}
		if _, err := conn.Send(ctx, chat, notice); err != nil {
			link.Log().Warn().Str("chat", chat.ID).Err(link.sayErr(err)).Msg("Failed to notify chat about undelivered reply file")
		}
	}
	// Original file metadata for files that were delivered.
	var delivered []File
	// Apply reply pacing delay once per file delivery turn.
	var wait time.Duration
	if len(files) > 0 && (how.role == Answer || how.role == Interim) {
		wait = link.pace()
	}
	// group sends a bundle of files, falling back to individual sends if the bundle fails.
	group := func(bundle []File) error {
		// Reuse the initial bundle pacing delay for the first individual fallback file.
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
		// Send bundled files individually so one failure does not block the rest.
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
		// Report files withheld during sealing as a permanent notice instead of sending them.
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
	// Remember delivered files on public posts so unchanged bare mentions are not re-sent later.
	if !how.private {
		g.remember(context.WithoutCancel(ctx), link, place, before.reached(delivered))
	}
	return sent, made, stopped
}

// fence matches opening or closing markdown code fences at the start of a line.
var fence = regexp.MustCompile("(?m)^(```+|~~~+)([^\\n`]*)$")

// split breaks markdown into platform-sized parts, appending (i/n) suffixes when multiple parts are needed.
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

// Split breaks markdown at paragraph, line, or word boundaries to fit limit after rendering, keeping code fences balanced.
func Split(markdown string, limit int, render func(string) string, measure func(string) int) []string {
	parts := pieces(markdown, limit, render, measure)
	for i, part := range parts {
		parts[i] = render(part)
	}
	return parts
}

// pieces splits markdown into unrendered chunks that fit within limit when rendered.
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
		// Binary search for the longest prefix that fits within limit once closed.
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

// closing appends a closing fence if text ends inside an open code block.
func closing(text string) string {
	if open := opened(text); open != "" {
		return text + "\n" + fenceOf(open)
	}
	return text
}

// boundary chooses a split index at a blank line, newline, or space in the second half of text[:most], or at most.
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

// opened returns the unclosed code fence line at the end of text, or empty if all fences are closed.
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

// fenceOf returns the fence marker characters from an opening fence line.
func fenceOf(line string) string {
	return fence.FindStringSubmatch(line)[1]
}

// Targets returns scheduled delivery targets for each enabled platform.
func (g *Gateway) Targets(cfg *config.Config) []runner.Target {
	var out []runner.Target
	for _, platform := range g.Platforms(cfg) {
		if !Wanted(cfg, platform) {
			continue
		}
		out = append(out, runner.Target{
			Kind:  platform.Name,
			Title: platform.Title,
			About: "Send a message to a " + platform.Title + " chat or its home chat",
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

// address parses a delivery target string into a Chat, falling back to the platform home chat.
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

// Deliver posts a scheduled job delivery to the addressed chat on platform.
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
		return fmt.Errorf("%s is not connected in this icebath instance, so nothing was posted there.", platform.Title)
	}
	if chat, err = g.named(ctx, link, chat); err != nil {
		var refused *Refusal
		if errors.As(err, &refused) {
			return runner.Permanent(err)
		}
		return err
	}
	// Use the destination chat's language.
	ctx = lang.With(ctx, g.chatLanguage(ctx, link, chat))
	// Resolve sandbox paths in delivery output when sandboxing is enabled.
	text := g.fetched(ctx, cfg, delivery.Session, delivery.Text)
	if heading := delivery.Heading(); heading != "" {
		text = "**" + heading + "**\n\n" + text
	}
	if _, err := g.post(ctx, link, chat, text, "", false); err != nil {
		var refused *Refusal
		if errors.As(err, &refused) {
			return runner.Permanent(err)
		}
		// Respect platform rate-limit backoff when scheduling retries.
		if later, ok := errors.AsType[*Later](err); ok {
			return runner.Later(err, time.Until(later.Until))
		}
		return err
	}
	return nil
}

// Say posts markdown to chat on the given profile and platform.
func (g *Gateway) Say(ctx context.Context, profile, name string, chat Chat, markdown string) (Sent, error) {
	return g.SayFrom(ctx, profile, name, chat, "", markdown)
}

// Tell posts text to the addressed chat (or home chat if empty) on platform.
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

// SayFrom posts markdown to chat on profile and platform, resolving sandbox paths for session when provided.
func (g *Gateway) SayFrom(ctx context.Context, profile, name string, chat Chat, session, markdown string) (Sent, error) {
	cfg := g.settings(profile)
	platform, ok := g.Platform(cfg, name)
	if !ok {
		return Sent{}, fmt.Errorf("There is no chat app named %s.", name)
	}
	link, ok := g.linked(cfg.Profile(), platform.Name)
	if !ok {
		return Sent{}, fmt.Errorf("%s is not connected in this icebath instance, so nothing was posted there.", platform.Title)
	}
	chat, err := g.named(ctx, link, chat)
	if err != nil {
		return Sent{}, err
	}
	// Use the destination chat's language.
	ctx = lang.With(ctx, g.chatLanguage(ctx, link, chat))
	return g.post(ctx, link, chat, g.fetched(ctx, cfg, session, markdown), "", false)
}
