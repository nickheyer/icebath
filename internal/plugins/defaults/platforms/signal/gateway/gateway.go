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

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/gateway"
	"github.com/nickheyer/icebath/v2/internal/gateway/markup"
	"github.com/nickheyer/icebath/v2/internal/gateway/wire"
	signalconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/platforms/signal/config"
	"github.com/nickheyer/icebath/v2/internal/speech"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// messageLimit is Signal's 2,000 character limit for a message's text, past which Signal sends the text as a file. The host splits a
// longer reply into several messages.
const messageLimit = 2000

// Longest a call of signal-cli may take, and how much longer a send may take for each file it carries
const (
	callLimit = 60 * time.Second
	perFile   = 5 * time.Second
)

// Most changes of a message Signal shows, and how long after it was sent it shows them, which is as long as they are counted
const (
	editsMost   = 10
	editsWithin = 24 * time.Hour
)

// Largest file Signal takes, how many files one message carries, and how long ffmpeg may take to put a voice message in a file of its
// own
const (
	fileLimit  = 100 << 20
	batchFiles = 32
	remuxLimit = 10 * time.Second
)

// Signal's budget of the files an account sends: how many it may send at once, how long each takes to come back until Signal says
// otherwise, how often a send it turned away for sending too many is made, and how long a wait for the budget is before the chat is told
// of it, at most once in so long
const (
	budgetSize  = 50
	budgetEvery = 4 * time.Second
	sendTries   = 2
	noticeAfter = 10 * time.Second
	noticeEvery = 5 * time.Minute
)

// The code signal-cli gives a call Signal turned away for sending too much
const rateLimited = -5

// The words in which signal-cli names how long to wait before more is sent
var retryAfter = regexp.MustCompile(`(?i)retry after (\d+(?:\.\d+)?)\s*second`)

// The budget of files of each account by its number, kept across connections as Signal keeps it
var (
	budgeting sync.Mutex
	budgets   = map[string]*budget{}
)

// Signal's budget of the files an account sends, as tokens a file takes one of: they come back at a pace, one each 4 s until a refusal
// of Signal's tells another, and none are counted back for the time an upload took
type budget struct {
	mu     sync.Mutex
	tokens float64
	// Tokens that come back each second, and when they were last counted
	pace float64
	at   time.Time
}

// The budget of files of the account, a full one the first time
func (a *account) budget() *budget {
	budgeting.Lock()
	defer budgeting.Unlock()
	known := budgets[a.number]
	if known == nil {
		known = &budget{tokens: budgetSize, pace: 1 / budgetEvery.Seconds(), at: time.Now()}
		budgets[a.number] = known
	}
	return known
}

// How long until the budget holds so many tokens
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

// Waits until the budget holds so many tokens, which the send then spends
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

// Spends the tokens of the files a send carried, none counted back for the time it took
func (k *budget) spent(files int) {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.tokens, k.at = max(0, k.tokens-float64(files)), time.Now()
}

// Signal turned a send away for sending too many files: the budget is spent, and comes back at the pace Signal named, one token each
// so long, where it named one
func (k *budget) refused(after time.Duration) {
	k.mu.Lock()
	defer k.mu.Unlock()
	if after > 0 {
		k.pace = 1 / after.Seconds()
	}
	k.tokens, k.at = 0, time.Now()
}

// A call Signal turned away for sending too much, with how long it said to wait before one more is sent, zero where it said nothing
type throttled struct {
	err   error
	after time.Duration
}

func (t *throttled) Error() string { return t.err.Error() }

func (t *throttled) Unwrap() error { return t.err }

// Whether signal-cli says Signal turned a call away for sending too much, and how long it said to wait: the longest any recipient was
// told, otherwise what its words name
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
	if found := retryAfter.FindStringSubmatch(message); after == 0 && found != nil {
		if seconds, err := strconv.ParseFloat(found[1], 64); err == nil {
			after = time.Duration(seconds * float64(time.Second))
		}
	}
	return after, true
}

