package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/gateway"
	"github.com/nickheyer/icebath/v2/internal/gateway/markup"
	"github.com/nickheyer/icebath/v2/internal/gateway/wire"
	cloudconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/platforms/whatsappcloud/config"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// WhatsApp Cloud API limits: 4,096 characters per text message, 1,024 per caption or interactive body, 3 reply buttons, and 10 list rows.
const (
	messageLimit = 4096
	captionLimit = 1024
	bodyLimit    = 1024
	mostButtons  = 3
	mostRows     = 10
)

// Request and media upload timeouts for Graph API calls.
const (
	callLimit   = 30 * time.Second
	uploadLimit = 5 * time.Minute
)

// WhatsApp Cloud API limits for conversational commands: 30 commands, 32-character names, and 256-character descriptions truncated with "...".
const (
	mostCommands = 30
	commandName  = 32
	commandAbout = 256
)

// Retry limits and backoff constants for transient Graph API rate limits (including 6-second pair rate limit).
const (
	callTries   = 3
	longestWait = 30 * time.Second
	pairGap     = 6 * time.Second
)

// Webhook payload size cap and bounded cache sizes for contacts, message IDs, and deduplication.
const (
	maxPost  = 4 << 20
	lastKept = 4096
	saidKept = 2048
	seenKept = 4096
)

// final lists Graph API error codes that retrying cannot resolve (invalid number, expired 24-hour window, blocked, unsupported type).
var final = map[int]bool{131026: true, 131047: true, 131049: true, 131051: true, 131021: true, 131030: true, 130472: true}

// lost lists Graph API error codes proving a recipient cannot be reached at all: the number takes no WhatsApp messages from the business,
// is not on the test number's allowed list, or is the sender itself.
var lost = map[int]bool{131026: true, 131030: true, 131021: true}

// Transient Graph API error codes for rate limits and server errors.
var busy = map[int]bool{4: true, 80007: true, 130429: true, 131056: true, 2: true, 131016: true, 133004: true}

// Graph API error code indicating the 24-hour customer service window has expired.
const lapsed = 131047

// Error returned when Meta rejects the configured access token.
var errToken = errors.New("Meta rejected the access token. Generate a new one and update Access token in " +
	"/settings whatsapp business.")

// hint returns the platform system prompt instructions, noting whether a re-engagement template is configured.
func hint(template bool) string {
	late := "Messages sent outside that window (such as scheduled messages) will not be delivered."
	if template {
		late = "Messages sent outside that window (such as scheduled messages) are queued until they reply, and an approved template " +
			"notifies them."
	}
	return "You are on WhatsApp. Standard Markdown is converted to WhatsApp formatting: bold, italic, strikethrough, inline code, and " +
		"code blocks render; headings become bold lines; links include their URL; tables render as plain text blocks. Keep replies " +
		"short and conversational for mobile reading. To send a file, put MEDIA:/absolute/path on its own line: images, audio, and video " +
		"display inline, [[audio_as_voice]] sends audio as a voice message, and other files are sent as documents. WhatsApp delivers " +
		"free-form messages only within 24 hours of the user's last message. " + late
}

func Register(registry *gateway.Registry) {
	registry.Register(gateway.Platform{
		Name:         cloudconfig.Name,
		IDFree:       true,
		Title:        "WhatsApp Business",
		About:        "WhatsApp Business number on Meta Cloud API",
		VoiceFormat:  "ogg",
		Limit:        messageLimit,
		Render:       func(markdown string) string { return markup.Render(markdown, markup.Stars) },
		Buttons:      true,
		MostButtons:  mostButtons,
		LongestLabel: 20,
		Lists:        true,
		Hint:         hint(false),
		HintOf: func(cfg *config.Config) string {
			return hint(strings.TrimSpace(cfg.GetString(cloudconfig.Template)) != "")
		},
		Access: cloudconfig.Shape,
		Ready: func(cfg *config.Config) bool {
			return strings.TrimSpace(cfg.GetString(cloudconfig.AccessToken)) != "" &&
				strings.TrimSpace(cfg.GetString(cloudconfig.PhoneNumberID)) != ""
		},
		Connect: connect,
	})
}

