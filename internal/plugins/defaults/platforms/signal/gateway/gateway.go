package gateway

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"
	"unicode/utf16"
	"unicode/utf8"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/gateway"
	"github.com/lotekrelay/icebath/v2/internal/gateway/markup"
	"github.com/lotekrelay/icebath/v2/internal/gateway/wire"
	signalconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/platforms/signal/config"
	"github.com/lotekrelay/icebath/v2/internal/speech"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// messageLimit stays within Signal's 2,000-character text limit; longer replies are split by the host.
const messageLimit = 2000

// Base signal-cli RPC timeout and additional timeout per attached file.
const (
	callLimit = 60 * time.Second
	perFile   = 5 * time.Second
)

// Signal limits edits to 10 per message within 24 hours of sending.
const (
	editsMost   = 10
	editsWithin = 24 * time.Hour
)

// Signal attachment size limit, batch limit, and ffmpeg remux timeout.
const (
	fileLimit  = 100 << 20
	batchFiles = 32
	remuxLimit = 10 * time.Second
)

// Per-account attachment rate-limit bucket, retry, and slow-send notice thresholds.
const (
	budgetSize  = 50
	budgetEvery = 4 * time.Second
	sendTries   = 2
	noticeAfter = 10 * time.Second
	noticeEvery = 5 * time.Minute
)

// rateLimited is the signal-cli JSON-RPC error code for rate limiting.
const rateLimited = -5

// retryAfter matches retry-after durations in signal-cli error text.
var retryAfter = sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(`(?i)retry after (\d+(?:\.\d+)?)\s*second`) })

// Per-account attachment rate-limit buckets shared across reconnects. The map is made on the first write, under the lock.
var (
	budgeting sync.Mutex
	budgets   map[string]*budget
)

// budget tracks a per-account token bucket for Signal file uploads.
type budget struct {
	mu     sync.Mutex
	tokens float64
	// Refill rate (tokens/sec) and last update time.
	pace float64
	at   time.Time
}

// budget returns or initializes the file upload bucket for this account.
func (a *account) budget() *budget {
	budgeting.Lock()
	defer budgeting.Unlock()
	known := budgets[a.number]
	if known == nil {
		known = &budget{tokens: budgetSize, pace: 1 / budgetEvery.Seconds(), at: time.Now()}
		if budgets == nil {
			budgets = map[string]*budget{}
		}
		budgets[a.number] = known
	}
	return known
}

// wait returns how long until files tokens are available.
func (k *budget) wait(files int) time.Duration {
	k.mu.Lock()
	defer k.mu.Unlock()
	now := time.Now()
	if passed := now.Sub(k.at).Seconds(); passed > 0 && k.tokens < budgetSize {
		k.tokens = min(budgetSize, k.tokens+passed*k.pace)
	}
	k.at = now
	if short := float64(files) - k.tokens; short > 0 {
		return time.Duration(short / k.pace * float64(time.Second))
	}
	return 0
}

// take sleeps until files tokens are available.
func (k *budget) take(ctx context.Context, files int) error {
	for {
		wait := k.wait(files)
		if wait <= 0 {
			return nil
		}
		if !wire.Sleep(ctx, wait) {
			return ctx.Err()
		}
	}
}

// spent deducts files tokens after an upload finishes.
func (k *budget) spent(files int) {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.tokens, k.at = max(0, k.tokens-float64(files)), time.Now()
}

// refused empties the bucket on rate limit and updates the refill pace if given.
func (k *budget) refused(after time.Duration) {
	k.mu.Lock()
	defer k.mu.Unlock()
	if after > 0 {
		k.pace = 1 / after.Seconds()
	}
	k.tokens, k.at = 0, time.Now()
}

// throttled wraps a Signal rate-limit error with its optional retry-after duration.
type throttled struct {
	err   error
	after time.Duration
}

func (t *throttled) Error() string { return t.err.Error() }

func (t *throttled) Unwrap() error { return t.err }

// throttling detects rate-limit errors and extracts the maximum retryAfterSeconds.
func throttling(code int, message string, data json.RawMessage) (time.Duration, bool) {
	lower := strings.ToLower(message)
	if code != rateLimited && !strings.Contains(message, "[429]") && !strings.Contains(lower, "ratelimit") &&
		!strings.Contains(lower, "retrylaterexception") && !strings.Contains(lower, "retry after") {
		return 0, false
	}
	var detail struct {
		Response struct {
			Results []struct {
				After float64 `json:"retryAfterSeconds"`
			} `json:"results"`
		} `json:"response"`
	}
	var after time.Duration
	if len(data) > 0 && json.Unmarshal(data, &detail) == nil {
		for _, result := range detail.Response.Results {
			after = max(after, time.Duration(result.After*float64(time.Second)))
		}
	}
	if found := retryAfter().FindStringSubmatch(message); after == 0 && found != nil {
		if seconds, err := strconv.ParseFloat(found[1], 64); err == nil {
			after = time.Duration(seconds * float64(time.Second))
		}
	}
	return after, true
}

// SSE stream silence threshold and health-check poll interval.
const (
	staleAfter = 2 * time.Minute
	checkEvery = 30 * time.Second
)

// Sent timestamp cache size, contact lookup cooldown, and typing failure backoff threshold.
const (
	sentKept     = 500
	askedFor     = 30 * time.Minute
	unshownLimit = 3
)

// groupPrefix distinguishes group chat IDs from phone numbers.
const groupPrefix = "group:"

// placeholder is Signal's U+FFFC inline mention marker.
const placeholder = "\U0000FFFC"