// How long the stream of events may tell nothing before signal-cli is asked whether it still answers, and how often that is looked at
const (
	staleAfter = 2 * time.Minute
	checkEvery = 30 * time.Second
)

// How many of the messages sent from here are known by when they were sent, how long the contacts are not asked again for a number
// they did not know, and how many shows of writing may fail in a row in a chat before it is shown none for a while
const (
	sentKept     = 500
	askedFor     = 30 * time.Minute
	unshownLimit = 3
)

// Start of the id of a group as the host names chats, which tells it from a phone number
const groupPrefix = "group:"

// What stands in a message's text for a name that calls someone
const placeholder = "\U0000FFFC"

// Marks the rendering leaves around styled text, each followed by the letter of its style, which Send turns into Signal's ranges of style
const (
	styleOpen  = '\U0000E000'
	styleClose = '\U0000E001'
)

// Styles of Signal by the letters the rendering marks them with
var styles = map[rune]string{'B': "BOLD", 'I': "ITALIC", 'S': "STRIKETHROUGH", 'M': "MONOSPACE", 'P': "SPOILER"}

// A style's marks around text
func styled(letter rune) func(string) string {
	return func(inner string) string {
		return string(styleOpen) + string(letter) + inner + string(styleClose) + string(letter)
	}
}

