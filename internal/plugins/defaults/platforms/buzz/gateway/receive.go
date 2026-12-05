package gateway

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/gorilla/websocket"

	"github.com/nickheyer/icebath/v2/internal/gateway"
	"github.com/nickheyer/icebath/v2/internal/gateway/wire"
	buzzconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/platforms/buzz/config"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// mostFiles and fileLimit are how many files a message can bring and how much they can weigh together. nameLimit is the most bytes kept
// from a file name, the media cache's limit for a stored file's name, because a name can't be split. nameFor and rosterFor are how long
// a user's name and a channel's people are remembered.
const (
	mostFiles = 4
	fileLimit = 20 << 20
	nameLimit = 120
	nameFor   = 5 * time.Minute
	rosterFor = time.Minute
)

// How long the relay has to answer the sign-in, how long the connection may stay silent, and how often it is checked
const (
	signInLimit = 20 * time.Second
	silentLimit = 5 * time.Minute
	pingEvery   = 20 * time.Second
)

// What the account asks the relay for word of the channels it joins by
const membership = "icebath-buzz-membership"

// What may follow a name after an at sign that calls someone: the end of a word or of a sentence, or a closing bracket
const closers = " \t\n\r,;.!?:)]}"

// A file the relay itself keeps, as a message names it: on its own, or as a picture written in Markdown. And the spaces and the empty
// lines taking one out leaves behind
var (
	media         = `https?://[^\s<>\[\]()]+/media/[0-9a-f]{64}(?:\.[a-z0-9]{1,10})?(?:\?[^\s<>\[\]()]*)?`
	markdownMedia = regexp.MustCompile(`(?i)!\[([^\]]*)\]\(\s*(` + media + `)(?:\s+["'][^"']*["'])?\s*\)`)
	bareMedia     = regexp.MustCompile(`(?i)` + media)
	mediaPath     = regexp.MustCompile(`(?i)^/media/([0-9a-f]{64})(\.[a-z0-9]{1,10})?/?$`)
	spareSpace    = regexp.MustCompile(`[ \t]+\n`)
	spareLines    = regexp.MustCompile(`\n{3,}`)
)

// The tags of an event that name other events, each with what it says the other is to this one
func references(event map[string]any) [][2]string {
	tags, _ := event["tags"].([]any)
	var out [][2]string
	for _, raw := range tags {
		tag, ok := raw.([]any)
		if !ok || len(tag) < 2 || text(tag[0]) != "e" || strings.TrimSpace(text(tag[1])) == "" {
			continue
		}
		marker := ""
		if len(tag) > 3 {
			marker = strings.ToLower(text(tag[3]))
		}
		out = append(out, [2]string{strings.TrimSpace(text(tag[1])), marker})
	}
	return out
}

// The message an event answers, and the first message of the thread it is in. Empty for a message that answers none. The tags say which
// is which, or, written the older way, the first names the thread and the last the message answered
func answers(event map[string]any) (parent, root string) {
	var reply, marked, first, last string
	for _, tag := range references(event) {
		last = tag[0]
		switch tag[1] {
		case "reply":
			reply = tag[0]
		case "root":
			marked = tag[0]
		case "":
			first = strs.Filled(first, tag[0])
		}
	}
	return strs.Filled(reply, marked, last), strs.Filled(marked, reply, first)
}

// Keys of the people an event names in its tags
func mentions(event map[string]any) []string {
	tags, _ := event["tags"].([]any)
	var out []string
	for _, raw := range tags {
		if tag, ok := raw.([]any); ok && len(tag) > 1 && text(tag[0]) == "p" {
			out = append(out, strings.ToLower(text(tag[1])))
		}
	}
	return out
}

// Whether an event names the user in its tags
func addressed(event map[string]any, key string) bool {
	return slices.Contains(mentions(event), key)
}

// Keeps the thread a message is in, so an answer to it goes into the same thread
func (a *account) root(event map[string]any) {
	id := text(event["id"])
	if id == "" {
		return
	}
	_, first := answers(event)
	a.mu.Lock()
	defer a.mu.Unlock()
	if _, held := a.roots[id]; !held {
		a.rootOrder = append(a.rootOrder, id)
	}
	a.roots[id] = first
	for len(a.rootOrder) > rootsKept {
		delete(a.roots, a.rootOrder[0])
		a.rootOrder = a.rootOrder[1:]
	}
}