// number manages a profile's WhatsApp Business Cloud API connection.
type number struct {
	link *gateway.Link
	// Graph API base URL, phone number ID, and bearer token.
	base, id, token string
	secret, verify  string
	client          *http.Client
	// Optional WhatsApp Business account ID filter; empty accepts any WABA.
	business string
	// Re-engagement template name, language code, and whether to include queued reply text in its variable.
	template, language string
	fills              bool
	// Enable URL link previews in outgoing text messages.
	previews bool
	// Webhook listener address, webhook path, and health check path.
	address, path, health string
	// External URL prefix on the shared webhook listener when the webhook is served there instead of on a listener of its own.
	shared string

	mu sync.Mutex
	// Digits-only display phone number and verified business name.
	display, name string
	// Known senders keyed by phone number.
	people map[string]*writer
	// Bounded FIFO cache of recent incoming and outgoing messages for quotes and retries.
	said  map[string]*kept
	ids   []string
	order int64
	// Bounded deduplication cache of recently processed incoming message IDs.
	seen  map[string]bool
	posts []string
	// Queued messages waiting for 24-hour window re-engagement and active flush completion channels.
	held     map[string][]pending
	flushing map[string]chan struct{}
	// Counters for accepted messages, deduplicated webhook retries, and rejected signatures.
	accepted, duplicates, forged int
	// Prevents starting new flushes once Close begins.
	closed bool
	// Serializes writes to the queued-messages file.
	saving sync.Mutex
	// Tracks active queue flushes and template sends so Close waits for completion.
	flushes sync.WaitGroup
}

// writer tracks a sender's display name and most recent message ID for read receipts.
type writer struct {
	name, last string
}