// Markdown as text with the marks Send turns into Signal's styles
var dialect = markup.Dialect{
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

// The text without the marks of the rendering, and the ranges of style they stood for as Signal takes them: where each starts and how
// long it is in UTF-16 units, and its style
func ranges(text string) (string, []string) {
	var plain []rune
	var out []string
	open := map[rune][]int{}
	runes := []rune(text)
	for i := 0; i < len(runes); i++ {
		r := runes[i]
		if (r == styleOpen || r == styleClose) && i+1 < len(runes) && styles[runes[i+1]] != "" {
			letter := runes[i+1]
			at := len(utf16.Encode(plain))
			if r == styleOpen {
				open[letter] = append(open[letter], at)
			} else if starts := open[letter]; len(starts) > 0 {
				start := starts[len(starts)-1]
				open[letter] = starts[:len(starts)-1]
				if at > start {
					out = append(out, fmt.Sprintf("%d:%d:%s", start, at-start, styles[letter]))
				}
			}
			i++
			continue
		}
		plain = append(plain, r)
	}
	return string(plain), out
}

// The people the text calls by name as signal-cli takes them: where each call starts and how long it is in UTF-16 units, and whom it
// calls, which Signal then shows as their name. A name that goes on into more of a word is no call of that name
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

// Characters of the text as Signal counts them, the marks of the rendering left out
func measure(text string) int {
	plain, _ := ranges(text)
	return markup.UTF16(plain)
}

const hint = "You are on Signal. Bold, italic, struck text and code are shown as such, and text between two pairs of bars, ||like " +
	"this||, is hidden until tapped. Headings become bold lines, links are written out with their address and tables are shown as " +
	"plain text. Keep replies short and conversational. To send a file, put MEDIA:/absolute/path on its own line, and it is " +
	"attached to the reply."

// Registers Signal with the chat apps. The speech of the computer, when there is any, is what puts the voice messages people send in a
// file most that read sound take
func Register(registry *gateway.Registry, sounds *speech.Speech) {
	registry.Register(gateway.Platform{
		Name:      signalconfig.Name,
		Title:     "Signal",
		About:     "A Signal account kept by signal-cli",
		Limit:     messageLimit,
		MostFiles: batchFiles,
		Measure:   measure,
		Render:    func(markdown string) string { return markup.Render(markdown, dialect) },
		Hint:      hint,
		Access:    signalconfig.Shape,
		Ready:     func(cfg *config.Config) bool { return strings.TrimSpace(cfg.GetString(signalconfig.Account)) != "" },
		Connect: func(ctx context.Context, link *gateway.Link) (gateway.Connection, error) {
			return connect(ctx, link, sounds)
		},
	})
}

// A profile's Signal account as signal-cli serves it
type account struct {
	link   *gateway.Link
	base   string
	number string
	client *http.Client
	calls  atomic.Int64
	stop   context.CancelFunc
	done   chan struct{}
	// The speech of the computer, nil when it has none
	sounds *speech.Speech

	mu sync.Mutex
	// When the stream of events last told anything, which tells a stream that went dead from one with nothing to tell
	heard time.Time
	// When the messages the account sent from here were sent, the oldest first: a copy of one that comes back from the account's other
	// devices is no message of the user's, and a quote of one quotes the bot
	sent []int64
	// The id of Signal of each phone number and the number of each id, as people's messages and the contacts told them, and when the
	// contacts were last asked for a number they did not know
	ids, numbers map[string]string
	asked        map[string]time.Time
	// Shows of writing that failed in a row in each chat, and until when the chat is shown none
	unshown map[string]int
	resting map[string]time.Time
	// Chats shown writing that no message of the account followed yet, and when each chat was last told that files wait for the budget
	shown   map[string]bool
	noticed map[string]time.Time
	// When each message sent from here in the last day was sent and how often it was changed, by Signal's time of it
	edits map[int64]*change
}

// Checks that signal-cli answers and starts reading the messages it streams
func connect(ctx context.Context, link *gateway.Link, sounds *speech.Speech) (gateway.Connection, error) {
	a := &account{link: link, base: strings.TrimRight(link.Config.GetString(signalconfig.HTTPURL), "/"),
		number: strings.TrimSpace(link.Config.GetString(signalconfig.Account)), client: link.Client(0), done: make(chan struct{}),
		sounds: sounds, ids: map[string]string{}, numbers: map[string]string{}, asked: map[string]time.Time{}, unshown: map[string]int{},
		resting: map[string]time.Time{}, shown: map[string]bool{}, noticed: map[string]time.Time{}, edits: map[int64]*change{}}
	checking, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	if err := wire.JSON(checking, a.client, http.MethodGet, a.base+"/api/v1/check", nil, nil, nil); err != nil {
		return nil, fmt.Errorf("signal-cli does not answer at %s: %w. Start it with signal-cli daemon and the http option, or change "+
			"Address in /settings signal.", a.base, err)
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

// Calls a method of signal-cli for the account, the result read into out
func (a *account) call(ctx context.Context, method string, params map[string]any, out any) error {
	return a.request(ctx, method, params, out, callLimit)
}

// Calls a method of signal-cli for the account within the time given, the result read into out. A call Signal turned away for sending
// too much fails as throttled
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
		return fmt.Errorf("signal-cli could not be reached: %w", err)
	}
	if answer.Error != nil {
		err := fmt.Errorf("Signal refused %s: %s", method, answer.Error.Message)
		if after, ok := throttling(answer.Error.Code, answer.Error.Message, answer.Error.Data); ok {
			return &throttled{err: err, after: after}
		}
		// A user who is on no Signal, or a group the account left, is never reached however often it is tried
		if said := strings.ToLower(answer.Error.Message); strings.Contains(said, "unregistered") || strings.Contains(said, "not a member") ||
			strings.Contains(said, "group not found") {
			return gateway.Refuse(err)
		}
		return err
	}
	if out != nil && len(answer.Result) > 0 {
		return json.Unmarshal(answer.Result, out)
	}
	return nil
}

// Reads the events signal-cli streams until the connection ends, opening the stream again after a wait each time it falls
func (a *account) stream(ctx context.Context) {
	defer close(a.done)
	failed := 0
	for ctx.Err() == nil {
		began := time.Now()
		err := a.read(ctx)
		if ctx.Err() != nil {
			return
		}
		// A stream that held a while fell for a reason of the moment, so the next try comes soon
		if time.Since(began) > time.Minute {
			failed = 0
		}
		failed++
		a.link.Log().Warn().Err(err).Msg("The signal-cli stream dropped")
		if !wire.Sleep(ctx, wire.Backoff(failed, time.Minute)) {
			return
		}
	}
}

// Reads one stream of events to its end. A stream that told nothing for long is checked on, and taken for fallen when signal-cli does
// not answer the check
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
		return fmt.Errorf("signal-cli answered %s", response.Status)
	}
	lines := bufio.NewScanner(response.Body)
	lines.Buffer(make([]byte, 0, 64<<10), 16<<20)
	var data strings.Builder
	for lines.Scan() {
		line := lines.Text()
		// Any line, the comments that keep the stream open among them, says the stream is alive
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

// Notes that the stream told something
func (a *account) touch() {
	a.mu.Lock()
	a.heard = time.Now()
	a.mu.Unlock()
}

// Looks after a stream while it is read: one quiet for long has signal-cli asked whether it still answers, and is ended so it opens
// again when it does not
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
			a.link.Log().Warn().Err(err).Msg("signal-cli did not answer while its stream was quiet, so the stream is opened again")
			end()
			return
		}
		a.touch()
	}
}