// Private-use delimiters bracketing inline style tags for Signal textStyle ranges.
const (
	styleOpen  = '\U0000E000'
	styleClose = '\U0000E001'
)

// styleOf returns the Signal textStyle name for a single-rune style code, or "" for any other rune.
func styleOf(letter rune) string {
	switch letter {
	case 'B':
		return "BOLD"
	case 'I':
		return "ITALIC"
	case 'S':
		return "STRIKETHROUGH"
	case 'M':
		return "MONOSPACE"
	case 'P':
		return "SPOILER"
	}
	return ""
}

// styled wraps inner with open/close delimiters for letter.
func styled(letter rune) func(string) string {
	return func(inner string) string {
		return string(styleOpen) + string(letter) + inner + string(styleClose) + string(letter)
	}
}

// dialect returns the dialect that renders Markdown using Signal style delimiters.
var dialect = sync.OnceValue(func() markup.Dialect {
	return markup.Dialect{
		Bold:    styled('B'),
		Italic:  styled('I'),
		Strike:  styled('S'),
		Spoiler: styled('P'),
		Code:    styled('M'),
		Pre:     func(_, code string) string { return styled('M')(code) },
		Link:    markup.Plain.Link,
		Heading: func(_ int, text string) string { return styled('B')(text) },
		Bullet:  "• ",
	}
})

// ranges strips style delimiters and returns UTF-16 start:length:STYLE entries.
func ranges(text string) (string, []string) {
	var plain []rune
	var out []string
	open := map[rune][]int{}
	runes := []rune(text)
	for i := 0; i < len(runes); i++ {
		r := runes[i]
		if (r == styleOpen || r == styleClose) && i+1 < len(runes) && styleOf(runes[i+1]) != "" {
			letter := runes[i+1]
			at := len(utf16.Encode(plain))
			if r == styleOpen {
				open[letter] = append(open[letter], at)
			} else if starts := open[letter]; len(starts) > 0 {
				start := starts[len(starts)-1]
				open[letter] = starts[:len(starts)-1]
				if at > start {
					out = append(out, fmt.Sprintf("%d:%d:%s", start, at-start, styleOf(letter)))
				}
			}
			i++
			continue
		}
		plain = append(plain, r)
	}
	return string(plain), out
}

// mentioned builds Signal start:length:recipient mention ranges on word boundaries.
func mentioned(text string, mentions []gateway.Mention) []string {
	var out []string
	for _, mention := range mentions {
		if mention.Text == "" || mention.Person.ID == "" {
			continue
		}
		for from := 0; ; {
			at := strings.Index(text[from:], mention.Text)
			if at < 0 {
				break
			}
			at += from
			from = at + len(mention.Text)
			if next, _ := utf8.DecodeRuneInString(text[from:]); from < len(text) && (unicode.IsLetter(next) || unicode.IsDigit(next)) {
				continue
			}
			out = append(out, fmt.Sprintf("%d:%d:%s", markup.UTF16(text[:at]), markup.UTF16(mention.Text), mention.Person.ID))
		}
	}
	return out
}

// measure counts UTF-16 code units excluding style delimiters.
func measure(text string) int {
	plain, _ := ranges(text)
	return markup.UTF16(plain)
}

const hint = "You are on Signal. Bold, italic, strikethrough, and code render natively, and ||spoiler|| text is hidden until tapped. " +
	"Headings render as bold, links include their URLs, and tables render as plain text. Keep replies short and conversational. To send " +
	"a file, put MEDIA:/absolute/path on its own line."

// Register registers the Signal platform, using speech tools to remux AAC voice notes when available.
func Register(registry *gateway.Registry, sounds *speech.Speech) {
	registry.Register(gateway.Platform{
		Name:      signalconfig.Name,
		IDFree:    true,
		Title:     "Signal",
		About:     "A Signal account kept by signal-cli",
		Limit:     messageLimit,
		MostFiles: batchFiles,
		Measure:   measure,
		Render:    func(markdown string) string { return markup.Render(markdown, dialect()) },
		Hint:      hint,
		Access:    signalconfig.Shape,
		Ready:     func(cfg *config.Config) bool { return strings.TrimSpace(cfg.GetString(signalconfig.Account)) != "" },
		Connect: func(ctx context.Context, link *gateway.Link) (gateway.Connection, error) {
			return connect(ctx, link, sounds)
		},
	})
}

// account manages a signal-cli HTTP JSON-RPC and SSE connection.
type account struct {
	link   *gateway.Link
	base   string
	number string
	client *http.Client
	calls  atomic.Int64
	stop   context.CancelFunc
	done   chan struct{}
	// Optional speech host for AAC voice remuxing.
	sounds *speech.Speech

	mu sync.Mutex
	// Last SSE event or successful health check timestamp.
	heard time.Time
	// Recent outbound send timestamps to ignore sync echoes and identify own quoted messages.
	sent []int64
	// Phone-to-UUID bidirectional maps and contact refresh cooldown timestamps.
	ids, numbers map[string]string
	asked        map[string]time.Time
	// Consecutive typing indicator failures and cooldown deadlines per chat.
	unshown map[string]int
	resting map[string]time.Time
	// Active typing chats and last file-throttle notice timestamps.
	shown   map[string]bool
	noticed map[string]time.Time
	// Outbound message edit counts keyed by send timestamp.
	edits map[int64]*change
}