// The text in lower case, each letter whose lower case is written in as many bytes, so a place found in it is the same place in the text
func fold(text string) string {
	var out strings.Builder
	out.Grow(len(text))
	for at := 0; at < len(text); {
		r, size := utf8.DecodeRuneInString(text[at:])
		if lower := unicode.ToLower(r); r != utf8.RuneError && utf8.RuneLen(lower) == size {
			out.WriteRune(lower)
		} else {
			out.WriteString(text[at : at+size])
		}
		at += size
	}
	return out.String()
}

// Where the name stands in the text as a word of its own, after the mark given when there is one, the characters of a word told by
// wordly; -1 when it does not
func mentionAt(text, name, mark string, wordly func(rune) bool) (int, int) {
	if name == "" {
		return -1, -1
	}
	for from := 0; ; {
		at := strings.Index(text[from:], mark+name)
		if at < 0 {
			return -1, -1
		}
		start, end := from+at, from+at+len(mark)+len(name)
		before, after := ' ', ' '
		if start > 0 {
			before, _ = utf8.DecodeLastRuneInString(text[:start])
		}
		if end < len(text) {
			after, _ = utf8.DecodeRuneInString(text[end:])
		}
		if !wordly(before) && !wordly(after) && !(mark == "@" && before == '@') {
			return start, end
		}
		from = start + 1
	}
}

// Where the name stands after an at sign in the text as one calling someone: no letter, digit, underscore or at sign before it, and the
// end of the text, a space or a closing mark after it; -1 when it stands nowhere so
func callAt(text, name string) int {
	if name == "" {
		return -1
	}
	for from := 0; ; {
		at := strings.Index(text[from:], "@"+name)
		if at < 0 {
			return -1
		}
		start, end := from+at, from+at+1+len(name)
		before, _ := utf8.DecodeLastRuneInString(text[:start])
		if (start == 0 || !wordy(before) && before != '@') && (end == len(text) || strings.ContainsRune(closers, rune(text[end]))) {
			return start
		}
		from = start + 1
	}
}

func hexDigit(r rune) bool { return r >= '0' && r <= '9' || r >= 'a' && r <= 'f' }
func plain(r rune) bool    { return r >= '0' && r <= '9' || r >= 'a' && r <= 'z' }
func wordy(r rune) bool    { return r == '_' || unicode.IsLetter(r) || unicode.IsDigit(r) }

// Whether the text names the account: by its key, its npub, or its name after an at sign
func (a *account) mentioned(content string) bool {
	a.mu.Lock()
	self, written, name := a.self, a.selfNpub, a.displayName
	a.mu.Unlock()
	folded := fold(content)
	if at, _ := mentionAt(folded, self, "", hexDigit); at >= 0 {
		return true
	}
	if at, _ := mentionAt(folded, fold(written), "", plain); at >= 0 {
		return true
	}
	return callAt(folded, fold(name)) >= 0
}

// The text without the name that calls the account at its start, which is no part of what the user asks
func (a *account) unnamed(content string) string {
	content = strings.TrimSpace(content)
	a.mu.Lock()
	self, written, name := a.self, fold(a.selfNpub), fold(a.displayName)
	a.mu.Unlock()
	folded := fold(content)
	lead := 0
	if callAt(folded, name) == 0 {
		lead = 1 + len(name)
	}
	for _, key := range []string{written, self} {
		wordly := plain
		if key == self {
			wordly = hexDigit
		}
		for _, word := range []string{"@" + key, key} {
			if lead != 0 || key == "" || !strings.HasPrefix(folded, word) {
				continue
			}
			if next, _ := utf8.DecodeRuneInString(folded[len(word):]); !wordly(next) {
				lead = len(word)
			}
		}
	}
	if lead == 0 {
		return content
	}
	return strings.TrimSpace(strings.TrimLeft(content[lead:], " \t\n\r:,"))
}