// What a message of signal-cli carries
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
	// The message it answers: when that was sent, and its author by number, by id, or by either as signal-cli names authors, and by
	// the name they gave or the name of their profile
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
	// An emoji set on a message or taken off it: the message by when it was sent and by its author, by number, by id or by either
	Reaction *struct {
		Emoji     string `json:"emoji"`
		Number    string `json:"targetAuthorNumber"`
		UUID      string `json:"targetAuthorUuid"`
		Author    string `json:"targetAuthor"`
		Timestamp int64  `json:"targetSentTimestamp"`
		Remove    bool   `json:"isRemove"`
	} `json:"reaction"`
	// The message of the sender this one takes back, by when it was sent
	RemoteDelete *struct {
		Timestamp int64 `json:"timestamp"`
	} `json:"remoteDelete"`
}

// One event of signal-cli: a message, or one that replaces a message sent earlier, which it names by when that was sent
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
		// A copy of what the account's other devices sent
		Sync *struct {
			Sent *sentMessage `json:"sentMessage"`
		} `json:"syncMessage"`
	} `json:"envelope"`
}

// A message the account's other devices sent, with whom it went to
type sentMessage struct {
	dataMessage
	Destination       string `json:"destination"`
	DestinationNumber string `json:"destinationNumber"`
}

// The id the host knows a message by: when it was sent and who sent it, which Signal names a message by together
func messageID(timestamp int64, author string) string {
	return strconv.FormatInt(timestamp, 10) + "|" + author
}

// When a message was sent and who sent it, from the id the host knows it by
func parseID(id string) (int64, string) {
	stamp, author, _ := strings.Cut(id, "|")
	timestamp, _ := strconv.ParseInt(stamp, 10, 64)
	return timestamp, author
}