// connect verifies signal-cli health and starts the SSE reader.
func connect(ctx context.Context, link *gateway.Link, sounds *speech.Speech) (gateway.Connection, error) {
	a := &account{link: link, base: strings.TrimRight(link.Config.GetString(signalconfig.HTTPURL), "/"),
		number: strings.TrimSpace(link.Config.GetString(signalconfig.Account)), client: link.Client(0), done: make(chan struct{}),
		sounds: sounds, ids: map[string]string{}, numbers: map[string]string{}, asked: map[string]time.Time{}, unshown: map[string]int{},
		resting: map[string]time.Time{}, shown: map[string]bool{}, noticed: map[string]time.Time{}, edits: map[int64]*change{}}
	checking, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	if err := wire.JSON(checking, a.client, http.MethodGet, a.base+"/api/v1/check", nil, nil, nil); err != nil {
		return nil, fmt.Errorf("Cannot reach signal-cli at %s: %w. Start signal-cli daemon --http or update Address in "+
			"/settings signal.", a.base, err)
	}
	reading, stop := context.WithCancel(link.Context())
	a.stop = stop
	go a.stream(reading)
	return a, nil
}

func (a *account) Identity() gateway.Person {
	return gateway.Person{ID: a.number, Name: a.number, Bot: true}
}

func (a *account) Close() error {
	a.stop()
	select {
	case <-a.done:
	case <-time.After(5 * time.Second):
	}
	return nil
}

// call invokes a signal-cli JSON-RPC method with callLimit.
func (a *account) call(ctx context.Context, method string, params map[string]any, out any) error {
	return a.request(ctx, method, params, out, callLimit)
}

// request invokes a signal-cli JSON-RPC method with limit, classifying rate-limit and permanent failures.
func (a *account) request(ctx context.Context, method string, params map[string]any, out any, limit time.Duration) error {
	ctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	params["account"] = a.number
	var answer struct {
		Result json.RawMessage `json:"result"`
		Error  *struct {
			Code    int             `json:"code"`
			Message string          `json:"message"`
			Data    json.RawMessage `json:"data"`
		} `json:"error"`
	}
	request := map[string]any{"jsonrpc": "2.0", "method": method, "params": params, "id": strconv.FormatInt(a.calls.Add(1), 10)}
	if err := wire.JSON(ctx, a.client, http.MethodPost, a.base+"/api/v1/rpc", nil, request, &answer); err != nil {
		return fmt.Errorf("Failed to reach signal-cli: %w", err)
	}
	if answer.Error != nil {
		err := fmt.Errorf("Signal rejected %s: %s", method, answer.Error.Message)
		if after, ok := throttling(answer.Error.Code, answer.Error.Message, answer.Error.Data); ok {
			return &throttled{err: err, after: after}
		}
		// Unregistered users and groups the account left or that are gone are lost for good, so scheduled deliveries stop trying them
		// until they are reached again.
		if said := strings.ToLower(answer.Error.Message); strings.Contains(said, "unregistered") || strings.Contains(said, "not a member") ||
			strings.Contains(said, "group not found") {
			return gateway.RefuseGone(err)
		}
		return err
	}
	if out != nil && len(answer.Result) > 0 {
		return json.Unmarshal(answer.Result, out)
	}
	return nil
}

// stream reads signal-cli SSE events continuously, reconnecting with backoff.
func (a *account) stream(ctx context.Context) {
	defer close(a.done)
	failed := 0
	for ctx.Err() == nil {
		began := time.Now()
		err := a.read(ctx)
		if ctx.Err() != nil {
			return
		}
		// Reset backoff after healthy stream uptime.
		if time.Since(began) > time.Minute {
			failed = 0
		}
		failed++
		a.link.Log().Warn().Err(err).Msg("signal-cli SSE stream disconnected")
		if !wire.Sleep(ctx, wire.Backoff(failed, time.Minute)) {
			return
		}
	}
}

// read consumes one SSE connection until EOF or health-check failure.
func (a *account) read(ctx context.Context) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	a.touch()
	go a.watch(ctx, cancel)
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, a.base+"/api/v1/events?account="+url.QueryEscape(a.number), nil)
	if err != nil {
		return err
	}
	request.Header.Set("Accept", "text/event-stream")
	response, err := a.client.Do(request)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	if response.StatusCode/100 != 2 {
		return fmt.Errorf("signal-cli returned HTTP %s", response.Status)
	}
	lines := bufio.NewScanner(response.Body)
	lines.Buffer(make([]byte, 0, 64<<10), 16<<20)
	var data strings.Builder
	for lines.Scan() {
		line := lines.Text()
		// Heartbeat comments and events both refresh liveness.
		a.touch()
		switch {
		case strings.HasPrefix(line, "data:"):
			data.WriteString(strings.TrimPrefix(strings.TrimPrefix(line, "data:"), " "))
		case line == "" && data.Len() > 0:
			a.took([]byte(data.String()))
			data.Reset()
		}
	}
	if err := lines.Err(); err != nil {
		return err
	}
	return io.EOF
}

// touch records recent stream activity.
func (a *account) touch() {
	a.mu.Lock()
	a.heard = time.Now()
	a.mu.Unlock()
}

// watch polls /api/v1/check when the SSE stream goes quiet and cancels it if unresponsive.
func (a *account) watch(ctx context.Context, end context.CancelFunc) {
	tick := time.NewTicker(checkEvery)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
		a.mu.Lock()
		quiet := time.Since(a.heard)
		a.mu.Unlock()
		if quiet < staleAfter {
			continue
		}
		checking, cancel := context.WithTimeout(ctx, 10*time.Second)
		err := wire.JSON(checking, a.client, http.MethodGet, a.base+"/api/v1/check", nil, nil, nil)
		cancel()
		if ctx.Err() != nil {
			return
		}
		if err != nil {
			a.link.Log().Warn().Err(err).Msg("signal-cli unresponsive during quiet stream; reconnecting")
			end()
			return
		}
		a.touch()
	}
}