// Takes a chat the relay lists like a channel for the chat with one person it is, once a message there says so: written to the
// account by its key and naming it nowhere in its words
func (a *account) latch(id string, state *channel, event map[string]any) {
	a.mu.Lock()
	direct, self := state.Direct, a.self
	a.mu.Unlock()
	content, isText := event["content"].(string)
	from := strings.ToLower(text(event["pubkey"]))
	if direct || self == "" || !isText || from == "" || from == self || number(event["kind"]) != chatKind || !a.looksDirect(id) ||
		!addressed(event, self) || a.mentioned(content) {
		return
	}
	a.mu.Lock()
	state.Direct = true
	a.mu.Unlock()
	a.link.Log().Info().Str("channel", id).Msg("A Buzz channel is a chat with one person")
}

// What a user is called, asked of the relay when it was not asked lately: the name the user shows, otherwise the name of their profile,
// otherwise the start of their npub
func (a *account) name(ctx context.Context, key string) string {
	a.mu.Lock()
	held, ok := a.people[key]
	a.mu.Unlock()
	if ok && time.Since(held.at) < nameFor {
		return held.name
	}
	found := ""
	if who, err := a.listed(ctx, "users", "get", "--pubkey", key); err == nil && len(who) > 0 {
		found = strs.Filled(text(who[0]["display_name"]), text(who[0]["name"]))
		var profile map[string]any
		if content := text(who[0]["content"]); found == "" && content != "" && jsonDecoder([]byte(content)).Decode(&profile) == nil {
			found = strs.Filled(text(profile["display_name"]), text(profile["name"]))
		}
	}
	shown := strs.Filled(found, npub(key), key)
	a.mu.Lock()
	a.people[key] = label{name: shown, at: time.Now()}
	a.mu.Unlock()
	return shown
}

