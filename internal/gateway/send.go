package gateway

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	gatewayconfig "github.com/lotekrelay/icebath/v2/internal/gateway/config"
	"github.com/lotekrelay/icebath/v2/internal/gateway/silence"
	"github.com/lotekrelay/icebath/v2/internal/runner"
	"github.com/lotekrelay/icebath/v2/internal/terminal"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/lang"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Refusal wraps a permanent send error (such as a deleted chat or blocked bot) that should not be retried.
type Refusal struct {
	Err error
	// Gone reports that the chat itself is gone for good (the bot was removed or blocked, the chat deleted), not one message or thread
	// in it.
	Gone bool
	// Declined reports that whoever carries the chat app's messages refused the destination itself, such as a connector whose owner
	// does not let this profile write there. What was refused is not sent to that chat another way.
	Declined bool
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

// RefuseGone marks err as a refusal proving the chat itself is gone for good, so scheduled deliveries stop trying it until it is
// reached again. Returns nil when err is nil.
func RefuseGone(err error) error {
	if err == nil {
		return nil
	}
	return &Refusal{Err: err, Gone: true}
}

// Decline marks err as a refusal of the destination itself by whoever carries the chat app's messages. It is permanent like any
// refusal, and nothing that was refused is sent to that chat another way. Returns nil when err is nil.
func Decline(err error) error {
	if err == nil {
		return nil
	}
	return &Refusal{Err: err, Declined: true}
}

// mediaTag matches MEDIA: file references, optionally wrapped in quotes or backticks.
var mediaTag = lazyRegexp("[`\"']?MEDIA:\\s*(?:\"([^\"\\n]+)\"|'([^'\\n]+)'|`([^`\\n]+)`|(\\S+))[`\"']?")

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
	pattern := mediaTag()
	return pattern.ReplaceAllStringFunc(markdown, func(tag string) string {
		groups := pattern.FindStringSubmatch(tag)
		inQuotes := strs.Filled(groups[1], groups[2], groups[3])
		named := strings.TrimSpace(strs.Filled(inQuotes, groups[4]))
		cut := named
		if short := strings.TrimRight(named, trailing); inQuotes == "" && short != "" {
			cut = short
		}
		return replace(tag, named, cut)
	})
}

// LocalFiles reports whether markdown attaches a file by a path on this computer with a MEDIA: tag, rather than by a web link. A caller
// on another computer may attach only web links, since a path names a file of the server's computer.
func LocalFiles(markdown string) bool {
	found := false
	MediaTags(markdown, func(tag, named, _ string) string {
		if parsed, err := url.Parse(named); err != nil || parsed.Scheme != "http" && parsed.Scheme != "https" || parsed.Host == "" {
			found = true
		}
		return tag
	})
	return found
}

// KindOf returns the attachment kind for name based on its lowercase file extension, defaulting to Document.
func KindOf(name string) string {
	switch strings.ToLower(filepath.Ext(name)) {
	case ".png", ".jpg", ".jpeg", ".webp", ".bmp", ".heic", ".avif", ".tiff":
		return Image
	case ".gif":
		return Animation
	case ".mp3", ".wav", ".m4a", ".flac", ".aac", ".ogg", ".opus", ".oga":
		return Audio
	case ".mp4", ".mov", ".webm", ".mkv", ".avi", ".m4v":
		return Video
	}
	return Document
}

// media extracts deduplicated File attachments from MEDIA: tags in markdown
// and replaces invalid or blocked references with error lines.
func (g *Gateway) media(cfg *config.Config, markdown string) (string, []File) {
	text, files, unsent := g.attachments(cfg, markdown)
	return withUnsent(text, unsent), files
}

// withUnsent appends the lines saying which attachments were not sent, and why, to text for the people reading the chat.
func withUnsent(text string, unsent []string) string {
	if len(unsent) == 0 {
		return text
	}
	return strings.TrimSpace(text + "\n\n" + strings.Join(unsent, "\n"))
}