// dataMessage represents a Signal message payload from signal-cli.
type dataMessage struct {
	Timestamp int64  `json:"timestamp"`
	Message   string `json:"message"`
	Group     *struct {
		ID   string `json:"groupId"`
		Name string `json:"groupName"`
	} `json:"groupInfo"`
	Attachments []struct {
		ID       string `json:"id"`
		Type     string `json:"contentType"`
		Filename string `json:"filename"`
		Size     int64  `json:"size"`
		Voice    bool   `json:"voiceNote"`
	} `json:"attachments"`
	Mentions []struct {
		Start  int    `json:"start"`
		Length int    `json:"length"`
		Number string `json:"number"`
		UUID   string `json:"uuid"`
		Name   string `json:"name"`
	} `json:"mentions"`
	// Quoted message reference and author metadata.
	Quote *struct {
		ID          int64  `json:"id"`
		Number      string `json:"authorNumber"`
		UUID        string `json:"authorUuid"`
		ACI         string `json:"authorAci"`
		ServiceID   string `json:"authorServiceId"`
		Author      string `json:"author"`
		Name        string `json:"authorName"`
		ProfileName string `json:"authorProfileName"`
		Text        string `json:"text"`
	} `json:"quote"`
	// Emoji reaction add/remove payload.
	Reaction *struct {
		Emoji     string `json:"emoji"`
		Number    string `json:"targetAuthorNumber"`
		UUID      string `json:"targetAuthorUuid"`
		Author    string `json:"targetAuthor"`
		Timestamp int64  `json:"targetSentTimestamp"`
		Remove    bool   `json:"isRemove"`
	} `json:"reaction"`
	// Remote delete timestamp.
	RemoteDelete *struct {
		Timestamp int64 `json:"timestamp"`
	} `json:"remoteDelete"`
}

// event represents a signal-cli SSE envelope.
type event struct {
	Envelope struct {
		Source       string `json:"source"`
		SourceNumber string `json:"sourceNumber"`
		SourceUUID   string `json:"sourceUuid"`
		SourceName   string `json:"sourceName"`
		Timestamp    int64  `json:"timestamp"`
		Story        *struct {
		} `json:"storyMessage"`
		Data *dataMessage `json:"dataMessage"`
		Edit *struct {
			Target int64        `json:"targetSentTimestamp"`
			Data   *dataMessage `json:"dataMessage"`
		} `json:"editMessage"`
		// Synced message sent from another linked device.
		Sync *struct {
			Sent *sentMessage `json:"sentMessage"`
		} `json:"syncMessage"`
	} `json:"envelope"`
}

// sentMessage extends dataMessage with sync destination fields.
type sentMessage struct {
	dataMessage
	Destination       string `json:"destination"`
	DestinationNumber string `json:"destinationNumber"`
}

// messageID formats a Signal message ID as "<timestamp>|<author>".
func messageID(timestamp int64, author string) string {
	return strconv.FormatInt(timestamp, 10) + "|" + author
}

// parseID splits a "<timestamp>|<author>" message ID.
func parseID(id string) (int64, string) {
	stamp, author, _ := strings.Cut(id, "|")
	timestamp, _ := strconv.ParseInt(stamp, 10, 64)
	return timestamp, author
}

