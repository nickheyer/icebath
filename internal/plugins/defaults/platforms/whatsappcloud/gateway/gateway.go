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

// WhatsApp's documented limits: 4,096 characters in a text message, 1,024 in a caption and in an interactive message's body, 3 reply
// buttons, and 10 rows in a list. The host splits a longer reply into several messages.
const (
	messageLimit = 4096
	captionLimit = 1024
	bodyLimit    = 1024
	mostButtons  = 3
	mostRows     = 10
)

// Longest a call of the Graph API may take, and an upload
const (
	callLimit   = 30 * time.Second
	uploadLimit = 5 * time.Minute
)

// WhatsApp's documented limits for conversational commands: 30 commands, 32 characters in a name and 256 in a description. A description
// can't be split, so a longer one is cut at the limit with "...".
const (
	mostCommands = 30
	commandName  = 32
	commandAbout = 256
)

// How many times a call Meta turned away for now is made again, the longest wait before one that is sat out, a longer one failing the
// call for the host to send again later, and the least wait once Meta said messages to one person came too fast, as it takes one
// every six seconds
const (
	callTries   = 3
	longestWait = 30 * time.Second
	pairGap     = 6 * time.Second
)

// Largest post of Meta's that is read, how many people are known, how many messages are kept by their ids for the replies that answer
// them, and how many ids of the messages of posts are known so a post Meta sends again is taken once
const (
	maxPost  = 4 << 20
	lastKept = 4096
	saidKept = 2048
	seenKept = 4096
)

// final lists the Graph API refusal codes that a retry can't fix: the number is not on WhatsApp, the user last wrote more than a day ago
// so only a template can be sent, the user blocked the number, or WhatsApp does not accept the message type
var final = map[int]bool{131026: true, 131047: true, 131049: true, 131051: true, 131021: true, 131030: true, 130472: true}

// Codes of the Graph API's refusals that pass: too many calls of the app, of the business account or of the number, too many messages
// to one person, and Meta's side down for a while
var busy = map[int]bool{4: true, 80007: true, 130429: true, 131056: true, 2: true, 131016: true, 133004: true}

// Code of the refusal of any message but a template once a day passed since the user last wrote
const lapsed = 131047

// What a token Meta does not take is told as, as connecting and as sending
var errToken = errors.New("Meta does not take the access token. Make a new one and put it into Access token in " +
	"/settings whatsapp business.")

// What the agent is told of writing on WhatsApp, by whether a template tells a person that a message waits for them to write again
func hint(template bool) string {
	late := "A message sent later than that, such as a scheduled one, does not reach them."
	if template {
		late = "A message sent later than that, such as a scheduled one, waits for them to write again, and an approved template tells " +
			"them that something waits."
	}
	return "You are on WhatsApp. Standard Markdown is rewritten to WhatsApp's own marks: bold, italic, struck text, code and code " +
		"blocks show, headings become bold lines, links are written out with their address, and tables are shown as a block of plain text. " +
		"Keep replies short and conversational, because people read them on a phone. To send a file, put MEDIA:/absolute/path on its own " +
		"line: images, audio and video show in the chat, with [[audio_as_voice]] an audio file is sent as a voice message, and other " +
		"files arrive as documents. WhatsApp takes messages to a person only within a day of the last one they wrote. " + late
}