// connect verifies the Graph API credentials and starts the webhook HTTP server.
func connect(ctx context.Context, link *gateway.Link) (gateway.Connection, error) {
	cfg := link.Config
	n := &number{link: link, id: strings.TrimSpace(cfg.GetString(cloudconfig.PhoneNumberID)),
		token: strings.TrimSpace(cfg.GetString(cloudconfig.AccessToken)), secret: strings.TrimSpace(cfg.GetString(cloudconfig.AppSecret)),
		verify: strings.TrimSpace(cfg.GetString(cloudconfig.VerifyToken)), client: link.Client(0),
		business: strings.TrimSpace(cfg.GetString(cloudconfig.BusinessID)),
		template: strings.TrimSpace(cfg.GetString(cloudconfig.Template)),
		language: strings.TrimSpace(cfg.GetString(cloudconfig.TemplateLanguage)), fills: cfg.GetBool(cloudconfig.TemplateReply),
		previews: cfg.GetBool(cloudconfig.Previews), people: map[string]*writer{}, said: map[string]*kept{}, seen: map[string]bool{},
		held: map[string][]pending{}, flushing: map[string]chan struct{}{}}
	n.base = strings.TrimRight(cfg.GetString(cloudconfig.BaseURL), "/") + "/" + strings.TrimSpace(cfg.GetString(cloudconfig.APIVersion))
	var err error
	if n.path, err = pathOf(cfg.GetString(cloudconfig.WebhookPath), cloudconfig.DefaultPath, "Webhook path"); err != nil {
		return nil, err
	}
	if n.health, err = pathOf(cfg.GetString(cloudconfig.HealthPath), cloudconfig.DefaultHealth, "Health path"); err != nil {
		return nil, err
	}
	if n.health == n.path {
		return nil, fmt.Errorf("Webhook path and Health path are both set to %s, so one would be unreachable. Use distinct paths "+
			"in /settings whatsapp business.", n.path)
	}
	var found struct {
		Display string `json:"display_phone_number"`
		Name    string `json:"verified_name"`
	}
	if err := n.call(ctx, http.MethodGet, "/"+n.id+"?fields=display_phone_number,verified_name", nil, &found); err != nil {
		refused, ok := errors.AsType[*refusal](err)
		switch {
		case ok && refused.untrusted():
			return nil, errToken
		case ok && refused.Code == 100:
			// Common error: entering the phone number instead of the Graph API phone number ID.
			return nil, fmt.Errorf("Meta could not find phone number ID %s with this access token. Enter the ID shown below the phone "+
				"number on your Meta app's API Setup page in Number ID under /settings whatsapp business.", n.id)
		case ok && refused.passes() && refused.Wait > longestWait:
			// Back off via gateway.Later when Meta requests a wait longer than callTries covers.
			waited := fmt.Errorf("Meta asked WhatsApp Business to wait before retrying. %s", strs.Full(err.Error()))
			return nil, &gateway.Later{Err: waited, Until: time.Now().Add(refused.Wait)}
		}
		return nil, err
	}
	n.display, n.name = digits(found.Display), strings.TrimSpace(found.Name)
	// Restore any messages queued for re-engagement across restarts.
	n.load()
	// Without a listener of its own, or when another profile already holds its address, the webhook is served on the shared webhook
	// listener under /p/<profile>/.
	moved := ""
	switch n.address, err = link.Serve(cfg.GetString(cloudconfig.WebhookListen), link.Written(cloudconfig.WebhookListen),
		http.HandlerFunc(n.serve)); {
	case err != nil:
		if n.shared = link.Publish(http.HandlerFunc(n.serve)); n.shared == "" {
			return nil, err
		}
		moved = fmt.Sprintf("%v. WhatsApp Business webhooks are served on the shared webhook listener instead. Set the address /platforms "+
			"shows as the callback URL in your Meta app.", strings.TrimRight(err.Error(), "."))
	case n.address == "":
		if n.shared = link.Publish(http.HandlerFunc(n.serve)); n.shared != "" {
			link.Log().Info().
				Msg("WhatsApp Business webhooks are served on the shared webhook listener; set the address /platforms shows as the callback " +
					"URL in Meta")
		}
	}
	if n.shared != "" {
		link.Served(n.shared + n.path)
	} else {
		link.ServedOwn(n.address, n.path)
	}
	// Warn until both App secret and Verify token are configured so webhook signatures can be verified.
	switch {
	case n.secret == "" && n.verify == "":
		link.Tell("WhatsApp Business cannot accept messages until App secret and Verify token are set in /settings whatsapp business.")
	case n.secret == "":
		link.Tell("WhatsApp Business cannot accept messages until App secret is set in /settings whatsapp business.")
	case !secretLike(n.secret):
		link.Tell("App secret in /settings whatsapp business is not a valid 32-character hex Meta app secret, so incoming webhooks are " +
			"rejected. Copy it again from your Meta app's App settings > Basic.")
	case n.verify == "":
		link.Tell("Meta cannot verify the WhatsApp Business webhook until Verify token is set in /settings whatsapp business.")
	default:
		link.Tell(moved)
	}
	return n, nil
}

// secretLike reports whether secret looks like a 32-character hexadecimal Meta app secret.
func secretLike(secret string) bool {
	return len(secret) == 32 && strings.IndexFunc(strings.ToLower(secret), func(r rune) bool {
		return !(r >= '0' && r <= '9' || r >= 'a' && r <= 'f')
	}) < 0
}

// pathOf validates a relative URL path setting and returns an error naming the setting and default example if invalid.
func pathOf(value, example, title string) (string, error) {
	parsed, err := url.Parse(value)
	if err != nil || !strings.HasPrefix(value, "/") || strings.HasPrefix(value, "//") || parsed.RawQuery != "" || parsed.Fragment != "" {
		return "", fmt.Errorf("%q is not a valid path, so WhatsApp Business cannot accept webhooks. Set %s in /settings whatsapp business "+
			"to a path such as %s.", value, title, example)
	}
	return parsed.Path, nil
}

// serve dispatches webhook and health check requests on the local listener.
func (n *number) serve(w http.ResponseWriter, r *http.Request) {
	switch r.URL.Path {
	case n.path:
		n.Posted(w, r)
	case n.health:
		n.healthy(w, r)
	default:
		http.NotFound(w, r)
	}
}