// took parses an SSE envelope and dispatches messages, edits, deletions, and reactions.
func (a *account) took(data []byte) {
	var e event
	if json.Unmarshal(data, &e) != nil {
		return
	}
	envelope, m := e.Envelope, e.Envelope.Data
	a.learn(envelope.SourceNumber, envelope.SourceUUID)
	// Edits carry the original message timestamp in targetSentTimestamp.
	var changed int64
	if edit := envelope.Edit; m == nil && edit != nil && edit.Data != nil {
		m, changed = edit.Data, edit.Target
	}
	own := false
	if sync := envelope.Sync; m == nil && sync != nil && sync.Sent != nil {
		sent := sync.Sent
		toSelf := strs.Filled(sent.DestinationNumber, sent.Destination) == a.number
		if !toSelf && (sent.Group == nil || sent.Group.ID == "") || a.ours(sent.Timestamp) {
			return
		}
		m, own = &sent.dataMessage, true
	}
	if m == nil || envelope.Story != nil && a.link.Config.GetBool(signalconfig.IgnoreStories) {
		return
	}
	sender := strs.Filled(envelope.SourceNumber, envelope.Source, envelope.SourceUUID)
	if sender == "" || sender == a.number && !own {
		return
	}
	from := gateway.Person{ID: sender, Name: envelope.SourceName}
	for _, alias := range []string{envelope.SourceNumber, envelope.SourceUUID} {
		if alias != "" && alias != sender {
			from.Aliases = append(from.Aliases, alias)
		}
	}
	place := gateway.Chat{ID: sender, Kind: gateway.Direct, Title: envelope.SourceName}
	if m.Group != nil && m.Group.ID != "" {
		place = gateway.Chat{ID: groupPrefix + m.Group.ID, Kind: gateway.Group, Title: m.Group.Name}
	}
	// Remote deletes identify the deleted message by target timestamp.
	if gone := m.RemoteDelete; gone != nil {
		if gone.Timestamp != 0 {
			a.link.Receive(gateway.Message{ID: messageID(gone.Timestamp, sender), Chat: place, From: from, Withdrawn: true})
		}
		return
	}
	// Reactions identify their target message by timestamp and resolved author.
	if reaction := m.Reaction; reaction != nil {
		author := strs.Filled(reaction.Number, a.numberOf(strs.Filled(reaction.UUID, reaction.Author)), reaction.Author, reaction.UUID)
		if reaction.Emoji != "" && reaction.Timestamp != 0 && author != "" {
			a.link.Receive(gateway.Message{Chat: place, From: from, Reaction: &gateway.Reaction{
				Message: messageID(reaction.Timestamp, author), Emoji: reaction.Emoji, Removed: reaction.Remove}})
		}
		return
	}
	timestamp := m.Timestamp
	if timestamp == 0 {
		timestamp = envelope.Timestamp
	}
	out := gateway.Message{ID: messageID(timestamp, sender), Chat: place, From: from, Time: time.UnixMilli(timestamp),
		Mentioned: place.Kind == gateway.Direct}
	if changed != 0 {
		out.ID, out.Edited = messageID(changed, sender), true
	}
	// Replace U+FFFC mention placeholders: strip self-mentions and expand others.
	text := m.Message
	names := make([]string, 0, len(m.Mentions))
	for _, mention := range m.Mentions {
		if a.self(strs.Filled(mention.Number, mention.UUID)) {
			out.Mentioned = true
			names = append(names, "")
			continue
		}
		names = append(names, "@"+strs.Filled(mention.Name, mention.Number, mention.UUID))
	}
	for _, name := range names {
		text = strings.Replace(text, placeholder, name, 1)
	}
	// Also match and strip literal @number or @UUID self-mentions.
	dropped := slices.Contains(names, "")
	for _, called := range a.selves() {
		if written := regexp.MustCompile(regexp.QuoteMeta("@"+called) + `\b`); written.MatchString(text) {
			out.Mentioned, dropped = true, true
			text = written.ReplaceAllString(text, "")
		}
	}
	if dropped {
		text = strings.ReplaceAll(text, "  ", " ")
	}
	out.Text = strings.TrimSpace(text)
	if quote := m.Quote; quote != nil {
		// Resolve quoted author and determine whether the quoted message is from this bot.
		id := strs.Filled(quote.UUID, quote.ACI, quote.ServiceID)
		author := strs.Filled(quote.Number, a.numberOf(strs.Filled(id, quote.Author)), quote.Author, id)
		out.Reply = &gateway.Quote{ID: messageID(quote.ID, author), From: gateway.Person{ID: author, Name: strs.Filled(quote.Name,
			quote.ProfileName)}, Text: quote.Text, Own: a.ours(quote.ID) || !own && a.self(author)}
		out.Mentioned = out.Mentioned || out.Reply.Own
	}
	for _, attachment := range m.Attachments {
		// Skip attachments missing a fetchable ID.
		if attachment.ID == "" {
			continue
		}
		kind := gateway.KindOf(attachment.Filename)
		switch family, _, _ := strings.Cut(attachment.Type, "/"); {
		case attachment.Voice:
			kind = gateway.Voice
		case kind != gateway.Document:
		case family == "image":
			kind = gateway.Image
		case family == "audio":
			kind = gateway.Audio
		case family == "video":
			kind = gateway.Video
		}
		out.Files = append(out.Files, gateway.File{Kind: kind, ID: attachment.ID, Name: attachment.Filename, MIME: attachment.Type,
			Size: attachment.Size})
	}
	if out.Text == "" && len(out.Files) == 0 {
		return
	}
	a.link.Receive(out)
}

// target sets groupId or recipient on params, resolving UUIDs when reach is true.
func (a *account) target(ctx context.Context, place gateway.Chat, params map[string]any, reach bool) map[string]any {
	switch group, ok := strings.CutPrefix(place.ID, groupPrefix); {
	case ok:
		params["groupId"] = group
	case reach:
		params["recipient"] = []string{a.recipient(ctx, place.ID)}
	default:
		params["recipient"] = []string{place.ID}
	}
	return params
}

// learn records a bidirectional phone number and Signal UUID mapping.
func (a *account) learn(number, id string) {
	if number == "" || id == "" || number == id {
		return
	}
	a.mu.Lock()
	a.ids[number], a.numbers[id] = id, number
	a.mu.Unlock()
}

// numberOf returns the mapped phone number for id, or empty if unknown.
func (a *account) numberOf(id string) string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.numbers[id]
}

// selves returns the account phone number and its Signal UUID if known.
func (a *account) selves() []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	out := []string{a.number}
	if id := a.ids[a.number]; id != "" {
		out = append(out, id)
	}
	return out
}