func Register(registry *gateway.Registry) {
	registry.Register(gateway.Platform{
		Name:         cloudconfig.Name,
		Title:        "WhatsApp Business",
		About:        "A business number on Meta's Cloud API",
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

// A profile's number on the Cloud API
type number struct {
	link *gateway.Link
	// Start of every call's address, the id of the number and the token calls carry
	base, id, token string
	secret, verify  string
	client          *http.Client
	// Id of the business account whose posts alone are taken, any account's when empty
	business string
	// Template sent once a day passed since a person last wrote, the code of its language, and whether the start of the message that
	// waits fills its variable
	template, language string
	fills              bool
	// A message shows a preview of the first link in it
	previews bool
	// Address of this computer Meta's posts are taken on, the path they are posted to, and the path that answers whether they are taken
	address, path, health string

	mu sync.Mutex
	// The number as people see it, digits alone, and the name WhatsApp shows for it
	display, name string
	// People who wrote to the number, by their numbers
	people map[string]*writer
	// Messages kept a while by their ids, the ids oldest first, and how many messages the number posted, which orders them (receive.go)
	said  map[string]*kept
	ids   []string
	order int64
	// Ids of the messages of posts seen lately, the ids oldest first
	seen  map[string]bool
	posts []string
	// Messages that wait for each person to write again, and the people whose waiting messages are being posted now, each with what is
	// closed once they all went (send.go)
	held     map[string][]pending
	flushing map[string]chan struct{}
	// How many messages of people were handed on, how many came again, and how many posts were refused for their signature
	accepted, duplicates, forged int
	// The connection is closing, so no more waiting messages begin to be posted
	closed bool
	// Writes the messages that wait one after another, so the last written is the last kept
	saving sync.Mutex
	// Postings of the messages that waited for people and of the templates that tell people something waits, which Close waits for so
	// what did not go is kept
	flushes sync.WaitGroup
}

// What is known of a user who wrote to the number: what they are called, and their last message, which telling them the number is
// writing marks as read
type writer struct {
	name, last string
}

// Checks the token against the number and takes Meta's posts on the address the settings name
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
		return nil, fmt.Errorf("Webhook path and Health path are both %s, so one of them would never be reached. Give each its own path "+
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
			// A phone number put in place of the id of the number is the usual mistake
			return nil, fmt.Errorf("Meta does not know a number with the id %s that the access token reaches. Put the id shown below the phone "+
				"number on your Meta app's API Setup page into Number id in /settings whatsapp business.", n.id)
		case ok && refused.passes() && refused.Wait > longestWait:
			// Meta asked for a longer wait than a call sits out, so the next try waits as long
			waited := fmt.Errorf("Meta asked WhatsApp Business to wait before it calls again. %s", strs.Full(err.Error()))
			return nil, &gateway.Later{Err: waited, Until: time.Now().Add(refused.Wait)}
		}
		return nil, err
	}
	n.display, n.name = digits(found.Display), strings.TrimSpace(found.Name)
	// Messages that waited for people to write again when the number was connected last still wait
	n.load()
	if n.address, err = link.Serve(cfg.GetString(cloudconfig.WebhookListen), link.Written(cloudconfig.WebhookListen),
		http.HandlerFunc(n.serve)); err != nil {
		return nil, err
	}
	// Meta's posts are taken only once both words that prove them are set, which the user is told until they are
	switch {
	case n.secret == "" && n.verify == "":
		link.Tell("WhatsApp Business does not accept messages until App secret and Verify token are set in /settings whatsapp business.")
	case n.secret == "":
		link.Tell("WhatsApp Business does not accept messages until App secret is set in /settings whatsapp business.")
	case !secretLike(n.secret):
		link.Tell("App secret in /settings whatsapp business is not a Meta app secret, which has 32 digits and letters from a to f, so " +
			"Meta's posts are not accepted. Copy it again from your Meta app's App settings, Basic.")
	case n.verify == "":
		link.Tell("Meta can't set up the WhatsApp Business address until Verify token is set in /settings whatsapp business.")
	default:
		link.Tell("")
	}
	return n, nil
}

// Whether the text reads as the secret of a Meta app: 32 hex digits, in either case
func secretLike(secret string) bool {
	return len(secret) == 32 && strings.IndexFunc(strings.ToLower(secret), func(r rune) bool {
		return !(r >= '0' && r <= '9' || r >= 'a' && r <= 'f')
	}) < 0
}

// pathOf gives the address path a setting has. A value that is not a valid path is an error that names the setting and gives the
// default path as an example
func pathOf(value, example, title string) (string, error) {
	parsed, err := url.Parse(value)
	if err != nil || !strings.HasPrefix(value, "/") || strings.HasPrefix(value, "//") || parsed.RawQuery != "" || parsed.Fragment != "" {
		return "", fmt.Errorf("%q is not a valid path, so WhatsApp Business does not accept posts. Write %s in /settings whatsapp business "+
			"as a path such as %s.", value, title, example)
	}
	return parsed.Path, nil
}

// Takes what arrives at the address of this computer: Meta's posts at the webhook path, and at the health path the question whether
// they are taken, which a tunnel or a proxy in front of the address asks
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

// Answers whether Meta's posts are taken here: what the number needs for them, and how many were taken, came again or were forged
func (n *number) healthy(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		http.Error(w, "The address's health check uses GET.", http.StatusMethodNotAllowed)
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

// Waits for what is being posted of the messages that waited for people and of the templates that tell of them, which stops as the
// connection ends and keeps what did not go
func (n *number) Close() error {
	n.mu.Lock()
	n.closed = true
	n.mu.Unlock()
	n.flushes.Wait()
	n.client.CloseIdleConnections()
	return nil
}

// The number as WhatsApp knows it: its id, the name WhatsApp shows for it and the phone number people write to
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

// What WhatsApp tells of a chat, which is one user's: the user of the number, by the name they last wrote under, otherwise the number
func (n *number) Describe(_ context.Context, id string) (gateway.Chat, error) {
	id = recipient(id)
	if id == "" {
		return gateway.Chat{}, gateway.Refuse(errors.New("A WhatsApp chat is addressed by the user's phone number, with the " +
			"country code."))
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

// Lists the commands a user may run as those WhatsApp shows once a slash is typed in the chat with the number: as many as it shows,
// each name that fits it, with what the command does. One picked there arrives as a message that is the command with its slash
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

// The user a chat names as WhatsApp takes them: a phone number written with a plus, spaces, dashes, dots or brackets as its digits
// alone, any other id as it is
func recipient(id string) string {
	id = strings.TrimSpace(id)
	if bare := strings.NewReplacer("+", "", " ", "", "-", "", ".", "", "(", "", ")", "").Replace(id); bare != "" && digits(bare) == bare {
		return bare
	}
	return id
}

// The digits of the text, in their order
func digits(text string) string {
	return strings.Map(func(r rune) rune {
		if r >= '0' && r <= '9' {
			return r
		}
		return -1
	}, text)
}

// A call the Graph API refused
type refusal struct {
	Status  int
	Code    int
	Message string
	// How long Meta asked to be left alone, zero when it named no wait
	Wait time.Duration
}

func (r *refusal) Error() string {
	return fmt.Sprintf("WhatsApp refused it: %s", strs.Filled(r.Message, strconv.Itoa(r.Status)))
}

// Whether the refusal passes, so the call may well work when it is made again: Meta turned it away as too many came, or failed on its side
func (r *refusal) passes() bool {
	return !final[r.Code] && (busy[r.Code] || r.Status == http.StatusTooManyRequests || r.Status >= 500)
}

// Whether Meta does not take the token the call carried, as it was made again or taken away
func (r *refusal) untrusted() bool {
	return r.Code == 190 || r.Status == http.StatusUnauthorized
}

// Headers every call of the Graph API carries: the token
func (n *number) header() http.Header {
	return http.Header{"Authorization": {"Bearer " + n.token}}
}

// Calls the Graph API with a JSON body, none for nil, the answer read into out
func (n *number) call(ctx context.Context, method, path string, body, out any) error {
	return n.again(ctx, callLimit, func(ctx context.Context) error {
		return wire.JSON(ctx, n.client, method, n.base+path, n.header(), body, out)
	})
}

// Makes a call of the Graph API, each try within the limit, and makes it again a few times while Meta turns it away for now: after the wait
// Meta asks for, otherwise one that doubles from two seconds, as long as that wait is short. The failure as what the Graph API said of it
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
			Msg("WhatsApp turned a call away for now, so it is made again")
		if !wire.Sleep(ctx, wait) {
			return err
		}
	}
}

// The failure as what the Graph API said of it, one no later try mends wrapped so the host gives the message up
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
	if final[out.Code] {
		return gateway.Refuse(out)
	}
	return out
}

// Reads the bytes of a file a user sent or the number posted: the Graph API names where they are, and hands them out to the token
// alone. A read the address turned away tells its status, so the host reads again where that may pass
func (n *number) Fetch(ctx context.Context, file gateway.File) (io.ReadCloser, error) {
	var found struct {
		URL string `json:"url"`
	}
	// An id of the Graph API is letters and digits alone, so nothing a message names can reach another part of it
	if file.ID == "" || strings.IndexFunc(file.ID, func(r rune) bool {
		return !(r >= '0' && r <= '9' || r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r == '_' || r == '-')
	}) >= 0 {
		return nil, gateway.Refuse(fmt.Errorf("%q is not a WhatsApp file id.", file.ID))
	}
	if err := n.call(ctx, http.MethodGet, "/"+file.ID, nil, &found); err != nil {
		return nil, err
	}
	if found.URL == "" {
		return nil, errors.New("WhatsApp did not return an address for the file.")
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
		// The address carries what lets it be read in its query, which the failure leaves out
		address := "the address WhatsApp named"
		if parsed, err := url.Parse(found.URL); err == nil {
			parsed.User, parsed.RawQuery, parsed.Fragment = nil, "", ""
			address = parsed.String()
		}
		return nil, &gateway.StatusError{Address: address, Code: response.StatusCode, Status: response.Status}
	}
	return response.Body, nil
}