// Hands a message people wrote to the host, and an emoji they set on a message or took off it: receipts and stories are left out. Of
// what the account's other devices sent, what the user wrote to themselves and in groups is a message like any other, while a copy
// of what was sent from here is none
func (a *account) took(data []byte) {
	var e event
	if json.Unmarshal(data, &e) != nil {
		return
	}
	envelope, m := e.Envelope, e.Envelope.Data
	a.learn(envelope.SourceNumber, envelope.SourceUUID)
	// A message its writer changed comes as a new one that names the one it replaces, which the host knows it by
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
	// A message taken back names the one that is gone by when it was sent
	if gone := m.RemoteDelete; gone != nil {
		if gone.Timestamp != 0 {
			a.link.Receive(gateway.Message{ID: messageID(gone.Timestamp, sender), Chat: place, From: from, Withdrawn: true})
		}
		return
	}
	// An emoji set on a message or taken off it names the message as the host knows it, by when it was sent and the number of whoever
	// wrote it where that is known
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
	// A name that calls someone stands in the text as one placeholder: the account's own is dropped, any other written as the name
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
	// The account's number or id written out after an at sign, as some clients call it, is a call too, and is dropped as well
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
		// A message is known by the number of whoever wrote it where that is known, as the host knows the messages that arrive. In the
		// user's own chats, where they write as the account too, only what was sent from here is the bot's
		id := strs.Filled(quote.UUID, quote.ACI, quote.ServiceID)
		author := strs.Filled(quote.Number, a.numberOf(strs.Filled(id, quote.Author)), quote.Author, id)
		out.Reply = &gateway.Quote{ID: messageID(quote.ID, author), From: gateway.Person{ID: author, Name: strs.Filled(quote.Name,
			quote.ProfileName)}, Text: quote.Text, Own: a.ours(quote.ID) || !own && a.self(author)}
		out.Mentioned = out.Mentioned || out.Reply.Own
	}
	for _, attachment := range m.Attachments {
		// An attachment signal-cli gives no id of can't be fetched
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

// Who a call is about: the group of the chat, or the user, by their id of Signal where that is known and reach says the call goes to
// them, as it reaches a user who keeps their number to themselves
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

// Keeps the phone number and the id of Signal of a person together, as a message or the contacts told them
func (a *account) learn(number, id string) {
	if number == "" || id == "" || number == id {
		return
	}
	a.mu.Lock()
	a.ids[number], a.numbers[id] = id, number
	a.mu.Unlock()
}

// The phone number of an id of Signal, empty when it is not known
func (a *account) numberOf(id string) string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.numbers[id]
}

// The account's number, and its id of Signal where that is known
func (a *account) selves() []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	out := []string{a.number}
	if id := a.ids[a.number]; id != "" {
		out = append(out, id)
	}
	return out
}

// Whether a number or an id of Signal is the account's own
func (a *account) self(who string) bool {
	if who == "" {
		return false
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	return who == a.number || who == a.ids[a.number]
}

// Keeps when a message was sent from here, the oldest let go past the most kept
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

// Whether a message sent at the time was sent from here
func (a *account) ours(stamp int64) bool {
	if stamp == 0 {
		return false
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	return slices.Contains(a.sent, stamp)
}

// A person of a chat as calls reach them: by the id of Signal their number stands for, as their messages or the contacts told it, otherwise
// by the number. The contacts are asked once in a while for a number nothing told the id of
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

// A person the account knows of, as signal-cli lists them: by number, by id of Signal under one name or another, by name, and by the
// names of their profile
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

// The id of Signal of the contact, as signal-cli names it
func (c contact) id() string {
	if c.Profile != nil {
		return strs.Filled(c.UUID, c.ServiceID, c.Profile.ServiceID)
	}
	return strs.Filled(c.UUID, c.ServiceID)
}

// The people the account knows of, whose numbers and ids are kept together from then on. None when signal-cli would not list them
func (a *account) contacts(ctx context.Context) []contact {
	var found []contact
	if err := a.call(ctx, "listContacts", map[string]any{"allRecipients": true}, &found); err != nil {
		a.link.Log().Debug().Err(err).Msg("signal-cli would not list the contacts")
		return nil
	}
	for _, each := range found {
		a.learn(each.Number, each.id())
	}
	return found
}

// Reads the bytes of a file a user sent, which signal-cli keeps and hands out by its id. A voice message is AAC sound with no file
// around it, which most that read sound take only inside an MPEG-4 file: it comes in one, where ffmpeg can put it there
func (a *account) Fetch(ctx context.Context, file gateway.File) (io.ReadCloser, error) {
	var found struct {
		Data string `json:"data"`
	}
	// signal-cli answers with the bytes themselves in some versions and inside an object in others
	var raw json.RawMessage
	if err := a.call(ctx, "getAttachment", map[string]any{"id": file.ID}, &raw); err != nil {
		return nil, err
	}
	if json.Unmarshal(raw, &found) != nil || found.Data == "" {
		json.Unmarshal(raw, &found.Data)
	}
	data, err := base64.StdEncoding.DecodeString(found.Data)
	if err != nil {
		return nil, fmt.Errorf("signal-cli gave the file in a form that can't be read: %w", err)
	}
	if contained, ok := a.contained(ctx, file, data); ok {
		data = contained
	}
	return io.NopCloser(bytes.NewReader(data)), nil
}

// Sound that is AAC with no file around it, put in an MPEG-4 file as it is, false for other bytes or where there is no ffmpeg or it
// failed, the sound then read as it came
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
			Msg("A Signal voice message could not be wrapped in an MPEG-4 file, so the original file is used")
		return nil, false
	}
	made, err := os.ReadFile(out)
	return made, err == nil && len(made) > 0
}