// self reports whether who matches the account number or UUID.
func (a *account) self(who string) bool {
	if who == "" {
		return false
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	return who == a.number || who == a.ids[a.number]
}

// sending records an outbound send timestamp, bounding cache size to sentKept.
func (a *account) sending(stamp int64) {
	if stamp == 0 {
		return
	}
	a.mu.Lock()
	a.sent = append(a.sent, stamp)
	if len(a.sent) > sentKept {
		a.sent = slices.Delete(a.sent, 0, len(a.sent)-sentKept)
	}
	a.mu.Unlock()
}

// ours reports whether stamp matches a message sent by this instance.
func (a *account) ours(stamp int64) bool {
	if stamp == 0 {
		return false
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	return slices.Contains(a.sent, stamp)
}

// recipient resolves a phone number to a Signal UUID, refreshing contacts at most once per askedFor.
func (a *account) recipient(ctx context.Context, number string) string {
	if !strings.HasPrefix(number, "+") {
		return number
	}
	a.mu.Lock()
	id, known := a.ids[number]
	fresh := time.Since(a.asked[number]) < askedFor
	if !known && !fresh {
		a.asked[number] = time.Now()
	}
	a.mu.Unlock()
	if known {
		return id
	}
	if fresh {
		return number
	}
	a.contacts(ctx)
	a.mu.Lock()
	defer a.mu.Unlock()
	return strs.Filled(a.ids[number], number)
}

// contact represents a signal-cli listContacts entry.
type contact struct {
	Number    string `json:"number"`
	UUID      string `json:"uuid"`
	ServiceID string `json:"serviceId"`
	Name      string `json:"name"`
	Profile   *struct {
		Given     string `json:"givenName"`
		Family    string `json:"familyName"`
		ServiceID string `json:"serviceId"`
	} `json:"profile"`
}

// id returns the contact's UUID or service ID.
func (c contact) id() string {
	if c.Profile != nil {
		return strs.Filled(c.UUID, c.ServiceID, c.Profile.ServiceID)
	}
	return strs.Filled(c.UUID, c.ServiceID)
}

// contacts fetches signal-cli contacts and updates phone-to-UUID mappings.
func (a *account) contacts(ctx context.Context) []contact {
	var found []contact
	if err := a.call(ctx, "listContacts", map[string]any{"allRecipients": true}, &found); err != nil {
		a.link.Log().Debug().Err(err).Msg("Failed to list signal-cli contacts")
		return nil
	}
	for _, each := range found {
		a.learn(each.Number, each.id())
	}
	return found
}

// Fetch downloads an attachment by ID, remuxing raw AAC voice notes into M4A when possible.
func (a *account) Fetch(ctx context.Context, file gateway.File) (io.ReadCloser, error) {
	var found struct {
		Data string `json:"data"`
	}
	// Handle both raw base64 string and {"data": "..."} response formats.
	var raw json.RawMessage
	if err := a.call(ctx, "getAttachment", map[string]any{"id": file.ID}, &raw); err != nil {
		return nil, err
	}
	if json.Unmarshal(raw, &found) != nil || found.Data == "" {
		json.Unmarshal(raw, &found.Data)
	}
	data, err := base64.StdEncoding.DecodeString(found.Data)
	if err != nil {
		return nil, fmt.Errorf("Failed to decode signal-cli attachment: %w", err)
	}
	if contained, ok := a.contained(ctx, file, data); ok {
		data = contained
	}
	return io.NopCloser(bytes.NewReader(data)), nil
}

// contained wraps raw AAC audio in an M4A container via ffmpeg when available.
func (a *account) contained(ctx context.Context, file gateway.File, data []byte) ([]byte, bool) {
	family, _, _ := strings.Cut(file.MIME, "/")
	sound := file.Kind == gateway.Voice || file.Kind == gateway.Audio || family == "audio"
	if a.sounds == nil || !sound || speech.Container(data[:min(len(data), 12)]) != "aac" {
		return nil, false
	}
	job := a.sounds.Job(a.link.Config)
	ffmpeg := job.FFmpeg(ctx)
	if ffmpeg == "" {
		return nil, false
	}
	dir, err := os.MkdirTemp(job.Scratch(), "icebath-signal-")
	if err != nil {
		return nil, false
	}
	defer os.RemoveAll(dir)
	in, out := filepath.Join(dir, "in.aac"), filepath.Join(dir, "out.m4a")
	if err := os.WriteFile(in, data, 0o600); err != nil {
		return nil, false
	}
	argv := []string{ffmpeg, "-v", "error", "-y", "-i", in, "-c:a", "copy", "-movflags", "+faststart", out}
	if captured, err := speech.Run(ctx, argv, remuxLimit, job.Environ(nil)); err != nil {
		a.link.Log().Warn().Str("error", strs.Head(speech.Detail(captured, err), 300)).
			Msg("Failed to remux Signal AAC voice note; using raw audio")
		return nil, false
	}
	made, err := os.ReadFile(out)
	return made, err == nil && len(made) > 0
}

// Send delivers text, styles, mentions, quotes, and attachments.
func (a *account) Send(ctx context.Context, place gateway.Chat, out gateway.Outgoing) (gateway.Sent, error) {
	return a.send(ctx, place, out, 0)
}

// send posts a message or edit, chunking attachments up to batchFiles per RPC call.
func (a *account) send(ctx context.Context, place gateway.Chat, out gateway.Outgoing, edit int64) (gateway.Sent, error) {
	if edit == 0 {
		a.unshow(ctx, place)
	}
	paths, made, err := a.attached(ctx, out.Files)
	defer func() {
		for _, path := range made {
			os.Remove(path)
		}
	}()
	if err != nil {
		return gateway.Sent{}, err
	}
	batches := [][]string{nil}
	if len(paths) > 0 {
		batches = slices.Collect(slices.Chunk(paths, batchFiles))
	}
	text, marks := ranges(out.Text)
	var sent gateway.Sent
	for i, batch := range batches {
		params := a.target(ctx, place, map[string]any{"message": ""}, true)
		if i == 0 {
			params["message"] = text
			if len(marks) > 0 {
				params["textStyle"] = marks
			}
			if calls := mentioned(text, out.Mentions); len(calls) > 0 {
				params["mention"] = calls
			}
			if stamp, author := parseID(out.Reply); stamp != 0 && author != "" {
				params["quoteTimestamp"], params["quoteAuthor"] = stamp, author
			}
			if edit != 0 {
				params["editTimestamp"] = edit
			}
		}
		if len(batch) > 0 {
			params["attachments"] = batch
		}
		id, err := a.post(ctx, place, params, len(batch))
		if err != nil {
			return sent, err
		}
		if edit == 0 {
			a.dated(id)
		}
		sent.IDs = append(sent.IDs, id)
	}
	return sent, nil
}

// attached prepares local attachment paths, downloading remote files temporarily and enforcing fileLimit.
func (a *account) attached(ctx context.Context, files []gateway.File) (paths, made []string, err error) {
	for _, file := range files {
		called := strs.Filled(file.Name, "File")
		if file.Name == "" && file.Path != "" {
			called = filepath.Base(file.Path)
		}
		large := gateway.Refuse(fmt.Errorf("%s exceeds Signal's %s file size limit.", called, strs.Size(fileLimit)))
		path := file.Path
		if path == "" {
			if file.Size > fileLimit {
				return paths, made, large
			}
			// Download remote files locally for signal-cli.
			if path, err = a.fetched(ctx, file); err != nil {
				return paths, made, err
			}
			made = append(made, path)
		}
		if info, failed := os.Stat(path); failed == nil && info.Size() > fileLimit {
			return paths, made, large
		}
		paths = append(paths, path)
	}
	return paths, made, nil
}

// post sends a single Signal RPC message, enforcing the attachment rate-limit bucket and inspecting per-recipient results.
func (a *account) post(ctx context.Context, place gateway.Chat, params map[string]any, files int) (string, error) {
	allowance := a.budget()
	for try := 1; ; try++ {
		if files > 0 {
			if wait := allowance.wait(files); wait >= noticeAfter {
				a.notice(ctx, place, wait)
			}
			if err := allowance.take(ctx, files); err != nil {
				return "", err
			}
		}
		var sent struct {
			Timestamp int64 `json:"timestamp"`
			Results   []struct {
				Type    string `json:"type"`
				Address struct {
					Number string `json:"number"`
					UUID   string `json:"uuid"`
				} `json:"recipientAddress"`
				After float64 `json:"retryAfterSeconds"`
			} `json:"results"`
		}
		err := a.request(ctx, "send", params, &sent, max(callLimit, time.Duration(files)*perFile))
		for _, result := range sent.Results {
			if err == nil && result.Type == "RATE_LIMIT_FAILURE" {
				err = &throttled{err: errors.New("Signal rate-limited the message."),
					after: time.Duration(result.After * float64(time.Second))}
			}
		}
		if limited, ok := errors.AsType[*throttled](err); ok && files > 0 {
			allowance.refused(limited.after)
			if try < sendTries {
				a.link.Log().Warn().Str("chat", place.ID).Int("files", files).Dur("after", limited.after).
					Msg("Signal rate-limited attachments; waiting for quota")
				continue
			}
		}
		if err != nil {
			return "", err
		}
		allowance.spent(files)
		a.sending(sent.Timestamp)
		var missed []string
		for _, result := range sent.Results {
			a.learn(result.Address.Number, result.Address.UUID)
			if result.Type != "" && result.Type != "SUCCESS" {
				missed = append(missed, strs.Filled(result.Address.Number, result.Address.UUID)+" "+strings.ToLower(result.Type))
			}
		}
		if len(missed) > 0 && len(missed) == len(sent.Results) {
			err := fmt.Errorf("Signal failed to deliver message to all recipients: %s.", strings.Join(missed, ", "))
			// Unregistered recipients cannot succeed on retry: the chat is lost for good.
			if strings.Contains(strings.Join(missed, " "), "unregistered") {
				return "", gateway.RefuseGone(err)
			}
			return "", err
		}
		if len(missed) > 0 {
			a.link.Log().Warn().Str("chat", place.ID).Str("missed", strings.Join(missed, ", ")).
				Msg("Signal failed to deliver message to some group recipients")
		}
		return messageID(sent.Timestamp, a.number), nil
	}
}

// notice sends a throttled delay notice when attachment quota wait exceeds noticeAfter.
func (a *account) notice(ctx context.Context, place gateway.Chat, wait time.Duration) {
	a.mu.Lock()
	if time.Since(a.noticed[place.ID]) < noticeEvery {
		a.mu.Unlock()
		return
	}
	a.noticed[place.ID] = time.Now()
	a.mu.Unlock()
	text := "More files are on the way; Signal limits attachment bursts, so the rest will arrive in about " +
		strs.About(wait) + "."
	var sent struct {
		Timestamp int64 `json:"timestamp"`
	}
	if err := a.call(ctx, "send", a.target(ctx, place, map[string]any{"message": text}, true), &sent); err != nil {
		a.link.Log().Warn().Str("chat", place.ID).Err(err).Msg("Failed to send Signal attachment delay notice")
		return
	}
	a.sending(sent.Timestamp)
}

// unshow cancels the active typing indicator before sending a message.
func (a *account) unshow(ctx context.Context, place gateway.Chat) {
	a.mu.Lock()
	shown := a.shown[place.ID]
	delete(a.shown, place.ID)
	a.mu.Unlock()
	if !shown {
		return
	}
	if err := a.call(ctx, "sendTyping", a.target(ctx, place, map[string]any{"stop": true}, true), nil); err != nil {
		a.link.Log().Debug().Str("chat", place.ID).Err(err).Msg("Failed to stop Signal typing indicator")
	}
}

// fetched downloads a remote attachment into the profile's outgoing folder.
func (a *account) fetched(ctx context.Context, file gateway.File) (string, error) {
	body, _, err := a.link.Open(ctx, file)
	if err != nil {
		return "", err
	}
	defer body.Close()
	folder := filepath.Join(a.link.Folder(), "outgoing")
	if err := os.MkdirAll(folder, 0o700); err != nil {
		return "", err
	}
	path := filepath.Join(folder, strs.Random(8)+"-"+strs.Filled(filepath.Base(file.Name), "file"))
	out, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return "", err
	}
	_, err = io.Copy(out, body)
	if closing := out.Close(); err == nil {
		err = closing
	}
	if err != nil {
		os.Remove(path)
		return "", err
	}
	return path, nil
}

// Edit updates a sent Signal message within Signal's 24-hour and 10-edit limits.
func (a *account) Edit(ctx context.Context, place gateway.Chat, id string, out gateway.Outgoing) error {
	stamp, _ := parseID(id)
	if stamp == 0 {
		return gateway.Refuse(errors.New("Signal requires a valid send timestamp to edit a message."))
	}
	a.mu.Lock()
	a.aged()
	// Use local send time when tracked, otherwise fall back to message timestamp.
	known := a.edits[stamp]
	if known == nil {
		known = &change{at: time.UnixMilli(stamp)}
	}
	at, count := known.at, known.count
	a.mu.Unlock()
	if time.Since(at) > editsWithin {
		return gateway.Refuse(errors.New("Signal does not allow editing messages older than 24 hours."))
	}
	if count >= editsMost {
		return gateway.Refuse(fmt.Errorf("Signal allows at most %d edits per message.", editsMost))
	}
	out.Reply = ""
	if _, err := a.send(ctx, place, out, stamp); err != nil {
		return err
	}
	a.mu.Lock()
	if a.edits[stamp] == nil {
		a.edits[stamp] = &change{at: at}
	}
	a.edits[stamp].count++
	a.mu.Unlock()
	return nil
}

// change tracks send time and edit count for an outbound message.
type change struct {
	at    time.Time
	count int
}

// dated records the send time of an outbound message.
func (a *account) dated(id string) {
	stamp, _ := parseID(id)
	if stamp == 0 {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	a.aged()
	a.edits[stamp] = &change{at: time.Now()}
}

// aged prunes edit tracking entries older than editsWithin (caller holds a.mu).
func (a *account) aged() {
	for sent, known := range a.edits {
		if time.Since(known.at) > editsWithin {
			delete(a.edits, sent)
		}
	}
}

// Delete remotely deletes an outbound Signal message.
func (a *account) Delete(ctx context.Context, place gateway.Chat, id string) error {
	stamp, _ := parseID(id)
	return a.call(ctx, "remoteDelete", a.target(ctx, place, map[string]any{"targetTimestamp": stamp}, true), nil)
}

// Typing sends a typing indicator, backing off per chat after repeated failures.
func (a *account) Typing(ctx context.Context, place gateway.Chat) error {
	a.mu.Lock()
	resting := time.Now().Before(a.resting[place.ID])
	a.mu.Unlock()
	if resting {
		return nil
	}
	err := a.call(ctx, "sendTyping", a.target(ctx, place, map[string]any{}, true), nil)
	a.mu.Lock()
	defer a.mu.Unlock()
	if err == nil {
		delete(a.unshown, place.ID)
		delete(a.resting, place.ID)
		a.shown[place.ID] = true
		return nil
	}
	a.unshown[place.ID]++
	if failed := a.unshown[place.ID]; failed >= unshownLimit {
		a.resting[place.ID] = time.Now().Add(min(time.Minute, 16*time.Second<<min(failed-unshownLimit, 2)))
	}
	return err
}

func (a *account) React(ctx context.Context, place gateway.Chat, id, emoji string) error {
	return a.reaction(ctx, place, id, emoji, false)
}

func (a *account) Unreact(ctx context.Context, place gateway.Chat, id, emoji string) error {
	return a.reaction(ctx, place, id, emoji, true)
}

func (a *account) reaction(ctx context.Context, place gateway.Chat, id, emoji string, remove bool) error {
	stamp, author := parseID(id)
	if stamp == 0 || author == "" {
		return gateway.Refuse(fmt.Errorf("Invalid Signal message ID %q.", id))
	}
	return a.call(ctx, "sendReaction", a.target(ctx, place, map[string]any{"emoji": emoji, "targetAuthor": author, "targetTimestamp": stamp,
		"remove": remove}, false), nil)
}

// Describe returns chat metadata for a Signal group or contact.
func (a *account) Describe(ctx context.Context, id string) (gateway.Chat, error) {
	if strings.HasPrefix(id, groupPrefix) {
		groups, err := a.Chats(ctx)
		if err != nil {
			return gateway.Chat{}, err
		}
		for _, group := range groups {
			if group.ID == id {
				return group, nil
			}
		}
		return gateway.Chat{}, gateway.Refuse(fmt.Errorf("Signal account is not in group %s.", strings.TrimPrefix(id, groupPrefix)))
	}
	place := gateway.Chat{ID: id, Kind: gateway.Direct}
	for _, each := range a.contacts(ctx) {
		if each.Number == id || each.id() == id {
			place.Title = each.Name
			if profile := each.Profile; place.Title == "" && profile != nil {
				place.Title = strings.TrimSpace(profile.Given + " " + profile.Family)
			}
			break
		}
	}
	return place, nil
}

// Chats lists Signal groups the account belongs to.
func (a *account) Chats(ctx context.Context) ([]gateway.Chat, error) {
	var groups []struct {
		ID   string `json:"id"`
		Name string `json:"name"`
	}
	if err := a.call(ctx, "listGroups", map[string]any{}, &groups); err != nil {
		return nil, err
	}
	out := make([]gateway.Chat, 0, len(groups))
	for _, group := range groups {
		out = append(out, gateway.Chat{ID: groupPrefix + group.ID, Kind: gateway.Group, Title: group.Name})
	}
	return out, nil
}

// Confidential reports that a direct chat here reaches only the person in it (a chat with one contact; groups arrive as group chats), so /login may post a sign-in link and code
// there.
func (a *account) Confidential(chat gateway.Chat) bool { return chat.Kind == gateway.Direct }