// healthy returns webhook readiness and message counters for local health checks.
func (n *number) healthy(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		http.Error(w, "Health checks require GET or HEAD.", http.StatusMethodNotAllowed)
		return
	}
	n.mu.Lock()
	waiting := 0
	for _, queue := range n.held {
		waiting += len(queue)
	}
	health := map[string]any{"status": "ok", "platform": cloudconfig.Name, "phone_number_id": n.id, "webhook_path": n.path,
		"verify_token_configured": n.verify != "", "app_secret_configured": n.secret != "", "accepted": n.accepted,
		"duplicates": n.duplicates, "rejected_signature": n.forged, "waiting": waiting}
	n.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(health)
}

// Close waits for active queue flushes and template sends to finish, preserving unsent queued messages.
func (n *number) Close() error {
	n.mu.Lock()
	n.closed = true
	n.mu.Unlock()
	n.flushes.Wait()
	n.client.CloseIdleConnections()
	return nil
}

// Identity returns the WhatsApp Business number's bot identity.
func (n *number) Identity() gateway.Person {
	n.mu.Lock()
	defer n.mu.Unlock()
	person := gateway.Person{ID: n.id, Name: n.name, Bot: true}
	if n.display != "" {
		person.Name = strs.Filled(n.name, "+"+n.display)
		person.Aliases = []string{"+" + n.display}
	}
	person.Name = strs.Filled(person.Name, n.id)
	return person
}

// Describe returns chat metadata for a recipient phone number, using the cached contact name if known.
func (n *number) Describe(_ context.Context, id string) (gateway.Chat, error) {
	id = recipient(id)
	if id == "" {
		return gateway.Chat{}, gateway.Refuse(errors.New("A WhatsApp chat requires the user's phone number with country code."))
	}
	chat := gateway.Chat{ID: id, Kind: gateway.Direct, Title: id}
	if digits(id) == id {
		chat.Title = "+" + id
	}
	n.mu.Lock()
	if known := n.people[id]; known != nil && known.name != "" {
		chat.Title = known.name
	}
	n.mu.Unlock()
	return chat, nil
}

// Menu registers slash commands with WhatsApp conversational automation within platform limits.
func (n *number) Menu(ctx context.Context, commands []gateway.Command) error {
	listed := []map[string]any{}
	for _, command := range commands {
		name := strings.TrimPrefix(strings.TrimSpace(command.Name), "/")
		if name == "" || len([]rune(name)) > commandName || strings.ContainsFunc(name, unicode.IsSpace) {
			continue
		}
		about := strs.Fit(strs.Line(strs.Filled(command.Help, command.Usage, "/"+name)), commandAbout, "...")
		if listed = append(listed, map[string]any{"command_name": name, "command_description": about}); len(listed) == mostCommands {
			break
		}
	}
	return n.call(ctx, http.MethodPost, "/"+n.id+"/conversational_automation", map[string]any{"commands": listed}, nil)
}

// recipient normalizes a formatted phone number to bare digits, leaving non-numeric IDs unchanged.
func recipient(id string) string {
	id = strings.TrimSpace(id)
	if bare := strings.NewReplacer("+", "", " ", "", "-", "", ".", "", "(", "", ")", "").Replace(id); bare != "" && digits(bare) == bare {
		return bare
	}
	return id
}

// digits extracts ASCII digits from text.
func digits(text string) string {
	return strings.Map(func(r rune) rune {
		if r >= '0' && r <= '9' {
			return r
		}
		return -1
	}, text)
}

// refusal represents a Graph API error response.
type refusal struct {
	Status  int
	Code    int
	Message string
	// Retry delay requested by Meta, if any.
	Wait time.Duration
}

func (r *refusal) Error() string {
	return fmt.Sprintf("WhatsApp rejected the request: %s", strs.Filled(r.Message, strconv.Itoa(r.Status)))
}

// passes reports whether the refusal is transient (rate limit or 5xx) and eligible for retry.
func (r *refusal) passes() bool {
	return !final[r.Code] && (busy[r.Code] || r.Status == http.StatusTooManyRequests || r.Status >= 500)
}