// attachments extracts deduplicated File attachments from MEDIA: tags in markdown and removes the tags. Each reference that cannot be
// sent (not absolute, missing, unreadable or barred) is returned as a sentence naming it and saying why.
func (g *Gateway) attachments(cfg *config.Config, markdown string) (string, []File, []string) {
	markdown = g.mend(cfg, markdown)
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
	// Image tags whose address names an image are sent as attachments too, so the image is not also shown as text.
	text, pictured := pictures(text)
	for _, file := range pictured {
		add(file, file.URL)
	}
	return strings.TrimSpace(blank().ReplaceAllString(text, "\n\n")), files, problems
}

// draft strips MEDIA: tags and directives for streaming drafts; in sandboxed profiles, files are resolved after completion (sandbox.go).
func (g *Gateway) draft(cfg *config.Config, markdown string) string {
	if g.terminal == nil || !g.terminal.Sandboxed(cfg) {
		text, _ := g.media(cfg, markdown)
		return text
	}
	text := unpictured(mediaTag().ReplaceAllString(strings.NewReplacer(asVoice, "", asDocument, "").Replace(markdown), ""))
	return strings.TrimSpace(blank().ReplaceAllString(text, "\n\n"))
}

// blank collapses runs of three or more newlines left after stripping tags.
var blank = lazyRegexp(`\n{3,}`)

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
	// aside returns the attachments that were not sent to the caller in progress.missed, instead of telling the chat about them.
	aside bool
	// mentions are participants named natively on the first message of the post, whether or not the chat has seen them.
	mentions []Mention
}

// errNothingLeft ends a post whose text was empty once its attachments were dropped, so nothing would reach the chat.
var errNothingLeft = errors.New("no text or attachment was left to send")

// progress tracks partial delivery state (voice clips, text parts, file bundles, and sealed copies) for resumable retries.
type progress struct {
	Message int64 `json:"message"`
	Voice   int   `json:"voice,omitempty"`
	Parts   int   `json:"parts,omitempty"`
	Files   int   `json:"files,omitempty"`
	// Files in the current bundle sent individually after a bundled send failed.
	Singles int  `json:"singles,omitempty"`
	Rich    bool `json:"rich,omitempty"`
	// Filed is set once the text went out whole as a reply file because it needed more messages than the chat app takes for one reply.
	Filed  bool   `json:"filed,omitempty"`
	Thread string `json:"thread,omitempty"`
	// Header and footer text attached to the post (for example, thinking output or model attribution).
	Above string `json:"above,omitempty"`
	Below string `json:"below,omitempty"`
	// Sealed local file copies keyed by original path for retry attempts.
	Copies map[string]string `json:"copies,omitempty"`
	// tried is set once this attempt started a request to the chat app, so a failure after it may have posted something.
	tried bool
	// missed says, one sentence per file, which attachments were withheld or failed to upload in this attempt.
	missed []string
}

// landed reports whether any part of the post was delivered: a voice clip, a text part, the rich message, or a file.
func (p progress) landed() bool {
	return p.Voice > 0 || p.Parts > 0 || p.Rich || p.Filed || p.Files > 0 || p.Singles > 0
}