// A name for a file that arrived, safe to keep and to show: the last part of the name it was given without control characters, its stem
// cut to the bytes a name keeps with its ending; attachment.bin for no name
func safeName(given string) string {
	name := strings.TrimSpace(strings.Map(func(r rune) rune {
		if r < 32 || r == 0x7f {
			return -1
		}
		return r
	}, given[strings.LastIndexAny(given, `/\`)+1:]))
	if name == "" || name == "." || name == ".." {
		return "attachment.bin"
	}
	ending := ""
	if at := strings.LastIndex(name, "."); at > 0 && at < len(name)-1 && len(name)-at <= 20 {
		ending = name[at:]
	}
	stem := strings.TrimSuffix(name, ending)
	stem = strings.TrimRight(strings.ToValidUTF8(stem[:min(len(stem), nameLimit-len(ending))], ""), " .")
	return strs.Filled(stem, "attachment") + ending
}

// The files an event carries, as its tags describe them: each with where it is, what it weighs and what its bytes hash to. Those that
// are described wrongly or are too many or too heavy are counted as refused, and those of a host files are not fetched from as untrusted
func (a *account) attached(event map[string]any) (files []gateway.File, refused, untrusted int) {
	tags, _ := event["tags"].([]any)
	total := int64(0)
	for _, raw := range tags {
		tag, ok := raw.([]any)
		if !ok || len(tag) == 0 || text(tag[0]) != "imeta" {
			continue
		}
		fields := map[string]string{}
		for _, field := range tag[1:] {
			written, isText := field.(string)
			key, value, found := strings.Cut(written, " ")
			if _, twice := fields[key]; isText && found && !twice {
				fields[key] = strings.TrimSpace(value)
			}
		}
		address, digest := fields["url"], strings.ToLower(fields["x"])
		size, err := strconv.ParseInt(fields["size"], 10, 64)
		parsed, parseErr := url.Parse(address)
		sum, hashErr := hex.DecodeString(digest)
		if len(files) >= mostFiles || err != nil || parseErr != nil || hashErr != nil || len(sum) != 32 || parsed.Scheme != "https" ||
			parsed.Hostname() == "" || parsed.User != nil || parsed.Fragment != "" || size <= 0 || total+size > fileLimit {
			refused++
			continue
		}
		if !a.hosts[origin(address)] {
			untrusted++
			continue
		}
		total += size
		name := safeName(fields["filename"])
		a.expect(address, digest)
		// A media type is at most 255 characters (RFC 6838), so a longer value from the tag is cut to that bound
		files = append(files, gateway.File{Kind: gateway.KindOf(name), Name: name, MIME: strs.Head(fields["m"], 255), Size: size, ID: address})
	}
	return files, refused, untrusted
}

// Keeps what the bytes of the file at the address hash to, letting go of the oldest past as many as the messages a channel remembers
func (a *account) expect(address, digest string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if _, held := a.digests[address]; !held {
		a.digestOrder = append(a.digestOrder, address)
	}
	a.digests[address] = digest
	for len(a.digestOrder) > seenKept {
		delete(a.digests, a.digestOrder[0])
		a.digestOrder = a.digestOrder[1:]
	}
}

// Whether an address is a file the relay itself keeps
func (a *account) kept(address string) bool {
	candidate, err := url.Parse(address)
	relay, relayErr := url.Parse(a.relay)
	if err != nil || relayErr != nil || candidate.Scheme != "http" && candidate.Scheme != "https" ||
		!strings.EqualFold(candidate.Hostname(), relay.Hostname()) {
		return false
	}
	port := func(u *url.URL) string {
		return strs.Filled(u.Port(), map[string]string{"https": "443", "wss": "443", "http": "80", "ws": "80"}[u.Scheme])
	}
	return port(candidate) == port(relay) && mediaPath.MatchString(candidate.Path)
}

// The files of the relay a message names in its words, and the words without them: a picture written in Markdown leaves what it was
// described as
func (a *account) inline(content string) (string, []gateway.File) {
	var files []gateway.File
	add := func(address string) {
		if slices.ContainsFunc(files, func(file gateway.File) bool { return file.ID == address }) {
			return
		}
		parsed, _ := url.Parse(address)
		found := mediaPath.FindStringSubmatch(parsed.Path)
		name := found[1][:12] + strs.Filled(strings.ToLower(found[2]), ".bin")
		a.expect(address, strings.ToLower(found[1]))
		files = append(files, gateway.File{Kind: gateway.KindOf(name), Name: name, ID: address})
	}
	content = markdownMedia.ReplaceAllStringFunc(content, func(whole string) string {
		parts := markdownMedia.FindStringSubmatch(whole)
		if !a.kept(parts[2]) {
			return whole
		}
		add(parts[2])
		return strings.TrimSpace(parts[1])
	})
	content = bareMedia.ReplaceAllStringFunc(content, func(address string) string {
		if !a.kept(address) {
			return address
		}
		add(address)
		return ""
	})
	content = spareSpace.ReplaceAllString(content, "\n")
	return strings.TrimSpace(spareLines.ReplaceAllString(content, "\n\n")), files
}

// How many files a note in a message counts, 999+ for more
func tally(n int) string {
	if n > 999 {
		return "999+"
	}
	return strconv.Itoa(n)
}

// Takes one event of a channel: a message someone wrote is handed to the host once. It says whether where the channel was left off
// moved
func (a *account) heard(ctx context.Context, id string, state *channel, event map[string]any) bool {
	eventID, created := text(event["id"]), number(event["created_at"])
	a.mu.Lock()
	if eventID == "" || state.saw(eventID) {
		a.mu.Unlock()
		return false
	}
	state.Last = max(state.Last, created)
	self := a.self
	a.mu.Unlock()
	from := strings.ToLower(text(event["pubkey"]))
	content, isText := event["content"].(string)
	if from == "" {
		return true
	}
	// The marks the account set and what it took back come to nothing
	switch number(event["kind"]) {
	case reactionKind:
		if from != self {
			a.reacted(ctx, id, state, event, from, content)
		}
		return true
	case deletionKind:
		if from != self {
			a.deleted(ctx, id, state, event, from)
		}
		return true
	}
	if !slices.Contains(messageKinds, int(number(event["kind"]))) || !isText {
		return true
	}
	files, refused, untrusted := a.attached(event)
	if strings.TrimSpace(content) == "" && len(files) == 0 && refused == 0 && untrusted == 0 {
		return true
	}
	parent, thread := answers(event)
	a.mu.Lock()
	state.remember(eventID, from, content)
	answered, isAnswer := state.meta[parent]
	a.mu.Unlock()
	a.root(event)
	if from == self {
		return true
	}
	a.latch(id, state, event)
	a.mu.Lock()
	direct, title := state.Direct, a.titles[id]
	a.mu.Unlock()
	own := isAnswer && parent != "" && answered.Author == self
	out := gateway.Message{ID: eventID, Chat: gateway.Chat{ID: id, Kind: gateway.Group, Title: title, Thread: thread},
		From: gateway.Person{ID: from, Name: a.name(ctx, from), Aliases: []string{npub(from)}}}
	out.Mentioned = direct || own || a.mentioned(content) || addressed(event, self)
	if direct {
		out.Chat.Kind, out.Chat.Title = gateway.Direct, out.From.Name
	}
	// Someone the profile does not let in who gets a mark and no answer is shown that the message was seen
	if a.reactOnly[from] && !a.lets(out.Chat, out.From) {
		if addressed(event, self) && a.mentioned(content) {
			if err := a.React(ctx, out.Chat, eventID, "👀"); err != nil {
				a.link.Log().Debug().Str("channel", id).Err(err).Msg("A Buzz message could not be marked as seen")
			}
		}
		return true
	}
	if created > 0 {
		out.Time = time.Unix(created, 0)
	}
	words, kept := a.inline(a.unnamed(content))
	out.Text, out.Files = words, append(files, kept...)
	if refused > 0 {
		out.Text = strings.TrimSpace(out.Text + "\n[" + tally(refused) + " Buzz attachment(s) rejected as malformed or over limits.]")
	}
	if untrusted > 0 {
		out.Text = strings.TrimSpace(out.Text + "\n[" + tally(untrusted) +
			" Buzz attachment(s) could not be downloaded or failed integrity checks.]")
	}
	if parent != "" {
		out.Reply = &gateway.Quote{ID: parent, Own: own}
		if isAnswer {
			out.Reply.Text, out.Reply.From = answered.Snippet, gateway.Person{ID: answered.Author}
		}
	}
	a.link.Receive(out)
	return true
}

// The chat of a channel an event about a message is told in, in the thread of that message where it is known, and who the event is
// from
func (a *account) where(ctx context.Context, id string, state *channel, from, message string) (gateway.Chat, gateway.Person) {
	who := gateway.Person{ID: from, Name: a.name(ctx, from), Aliases: []string{npub(from)}}
	a.mu.Lock()
	chat := gateway.Chat{ID: id, Kind: gateway.Group, Title: a.titles[id], Thread: a.roots[message]}
	direct := state.Direct
	a.mu.Unlock()
	if direct {
		chat.Kind, chat.Title = gateway.Direct, who.Name
	}
	return chat, who
}

// The emoji a mark sets: a like or a dislike as Nostr writes them by a sign, any other as it is written
func marked(content string) string {
	switch strings.TrimSpace(content) {
	case "", "+":
		return "👍"
	case "-":
		return "👎"
	}
	return strings.TrimSpace(content)
}

// Hands the host a mark someone set on a message of the channel, the message its last reference names
func (a *account) reacted(ctx context.Context, id string, state *channel, event map[string]any, from, content string) {
	refs := references(event)
	if len(refs) == 0 {
		return
	}
	target := refs[len(refs)-1][0]
	reaction := gateway.Reaction{Message: target, Emoji: marked(content)}
	a.mu.Lock()
	state.keep(text(event["id"]), from, reaction)
	a.mu.Unlock()
	chat, who := a.where(ctx, id, state, from, target)
	a.link.Receive(gateway.Message{Chat: chat, From: who, Reaction: &reaction})
}

// Hands the host what someone took back in the channel: a mark of theirs, told as taken off, and a message of theirs, told as withdrawn
func (a *account) deleted(ctx context.Context, id string, state *channel, event map[string]any, from string) {
	for _, ref := range references(event) {
		a.mu.Lock()
		set, mark := state.reactions[ref[0]]
		wrote, message := state.meta[ref[0]]
		a.mu.Unlock()
		switch {
		case mark && set.author == from:
			reaction := set.reaction
			reaction.Removed = true
			chat, who := a.where(ctx, id, state, from, reaction.Message)
			a.link.Receive(gateway.Message{Chat: chat, From: who, Reaction: &reaction})
		case message && wrote.Author == from:
			chat, who := a.where(ctx, id, state, from, ref[0])
			a.link.Receive(gateway.Message{ID: ref[0], Chat: chat, From: who, Withdrawn: true})
		}
	}
}

// A file fetched for the host, deleted once the host closed it, as the host keeps a copy of its own
type spent struct {
	*os.File
}

func (s *spent) Close() error {
	err := s.File.Close()
	os.Remove(s.Name())
	return err
}

// Reads the bytes of a file a user sent: one the relay keeps is fetched by the buzz program, which signs in for it, and any other over
// the web from a host files are fetched from. What arrives has to hash to what the message said
func (a *account) Fetch(ctx context.Context, file gateway.File) (io.ReadCloser, error) {
	address := strs.Filled(file.ID, file.URL)
	a.mu.Lock()
	digest := a.digests[address]
	a.mu.Unlock()
	target := filepath.Join(a.link.Folder(), "incoming", strs.Random(12))
	if err := os.MkdirAll(filepath.Dir(target), 0o700); err != nil {
		return nil, err
	}
	if a.kept(address) {
		result, err := a.run(ctx, []string{"media", "get", "-o", target, address}, nil)
		if err == nil && result.code != 0 {
			err = failure(result, target)
		}
		if err != nil {
			os.Remove(target)
			return nil, err
		}
	} else if err := a.download(ctx, address, file.Size, target); err != nil {
		os.Remove(target)
		return nil, err
	}
	held, err := os.Open(target)
	if err != nil {
		os.Remove(target)
		return nil, err
	}
	fetched := &spent{File: held}
	if digest != "" {
		hash := sha256.New()
		if _, err := io.Copy(hash, held); err != nil {
			fetched.Close()
			return nil, err
		}
		if hex.EncodeToString(hash.Sum(nil)) != digest {
			fetched.Close()
			return nil, errors.New("the received file does not match the file in the message")
		}
		if _, err := held.Seek(0, io.SeekStart); err != nil {
			fetched.Close()
			return nil, err
		}
	}
	return fetched, nil
}

// Reads a file over the web into the target, from a host files are fetched from. It has to weigh what the message said it weighs, where
// the message said
func (a *account) download(ctx context.Context, address string, size int64, target string) error {
	if !a.hosts[origin(address)] {
		return errors.New("the file's host is not allowed for Buzz file downloads")
	}
	body, length, err := a.link.Open(ctx, gateway.File{URL: address})
	if err != nil {
		return err
	}
	defer body.Close()
	if size > 0 && length >= 0 && length != size {
		return errors.New("the file's size does not match the message")
	}
	out, err := os.OpenFile(target, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	copied, err := io.Copy(out, io.LimitReader(body, fileLimit+1))
	if closing := out.Close(); err == nil {
		err = closing
	}
	switch {
	case err != nil:
		return err
	case copied > fileLimit:
		return fmt.Errorf("the file is more than the %s taken from Buzz", strs.Size(fileLimit))
	case size > 0 && copied != size:
		return errors.New("the file's size does not match the message")
	}
	return nil
}

// The address of the relay's socket, which the relay's address stands for
func (a *account) socket() (string, error) {
	parsed, err := url.Parse(a.relay)
	if err != nil {
		return "", err
	}
	scheme := strs.Filled(map[string]string{"http": "ws", "https": "wss"}[parsed.Scheme], parsed.Scheme)
	if scheme != "ws" && scheme != "wss" || parsed.Host == "" {
		return "", errors.New("the relay's address is not a web address")
	}
	return (&url.URL{Scheme: scheme, Host: parsed.Host, Path: parsed.Path, RawPath: parsed.RawPath, RawQuery: parsed.RawQuery}).String(), nil
}

// Hears over a connection kept open to the relay until the hearing ends, opening a new one after a wait each time it falls. Ready hears
// how the first try went. It says whether the account heard this way at all: false sends the account to asking instead
func (a *account) listen(ctx context.Context, ready chan<- error) bool {
	first := true
	err := wire.Keep(ctx, func(ctx context.Context) (*websocket.Conn, error) {
		conn, err := a.signIn(ctx)
		if first {
			first = false
			ready <- err
			// A relay that does not let the account in this way at once is not tried again
			if err != nil {
				return nil, &wire.Fatal{Err: err}
			}
		}
		return conn, err
	}, a.serve, func(err error, wait time.Duration) {
		a.link.Log().Warn().Err(err).Str("again", strs.Span(wait)).Msg("The connection to the Buzz relay fell")
	})
	// Unless the profile wants the connection alone, the account asks every so often instead
	if err != nil && a.transport != buzzconfig.TransportSocket {
		a.link.Log().Info().Err(err).Msg("Buzz can't keep a connection open to the relay, so it polls")
		return false
	}
	return true
}

// The next frame the relay sends within the time given, nil for one that is no list
func frame(conn *websocket.Conn, limit time.Duration) ([]any, error) {
	conn.SetReadDeadline(time.Now().Add(limit))
	_, raw, err := conn.ReadMessage()
	if err != nil {
		return nil, err
	}
	var out []any
	if jsonDecoder(raw).Decode(&out) != nil {
		return nil, nil
	}
	return out, nil
}

// Sends the relay a frame, within the time a sign-in has
func tell(conn *websocket.Conn, value any) error {
	conn.SetWriteDeadline(time.Now().Add(signInLimit))
	return conn.WriteJSON(value)
}

// Opens a connection to the relay and signs the account in on it, by answering the relay's challenge with an event signed with the
// account's key
func (a *account) signIn(ctx context.Context) (*websocket.Conn, error) {
	address, err := a.socket()
	if err != nil {
		return nil, err
	}
	dialing, cancel := context.WithTimeout(ctx, signInLimit)
	conn, err := wire.Dial(dialing, a.link.Env(), address, nil)
	cancel()
	if err != nil {
		return nil, err
	}
	conn.SetReadLimit(2 << 20)
	// The connection closes as the hearing ends, which wakes a read of the sign-in waiting on it
	stop := context.AfterFunc(ctx, func() { conn.Close() })
	defer stop()
	if err := a.answer(conn, address); err != nil {
		conn.Close()
		return nil, err
	}
	return conn, nil
}

// Answers the challenge the relay opens the connection with, and waits for the relay to take the answer
func (a *account) answer(conn *websocket.Conn, address string) error {
	first, err := frame(conn, signInLimit)
	if err != nil {
		return err
	}
	if len(first) < 2 || text(first[0]) != "AUTH" {
		return errors.New("the relay asked for no sign-in")
	}
	event, err := answerChallenge(a.key, text(first[1]), address, a.approval, time.Now(), nil)
	if err != nil {
		return err
	}
	if err := tell(conn, []any{"AUTH", event}); err != nil {
		return err
	}
	for {
		said, err := frame(conn, signInLimit)
		if err != nil {
			return err
		}
		if len(said) == 0 {
			continue
		}
		switch text(said[0]) {
		case "OK":
			if len(said) >= 4 && text(said[1]) == event.ID {
				if accepted, _ := said[2].(bool); !accepted {
					return fmt.Errorf("the relay refused the sign-in: %s", text(said[3]))
				}
				return nil
			}
		case "NOTICE", "CLOSED":
			return fmt.Errorf("the relay refused the sign-in: %s", text(said[len(said)-1]))
		}
	}
}

// Asks the relay for the messages of each channel from where it was left off and for word of channels the account joins, then takes what
// comes until the connection fails
func (a *account) serve(ctx context.Context, conn *websocket.Conn) error {
	// What was asked of the relay by the name it was asked under, each name used once
	asked := map[string]string{}
	made := 0
	ask := func(id string) error {
		a.mu.Lock()
		state := a.watched[id]
		filter := map[string]any{"kinds": heardKinds, "#h": []string{id}}
		if state != nil && state.Last != 0 {
			filter["since"] = max(state.Last-1, 0)
		} else {
			filter["limit"] = fetchLimit
		}
		a.mu.Unlock()
		name := "icebath-buzz-" + strconv.Itoa(made)
		made++
		asked[name] = id
		return tell(conn, []any{"REQ", name, filter})
	}
	a.mu.Lock()
	order, self, since := slices.Clone(a.order), a.self, a.joined
	a.mu.Unlock()
	for _, id := range order {
		if err := ask(id); err != nil {
			return err
		}
	}
	joining := map[string]any{"kinds": []int{membershipKind}, "#p": []string{self}, "since": max(since-1, 0)}
	if err := tell(conn, []any{"REQ", membership, joining}); err != nil {
		return err
	}
	// The relay is told the connection ends, where it still hears
	defer func() {
		conn.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.CloseNormalClosure, ""), time.Now().Add(time.Second))
	}()
	serving, stop := context.WithCancel(ctx)
	defer stop()
	// The relay answers each ping, and a connection that left the last one unanswered is closed
	var answered atomic.Bool
	answered.Store(true)
	conn.SetPongHandler(func(string) error {
		answered.Store(true)
		return conn.SetReadDeadline(time.Now().Add(silentLimit))
	})
	rediscover := make(chan struct{}, 1)
	go func() {
		ping, look := time.NewTicker(pingEvery), time.NewTicker(a.every*discoverEvery)
		defer ping.Stop()
		defer look.Stop()
		for {
			select {
			case <-serving.Done():
				return
			case <-ping.C:
				if !answered.Swap(false) || conn.WriteControl(websocket.PingMessage, nil, time.Now().Add(5*time.Second)) != nil {
					conn.Close()
					return
				}
			case <-look.C:
				select {
				case rediscover <- struct{}{}:
				default:
				}
			}
		}
	}()
	// Channels the account joined since are asked for as they are found, beside the read that goes on
	found := make(chan string, 16)
	go func() {
		for {
			select {
			case <-serving.Done():
				return
			case <-rediscover:
				a.mu.Lock()
				before := slices.Clone(a.order)
				a.mu.Unlock()
				a.discover(serving, nil, false)
				a.mu.Lock()
				now := slices.Clone(a.order)
				a.joined = time.Now().Unix()
				a.mu.Unlock()
				for _, id := range now {
					if !slices.Contains(before, id) {
						select {
						case found <- id:
						case <-serving.Done():
							return
						}
					}
				}
			}
		}
	}()
	frames := make(chan []any)
	failed := make(chan error, 1)
	go func() {
		for {
			said, err := frame(conn, silentLimit)
			if err != nil {
				failed <- err
				return
			}
			select {
			case frames <- said:
			case <-serving.Done():
				return
			}
		}
	}()
	for {
		select {
		case err := <-failed:
			return err
		case id := <-found:
			if err := ask(id); err != nil {
				return err
			}
		case said := <-frames:
			if len(said) == 0 {
				continue
			}
			switch text(said[0]) {
			case "EVENT":
				if len(said) < 3 {
					continue
				}
				event, ok := said[2].(map[string]any)
				if !ok {
					continue
				}
				name := text(said[1])
				if name == membership {
					select {
					case rediscover <- struct{}{}:
					default:
					}
					continue
				}
				id := asked[name]
				a.mu.Lock()
				state := a.watched[id]
				a.mu.Unlock()
				if state != nil && a.heard(serving, id, state, event) {
					a.keep()
				}
			case "CLOSED":
				name, why := "", "the relay closed what the account asked for"
				if len(said) > 1 {
					name = text(said[1])
				}
				if len(said) > 2 {
					why = text(said[len(said)-1])
				}
				id := asked[name]
				lowered := strings.ToLower(why)
				refused := strings.Contains(lowered, "restricted") || strings.Contains(lowered, "not a channel member") ||
					strings.Contains(lowered, "auth-required")
				if id == "" || !refused {
					return errors.New(why)
				}
				// A channel the relay will not tell the account of is heard in no more
				delete(asked, name)
				a.mu.Lock()
				a.restricted[id] = true
				a.mu.Unlock()
				a.forget(id)
				a.link.Log().Warn().Str("channel", id).Str("why", why).Msg("The Buzz relay does not let the account hear in a channel")
			case "NOTICE":
				a.link.Log().Warn().Str("notice", text(said[len(said)-1])).Msg("The Buzz relay sent a notice")
			}
		}
	}
}

// Reads what the relay or the buzz program wrote, numbers kept as they were written
func jsonDecoder(raw []byte) *json.Decoder {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	return decoder
}