// Posts the message with its files attached and its styles as Signal takes them, quoting the message it answers
func (a *account) Send(ctx context.Context, place gateway.Chat, out gateway.Outgoing) (gateway.Sent, error) {
	return a.send(ctx, place, out, 0)
}

// Sends a message, or a new text of the one sent at edit. Its files go as many to a message as Signal takes, the text, its styles and
// the quote with the first. A message of the account ends the show of writing in the chat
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

// The files of this computer a message carries, those named by an address fetched into the profile's folder first, which made names
// for the caller to delete once they were sent. A file larger than Signal takes is refused
func (a *account) attached(ctx context.Context, files []gateway.File) (paths, made []string, err error) {
	for _, file := range files {
		called := strs.Filled(file.Name, "The file")
		if file.Name == "" && file.Path != "" {
			called = filepath.Base(file.Path)
		}
		large := gateway.Refuse(fmt.Errorf("%s is larger than the %s Signal takes.", called, strs.Size(fileLimit)))
		path := file.Path
		if path == "" {
			if file.Size > fileLimit {
				return paths, made, large
			}
			// signal-cli attaches files of this computer, so one named by an address is fetched first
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

// Sends one message of the account and gives its id. The files it carries wait for the account's budget of files, a long wait told in
// the chat first, and a send Signal turned away for sending too many files is made once more once the budget allows. Signal tells how
// the message fared with each person it went to: one that reached nobody failed, and one that missed only some of a group is said in
// the log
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
				err = &throttled{err: errors.New("Signal turned the message away for sending too much."),
					after: time.Duration(result.After * float64(time.Second))}
			}
		}
		if limited, ok := errors.AsType[*throttled](err); ok && files > 0 {
			allowance.refused(limited.after)
			if try < sendTries {
				a.link.Log().Warn().Str("chat", place.ID).Int("files", files).Dur("after", limited.after).
					Msg("Signal turned files away for sending too many, so they wait for the budget")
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
			err := fmt.Errorf("Signal took the message and delivered it to nobody: %s.", strings.Join(missed, ", "))
			// A user who is on no Signal is never reached however often it is tried
			if strings.Contains(strings.Join(missed, " "), "unregistered") {
				return "", gateway.Refuse(err)
			}
			return "", err
		}
		if len(missed) > 0 {
			a.link.Log().Warn().Str("chat", place.ID).Str("missed", strings.Join(missed, ", ")).
				Msg("Signal did not deliver the message to everyone in the group")
		}
		return messageID(sent.Timestamp, a.number), nil
	}
}