// posts redacts secrets, resolves media, seals local files, and delivers the message while returning resumable progress.
func (g *Gateway) posts(ctx context.Context, link *Link, chat Chat, markdown string, how sending, spoken ...File) (Sent, progress, error) {
	// Redact secrets before media parsing or platform markup can obscure them.
	text, named, unsent := g.attachments(link.Config, terminal.RedactChat(link.Config, markdown))
	if !how.aside {
		text = withUnsent(text, unsent)
	} else if strings.TrimSpace(text) == "" && len(named) == 0 && len(spoken) == 0 {
		made := how.from
		made.missed = unsent
		return Sent{}, made, errNothingLeft
	}
	// Snapshot file metadata before sealing or reading bytes.
	before := sentFilesOf(link.Config, named)
	sealed := g.sealFiles(link.Config, named, how.from.Copies)
	how.from.Copies = sealed.copies
	sent, made, err := g.postSealed(ctx, link, chat, text, named, sealed, before, how, spoken...)
	if how.aside {
		made.missed = append(unsent, made.missed...)
	}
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
	parts := link.split(chat, text)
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
	// Explicit mentions ride only the first message of the post, since WhatsApp notifies the people named on every message that carries
	// them, so a post resumed after part of it landed carries none.
	extra := how.mentions
	if made.landed() {
		extra = nil
	}
	naming := func(found []Mention) []Mention {
		if len(extra) == 0 {
			return found
		}
		out := slices.Clone(found)
		for _, mention := range extra {
			if !slices.ContainsFunc(out, func(known Mention) bool { return known.Person.ID == mention.Person.ID }) {
				out = append(out, mention)
			}
		}
		return out
	}
	var sent Sent
	send := func(out Outgoing) error {
		out.Silent, out.Role, out.Private, out.To = how.quiet, how.role, how.private, how.to
		out.Mentions = naming(out.Mentions)
		made.tried = true
		posted, err := conn.Send(ctx, chat, out)
		if err != nil {
			return link.sayErr(err)
		}
		extra = nil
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
	// A reply needing more messages than the chat app takes for one reply goes out whole as a file. A failed upload sends the
	// messages as usual, so no text is lost either way.
	if len(parts) > 0 && made.Parts == 0 && !made.Rich && (made.Filed || link.capped(len(parts))) {
		if made.Filed {
			parts = nil
		} else {
			was := quoted
			made.tried = true
			ids, err := g.filed(ctx, link, conn, chat, text, Outgoing{Reply: quote(), Silent: how.quiet, Role: how.role, Private: how.private,
				To: how.to, Mentions: naming(nil)})
			if err == nil {
				sent.IDs, parts, made.Filed, extra = append(sent.IDs, ids...), nil, true, nil
			} else {
				quoted = was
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
			made.tried = true
			posted, done, err := richer.Rich(ctx, chat, "", text, Outgoing{Reply: quote(), Silent: how.quiet, Role: how.role,
				Private: how.private, To: how.to, Mentions: naming(calls)})
			switch {
			case done && err != nil:
				// Delivery status is unknown; fail so the retry path handles it without duplicating.
				return sent, made, link.sayErr(err)
			case done:
				sent.IDs, parts, made.Rich, extra = append(sent.IDs, posted.IDs...), nil, true, nil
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
		// The caller's copy is redacted like the chat notice below, since a chat app's error can quote a tokenized address.
		made.missed = append(made.missed, terminal.RedactChat(link.Config, fmt.Sprintf("The attachment %s was not sent: %s", file.Name,
			strs.Full(link.sayErr(err).Error()))))
		// A post from outside the chat reports the file to its caller instead of telling the chat.
		if how.aside {
			return
		}
		// Redact secrets from platform error strings (such as tokenized URLs).
		said := fmt.Sprintf("%s could not be sent here: %s", whence(file, files, named), strs.Full(err.Error()))
		notice := Outgoing{Text: link.Platform.render(terminal.RedactChat(link.Config, said)), Silent: how.quiet, Private: how.private, To: how.to}
		made.tried = true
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
	// A chat reached again is no longer gone for scheduled deliveries.
	if len(sent.IDs) > 0 && g.runner != nil {
		g.runner.Reached(link.Config, link.Platform.Name, place.ID)
	}
	return sent, made, stopped
}

// fence matches opening or closing markdown code fences at the start of a line.
var fence = lazyRegexp("(?m)^(```+|~~~+)([^\\n`]*)$")

// split breaks markdown into parts sized for chat, appending (i/n) suffixes when multiple parts are needed.
func (l *Link) split(chat Chat, markdown string) []string {
	fit := l.fit(chat)
	limit, render, measure := fit.Limit, l.Platform.render, fit.Measure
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
		} else if head := tableHead(part, string(rest)); head != "" && (limit <= 0 || measure(render(head)) <= limit/2) {
			carry = head + "\n"
		}
		out = append(out, closing(part))
	}
	return out
}

// tableSeparator matches the row under a pipe table's header, with at least one inner pipe so a lone rule never counts.
var tableSeparator = lazyRegexp(`^\s*\|?\s*:?-+:?\s*(?:\|\s*:?-+:?\s*)+\|?\s*$`)

// tableHead returns the header and separator rows of the pipe table part ends in when rest continues it, so the next part repeats them
// and its rows still read under their column names, or "" when no table is cut.
func tableHead(part, rest string) string {
	if next, _, _ := strings.Cut(rest, "\n"); !strings.Contains(next, "|") {
		return ""
	}
	lines := strings.Split(part, "\n")
	separator := tableSeparator()
	for i := len(lines) - 1; i >= 1; i-- {
		line := lines[i]
		if !strings.Contains(line, "|") {
			return ""
		}
		if separator.MatchString(line) && strings.Contains(lines[i-1], "|") {
			return lines[i-1] + "\n" + line
		}
	}
	return ""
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
	for _, match := range fence().FindAllStringSubmatch(text, -1) {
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
	return fence().FindStringSubmatch(line)[1]
}

// Targets returns scheduled delivery targets for each enabled platform.
func (g *Gateway) Targets(cfg *config.Config) []runner.Target {
	var out []runner.Target
	for _, platform := range g.Platforms(cfg) {
		if !g.wanted(cfg, platform) {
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
			Ready: func(cfg *config.Config) string {
				return g.sendable(cfg, platform)
			},
			// The registry of gone destinations knows a chat under every address that reaches it, the home chat included.
			Chat: func(cfg *config.Config, rest string) string {
				chat, err := g.address(cfg, platform, rest)
				if err != nil {
					return ""
				}
				return chat.ID
			},
			// "all" fans out to this chat app's home chat whenever one is set.
			Home: true,
			Places: func(ctx context.Context, cfg *config.Config) []runner.Place {
				var out []runner.Place
				for _, place := range g.PlacesOf(ctx, cfg.Profile(), platform) {
					out = append(out, runner.Place{Rest: strings.TrimPrefix(place.Target, platform.Name+":"), Title: place.Chat.Title,
						Home: place.Home})
				}
				return out
			},
		})
	}
	return out
}

// sendable returns why this process cannot send deliveries to platform for cfg's profile right now, or empty once its link is connected.
// The runner holds deliveries without using a try until a process where the link is connected claims them, and the link wakes the
// runner when it connects (link.go).
func (g *Gateway) sendable(cfg *config.Config, platform Platform) string {
	link, ok := g.linked(cfg.Profile(), platform.Name)
	if !ok {
		return platform.Title + " is not connected in this icebath, so deliveries to it wait until it connects."
	}
	if _, err := link.connection(); err != nil {
		return platform.Title + " is reconnecting, so deliveries to it wait until it is connected again."
	}
	return ""
}

// address parses a delivery target string into a Chat, falling back to the platform home chat.
func (g *Gateway) address(cfg *config.Config, platform Platform, rest string) (Chat, error) {
	rest = strings.TrimSpace(rest)
	if rest == "" {
		if rest = strings.TrimSpace(cfg.GetString(gatewayconfig.Home(platform.Name))); rest == "" {
			return Chat{}, fmt.Errorf("%s has no home chat for deliveries. Send /sethome in a %s chat, set it with /settings %s, or address "+
				"a chat as %s:<chat>.", platform.Title, platform.Title, gatewayconfig.Home(platform.Name), platform.Name)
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
	// A result for the home chat goes to its job thread when one is set; an address naming its own thread keeps it.
	home := strings.TrimSpace(rest) == ""
	if thread := strings.TrimSpace(cfg.GetString(gatewayconfig.JobThread(platform.Name))); home && chat.Thread == "" && thread != "" {
		chat.Thread = thread
	}
	link, ok := g.linked(cfg.Profile(), platform.Name)
	if !ok {
		return fmt.Errorf("%s is not connected in this icebath instance, so nothing was posted there.", platform.Title)
	}
	// A profile using another profile's bot delivers only to chats it may reach through it (profiles.go borrows).
	if !g.borrows(link, chat) {
		return runner.Permanent(errBorrowed(link))
	}
	if chat, err = g.named(ctx, link, chat); err != nil {
		var refused *Refusal
		if errors.As(err, &refused) {
			return runner.Permanent(err)
		}
		return err
	}
	// A result the chat may continue gets its own thread, or goes into the chat itself, before it is posted.
	plan := g.jobPlan(ctx, link, chat, home, delivery)
	chat = plan.chat
	// Use the destination chat's language.
	ctx = lang.With(ctx, g.chatLanguage(ctx, link, chat))
	// Resolve sandbox paths in delivery output when sandboxing is enabled.
	text := g.fetched(ctx, cfg, delivery.Session, delivery.Text)
	if heading := delivery.Heading(); heading != "" {
		text = "**" + heading + "**\n\n" + text
	}
	// Bound the post so a stalled chat app never holds the delivery keeper; a post cut off by the bound may still arrive, so it is
	// unconfirmed rather than retried (undelivered).
	_, named := g.media(cfg, text)
	posting, cancel := context.WithTimeout(ctx, deliverDeadline(named))
	defer cancel()
	sent, made, err := g.posts(posting, link, chat, text, sending{})
	// Every part that landed is remembered, so a reply quoting it reads as a past report (quoted.go).
	link.noteScheduled(chat, sent.IDs)
	if err == nil {
		g.jobMirrored(ctx, link, plan, delivery, sent.IDs)
	}
	// The text posted but an attachment did not: the delivery counts as made, never resent, and keeps the dropped files as its problem.
	if err == nil && len(made.missed) > 0 {
		return runner.Partly(errors.New(strings.Join(made.missed, " ")))
	}
	return undelivered(err, sent, made)
}

// resultPlan says how a scheduled result posted to chat becomes something a reply there can continue. A job's own choice
// (Delivery.Mirror) decides; without one, the "Mirror job results" setting covers results for the home chat and for the chat the job came
// from, and never a chat addressed explicitly; a result the "all" address fanned out is mirrored only into the chat the job came from.
// A mirrored result gets a thread of its own (named after the job, unless it goes back to the thread the job was made in and Fresh thread
// per run is off), or with Job result place set to the chat, it is posted in the chat itself; a chat app without threads mirrors it into
// the chat's sessions.
type resultPlan struct {
	chat Chat
	// Whether to mirror, into a thread opened for the result, or into the chat's own session.
	mirror, opened, flat bool
	// Sessions the chat's routes held before posting, and the person who made the job when known.
	sessions []string
	creator  Person
}

// jobPlan builds the plan for a delivery to chat.
func (g *Gateway) jobPlan(ctx context.Context, link *Link, chat Chat, home bool, delivery runner.Delivery) resultPlan {
	plan := resultPlan{chat: chat}
	if strings.TrimSpace(delivery.Text) == "" || delivery.Failure {
		return plan
	}
	g.mu.Lock()
	routes := make([]*route, 0, len(g.routes))
	for _, r := range g.routes {
		routes = append(routes, r)
	}
	g.mu.Unlock()
	origin := false
	for _, r := range routes {
		r.mu.Lock()
		mine := r.Profile == link.Profile() && r.Platform == link.Platform.Name && r.Chat.ID == chat.ID
		there, session, user := mine && r.Chat.Thread == chat.Thread, r.Session, r.User
		r.mu.Unlock()
		if delivery.From != "" && session == delivery.From && mine && (chat.Thread == "" || there) {
			origin, plan.creator = true, user
		}
		if there && session != "" && !slices.Contains(plan.sessions, session) {
			plan.sessions = append(plan.sessions, session)
		}
	}
	plan.mirror = link.Config.GetBool(gatewayconfig.JobMirror) && (home || origin)
	if delivery.Mirror != nil {
		plan.mirror = *delivery.Mirror
	}
	// A result the "all" address fanned out to a home chat is mirrored only when that chat is the one the job came from.
	if delivery.Spread && !origin {
		plan.mirror = false
	}
	inChat := link.Config.GetString(gatewayconfig.JobSurface(link.Platform.Name)) == gatewayconfig.SurfaceChannel
	// Posting in the chat itself is what makes a result continuable there, so the chat the job came from is seeded even with mirroring
	// off.
	if !plan.mirror && !(inChat && origin) {
		return plan
	}
	if inChat {
		// A group chat keeps a session per member, so the chat's own session is seeded only for a known creator.
		if origin || chat.Kind == Direct || chat.Kind == "" {
			plan.chat.Thread, plan.chat.Topic, plan.flat = "", "", true
		}
		return plan
	}
	fresh := origin && link.Config.GetBool(gatewayconfig.FreshThread(link.Platform.Name))
	if chat.Thread != "" && !fresh {
		return plan
	}
	conn, err := link.connection()
	if err != nil {
		return plan
	}
	threader, ok := conn.(Threader)
	if !ok {
		return plan
	}
	parent := chat
	parent.Thread, parent.Topic = "", ""
	name := "icebath \u2014 " + strs.Filled(delivery.Title, "Scheduled job")
	thread, err := threader.Thread(ctx, parent, "", terminal.RedactChat(link.Config, name))
	if err != nil || thread.Thread == "" {
		if err != nil {
			link.Log().Debug().Str("chat", link.Hashed(chat.ID)).Err(err).Msg("Could not open a thread for a job result; posting it in place")
		}
		return plan
	}
	plan.chat, plan.opened = merged(parent, thread), true
	if plan.chat.Topic == "" {
		plan.chat.Topic = name
	}
	return plan
}

// jobMirrored makes a delivered scheduled result something a reply can continue, as a turn labelled with what posted it: it seeds the
// session of the thread opened for it or of the chat itself, or adds it to the sessions the chat's routes hold. posted holds the IDs of
// the messages the result went out as. A failure never fails the delivery.
func (g *Gateway) jobMirrored(ctx context.Context, link *Link, plan resultPlan, delivery runner.Delivery, posted []string) {
	if !plan.mirror && !plan.flat || g.runs == nil {
		return
	}
	ctx = context.WithoutCancel(ctx)
	note := g.postedBy(delivery) + "\n\n" + delivery.Text
	sessions := plan.sessions
	if plan.opened || plan.flat {
		places := []Chat{plan.chat}
		// A reply in the thread under a result posted in the chat itself keys to that thread, which the chat's own session never sees,
		// so that thread is seeded too.
		if plan.flat && link.Platform.ThreadedReplies && len(posted) > 0 && posted[0] != "" {
			under := plan.chat
			under.Thread = posted[0]
			places = append(places, under)
		}
		sessions = nil
		for _, place := range places {
			// The seeded route is keyed exactly as a reply in that place resolves, so the reply continues this session.
			r, err := g.route(ctx, link, Message{Chat: place, From: plan.creator})
			if err != nil {
				link.Log().Debug().Str("chat", link.Hashed(place.ID)).Err(err).Msg("Could not open a session for a job result")
				continue
			}
			if plan.opened && shared(place) {
				// Replies in the job's thread need no mention.
				g.access.Engage(ctx, link.Config, link.Platform.Name, place.ID, place.Thread)
			}
			r.mu.Lock()
			sessions = append(sessions, r.Session)
			r.mu.Unlock()
		}
	}
	for _, session := range sessions {
		if session == "" {
			continue
		}
		if err := g.runs.Note(ctx, session, note); err != nil {
			link.Log().Debug().Str("session", session).Err(err).Msg("Could not add a scheduled job result to the chat's conversation")
		}
	}
}

// postedBy returns the label a mirrored result carries, such as [Webhook delivery: gh] or [Job delivery: nightly]: the title its run
// source registered and the delivery's own name, so a reply in the chat knows where the text came from.
func (g *Gateway) postedBy(delivery runner.Delivery) string {
	kind := "Scheduled job"
	if g.runner != nil && delivery.Source != "" {
		for _, source := range g.runner.Sources() {
			if strings.EqualFold(source.Name, delivery.Source) && strings.TrimSpace(source.Title) != "" {
				kind = strings.TrimSpace(source.Title)
				break
			}
		}
	}
	name := strings.TrimSpace(delivery.Title)
	// A title that already starts with the kind, such as "Webhook gh", does not name it twice.
	if len(name) > len(kind) && name[len(kind)] == ' ' && strings.EqualFold(name[:len(kind)], kind) {
		name = strings.TrimSpace(name[len(kind):])
	}
	if name = strs.Filled(name, strings.TrimSpace(delivery.Origin)); name == "" {
		return "[" + kind + " delivery]"
	}
	// The name is set by whoever made the job or route, so it is kept to one line inside the label.
	return "[" + kind + " delivery: " + strings.Join(strings.Fields(name), " ") + "]"
}

// A scheduled delivery post may take deliverWait, widened by 1.5 times the time its local files take to upload at uploadRate bytes a
// second and capped at deliverMost: a chat app answers an upload only once the file arrived, so a fixed bound would report a slow but
// delivered file as failed.
const (
	deliverWait = time.Minute
	deliverMost = time.Hour
	uploadRate  = 128 << 10
)

// deliverDeadline returns how long a scheduled delivery post that attaches files may take.
func deliverDeadline(files []File) time.Duration {
	var size int64
	for _, file := range files {
		size += file.Size
	}
	if size <= 0 {
		return deliverWait
	}
	upload := time.Duration(float64(size) / uploadRate * 1.5 * float64(time.Second))
	return min(deliverMost, deliverWait+upload)
}

// undelivered maps a failed scheduled delivery post to the runner's retry classes. A post that delivered any part, or whose request
// may have reached the chat app (a timeout, a reset, a lost answer), is unconfirmed, so the runner never replays it and posts it
// twice. A refusal is permanent. A rate limit answered before anything posted waits for the time the chat app asked, and a failure
// before any request left (disconnected, dial, name lookup or certificate failure) is retried on the normal backoff.
func undelivered(err error, sent Sent, made progress) error {
	if err == nil {
		return nil
	}
	var refused *Refusal
	switch later, waits := errors.AsType[*Later](err); {
	case len(sent.IDs) > 0 || made.landed():
		return runner.Unconfirmed(err)
	case errors.As(err, &refused) && refused.Gone:
		return runner.Gone(err)
	case errors.As(err, &refused):
		return runner.Permanent(err)
	case waits:
		return runner.Later(err, time.Until(later.Until))
	case !made.tried || neverLeft(err):
		return err
	}
	return runner.Unconfirmed(err)
}

// neverLeft reports whether err proves its request never reached the chat app: the link was disconnected, or the connection failed
// before anything was written (a refused or timed out dial, a failed name lookup or proxy connect, a rejected certificate).
func neverLeft(err error) bool {
	if errors.Is(err, ErrOffline) {
		return true
	}
	if _, ok := errors.AsType[*net.DNSError](err); ok {
		return true
	}
	if op, ok := errors.AsType[*net.OpError](err); ok && (op.Op == "dial" || op.Op == "proxyconnect") {
		return true
	}
	if _, ok := errors.AsType[*tls.CertificateVerificationError](err); ok {
		return true
	}
	if _, ok := errors.AsType[x509.UnknownAuthorityError](err); ok {
		return true
	}
	if _, ok := errors.AsType[x509.HostnameError](err); ok {
		return true
	}
	_, ok := errors.AsType[tls.RecordHeaderError](err)
	return ok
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
	// A profile using another profile's bot posts only to chats it may reach through it (profiles.go borrows).
	if !g.borrows(link, chat) {
		return Sent{}, errBorrowed(link)
	}
	// A post that only narrates silence would bounce between bots sharing the chat, so it is dropped. Scheduled run results go
	// through Deliver and are always sent.
	if cfg.GetBool(gatewayconfig.QuietNarration) && silence.Narration(markdown) {
		link.Log().Warn().Str("chat", chat.ID).Int("length", len(markdown)).Msg("Dropped a post that only narrated silence")
		return Sent{}, nil
	}
	chat, err := g.named(ctx, link, chat)
	if err != nil {
		return Sent{}, err
	}
	// Use the destination chat's language.
	ctx = lang.With(ctx, g.chatLanguage(ctx, link, chat))
	return g.post(ctx, link, chat, g.fetched(ctx, cfg, session, markdown), "", false)
}