// untrusted reports whether Meta rejected the access token.
func (r *refusal) untrusted() bool {
	return r.Code == 190 || r.Status == http.StatusUnauthorized
}

// header returns the Bearer authorization header for Graph API requests.
func (n *number) header() http.Header {
	return http.Header{"Authorization": {"Bearer " + n.token}}
}

// Calls the Graph API with a JSON body, none for nil, the answer read into out
func (n *number) call(ctx context.Context, method, path string, body, out any) error {
	return n.again(ctx, callLimit, func(ctx context.Context) error {
		return wire.JSON(ctx, n.client, method, n.base+path, n.header(), body, out)
	})
}

// again executes a Graph API call with retries and backoff on transient errors.
func (n *number) again(ctx context.Context, limit time.Duration, call func(ctx context.Context) error) error {
	for try := 1; ; try++ {
		bounded, cancel := context.WithTimeout(ctx, limit)
		err := refused(call(bounded))
		cancel()
		failed, ok := errors.AsType[*refusal](err)
		if !ok || !failed.passes() || try > callTries {
			return err
		}
		wait := failed.Wait
		if wait <= 0 {
			wait = wire.Backoff(try, longestWait)
		}
		if failed.Code == 131056 {
			wait = max(wait, pairGap)
		}
		if wait > longestWait {
			return err
		}
		n.link.Log().Debug().Int("code", failed.Code).Int("status", failed.Status).Dur("wait", wait).
			Msg("WhatsApp rate-limited request; retrying")
		if !wire.Sleep(ctx, wait) {
			return err
		}
	}
}

// refused parses a Graph API error body and marks permanent errors with gateway.Refuse.
func refused(err error) error {
	failed, ok := errors.AsType[*wire.Error](err)
	if !ok {
		return err
	}
	var said struct {
		Error struct {
			Message string `json:"message"`
			Code    int    `json:"code"`
			Data    struct {
				Details string `json:"details"`
			} `json:"error_data"`
		} `json:"error"`
	}
	json.Unmarshal([]byte(failed.Body), &said)
	out := &refusal{Status: failed.Status, Code: said.Error.Code, Message: strs.Filled(said.Error.Data.Details, said.Error.Message)}
	out.Wait, _ = failed.Wait()
	switch {
	case lost[out.Code]:
		return gateway.RefuseGone(out)
	case final[out.Code]:
		return gateway.Refuse(out)
	}
	return out
}

// Fetch resolves a WhatsApp media ID to its download URL and streams the file with Bearer authentication.
func (n *number) Fetch(ctx context.Context, file gateway.File) (io.ReadCloser, error) {
	var found struct {
		URL string `json:"url"`
	}
	// Restrict file IDs to safe characters to prevent path traversal on the Graph API request.
	if file.ID == "" || strings.IndexFunc(file.ID, func(r rune) bool {
		return !(r >= '0' && r <= '9' || r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r == '_' || r == '-')
	}) >= 0 {
		return nil, gateway.Refuse(fmt.Errorf("%q is not a valid WhatsApp file ID.", file.ID))
	}
	if err := n.call(ctx, http.MethodGet, "/"+file.ID, nil, &found); err != nil {
		return nil, err
	}
	if found.URL == "" {
		return nil, errors.New("WhatsApp did not return a download URL for the file.")
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, found.URL, nil)
	if err != nil {
		return nil, err
	}
	request.Header.Set("Authorization", "Bearer "+n.token)
	response, err := n.client.Do(request)
	if err != nil {
		return nil, err
	}
	if response.StatusCode/100 != 2 {
		response.Body.Close()
		// Strip query parameters from the URL so short-lived auth tokens are not logged.
		address := "the WhatsApp download URL"
		if parsed, err := url.Parse(found.URL); err == nil {
			parsed.User, parsed.RawQuery, parsed.Fragment = nil, "", ""
			address = parsed.String()
		}
		return nil, &gateway.StatusError{Address: address, Code: response.StatusCode, Status: response.Status}
	}
	return response.Body, nil
}