// Tells the chat that the files of a reply wait for the account's budget of files, at most once in a while in a chat
func (a *account) notice(ctx context.Context, place gateway.Chat, wait time.Duration) {
	a.mu.Lock()
	if time.Since(a.noticed[place.ID]) < noticeEvery {
		a.mu.Unlock()
		return
	}
	a.noticed[place.ID] = time.Now()
	a.mu.Unlock()
	text := "More files are on the way. Signal lets an account send only so many files at a time, so the next come in about " +
		strs.About(wait) + "."
	var sent struct {
		Timestamp int64 `json:"timestamp"`
	}
	if err := a.call(ctx, "send", a.target(ctx, place, map[string]any{"message": text}, true), &sent); err != nil {
		a.link.Log().Warn().Str("chat", place.ID).Err(err).Msg("A Signal chat could not be notified about pending files")
		return
	}
	a.sending(sent.Timestamp)
}

// Ends the show of writing in a chat it was shown in, as a message of the account follows it
func (a *account) unshow(ctx context.Context, place gateway.Chat) {
	a.mu.Lock()
	shown := a.shown[place.ID]
	delete(a.shown, place.ID)
	a.mu.Unlock()
	if !shown {
		return
	}
	if err := a.call(ctx, "sendTyping", a.target(ctx, place, map[string]any{"stop": true}, true), nil); err != nil {
		a.link.Log().Debug().Str("chat", place.ID).Err(err).Msg("signal-cli did not stop showing that the account writes")
	}
}

// Keeps the bytes of a file named by an address in a file of the profile's folder until it was sent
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

// Changes the text of a message the account sent. Signal shows only so many changes of a message, and none of one sent more than a day
// ago: a change past those is refused, so what grows, a reply or the lines of tool progress, goes on in messages of its own
func (a *account) Edit(ctx context.Context, place gateway.Chat, id string, out gateway.Outgoing) error {
	stamp, _ := parseID(id)
	if stamp == 0 {
		return gateway.Refuse(errors.New("Signal identifies a message by its send time."))
	}
	a.mu.Lock()
	a.aged()
	// A message sent from here is as old as this computer's clock says, any other as old as Signal's id of it says
	known := a.edits[stamp]
	if known == nil {
		known = &change{at: time.UnixMilli(stamp)}
	}
	at, count := known.at, known.count
	a.mu.Unlock()
	if time.Since(at) > editsWithin {
		return gateway.Refuse(errors.New("Signal does not show edits to messages sent more than a day ago."))
	}
	if count >= editsMost {
		return gateway.Refuse(fmt.Errorf("Signal shows at most %d edits per message.", editsMost))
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

// A message sent from here: when, and how often it was changed since
type change struct {
	at    time.Time
	count int
}

// Notes when a message was sent from here, which its changes are counted from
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

// Lets go of the messages sent more than a day ago, which Signal shows no change of. The lock held
func (a *account) aged() {
	for sent, known := range a.edits {
		if time.Since(known.at) > editsWithin {
			delete(a.edits, sent)
		}
	}
}

// Takes back a message the account sent
func (a *account) Delete(ctx context.Context, place gateway.Chat, id string) error {
	stamp, _ := parseID(id)
	return a.call(ctx, "remoteDelete", a.target(ctx, place, map[string]any{"targetTimestamp": stamp}, true), nil)
}

// Shows that the account is writing, which Signal keeps showing for a few seconds. A chat where that failed several times in a row is
// shown none for a while, longer each time, so a chat signal-cli can't show it in is not asked again every few seconds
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
		return gateway.Refuse(fmt.Errorf("%q is not a valid Signal message id.", id))
	}
	return a.call(ctx, "sendReaction", a.target(ctx, place, map[string]any{"emoji": emoji, "targetAuthor": author, "targetTimestamp": stamp,
		"remove": remove}, false), nil)
}

// What the account knows of a chat: a group by its name, a person by the name the contacts give them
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
		return gateway.Chat{}, gateway.Refuse(fmt.Errorf("The Signal account is in no group %s.", strings.TrimPrefix(id, groupPrefix)))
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

// The groups the account is in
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
