package gateway

import (
	"context"
	"crypto/hmac"
	"crypto/sha1"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/gateway"
	"github.com/nickheyer/icebath/v2/internal/gateway/markup"
	"github.com/nickheyer/icebath/v2/internal/gateway/wire"
	smsconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/platforms/sms/config"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// messageLimit is Twilio's documented 1,600 character limit for one message, which the phone networks deliver in segments. The host
// splits a longer reply into several messages.
const messageLimit = 1600

// Longest a call of Twilio's API may take
const callLimit = 30 * time.Second

// Largest post of Twilio's that is read
const maxPost = 1 << 20

// final has the Twilio refusal codes that retrying cannot fix: an invalid phone number, a recipient who opted out, and a region closed to
// the account.
var final = map[int]bool{21211: true, 21610: true, 21614: true, 21408: true, 21612: true, 21606: true}

const hint = "You are answering by SMS, in plain text: no Markdown, because its markup would show literally. Keep replies short, a few " +
	"sentences at most, since long ones are carried in several parts. Local files can't be sent by SMS, so describe what you " +
	"found in words, and share a public link when there is one."

func Register(registry *gateway.Registry) {
	registry.Register(gateway.Platform{
		Name:      smsconfig.Name,
		Title:     "SMS",
		About:     "Text messages through a Twilio number",
		Limit:     messageLimit,
		Render:    func(markdown string) string { return markup.Render(markdown, markup.Plain) },
		Hint:      hint,
		Soundless: true,
		Access:    smsconfig.Shape,
		Ready: func(cfg *config.Config) bool {
			for _, key := range []string{smsconfig.AccountSID, smsconfig.AuthToken, smsconfig.PhoneNumber} {
				if strings.TrimSpace(cfg.GetString(key)) == "" {
					return false
				}
			}
			return true
		},
		Connect: connect,
	})
}

// A profile's number on Twilio
type number struct {
	link                   *gateway.Link
	base, sid, token, from string
	// Public address Twilio posts to, empty to take it from each request
	public string
	client *http.Client
	// Address of this computer the posts are taken on
	address string
}

// Checks the account's token and takes Twilio's posts on the address the settings name
func connect(ctx context.Context, link *gateway.Link) (gateway.Connection, error) {
	cfg := link.Config
	n := &number{link: link, base: strings.TrimRight(cfg.GetString(smsconfig.BaseURL), "/"),
		sid: strings.TrimSpace(cfg.GetString(smsconfig.AccountSID)), token: strings.TrimSpace(cfg.GetString(smsconfig.AuthToken)),
		from: strings.TrimSpace(cfg.GetString(smsconfig.PhoneNumber)), public: strings.TrimSpace(cfg.GetString(smsconfig.WebhookURL)),
		client: link.Client(0)}
	if err := n.call(ctx, http.MethodGet, "/2010-04-01/Accounts/"+url.PathEscape(n.sid)+".json", nil, nil); err != nil {
		if failed, ok := errors.AsType[*refusal](err); ok && failed.Status == http.StatusUnauthorized {
			return nil, errors.New("Twilio does not take the account's SID and token. Copy them again from the Twilio console into " +
				"/settings sms.")
		}
		return nil, err
	}
	mux := http.NewServeMux()
	mux.HandleFunc(cfg.GetString(smsconfig.WebhookPath), n.Posted)
	// What watches the tunnel or the proxy in front of the address asks here whether the number takes posts
	mux.HandleFunc("GET /health", func(w http.ResponseWriter, _ *http.Request) { io.WriteString(w, "ok") })
	var err error
	if n.address, err = link.Serve(cfg.GetString(smsconfig.WebhookListen), link.Written(smsconfig.WebhookListen), mux); err != nil {
		return nil, err
	}
	return n, nil
}

func (n *number) Identity() gateway.Person {
	return gateway.Person{ID: n.from, Name: n.from, Bot: true}
}

func (n *number) Close() error { return nil }

// What SMS knows of a chat: the phone number of the one person in it
func (n *number) Describe(_ context.Context, id string) (gateway.Chat, error) {
	return gateway.Chat{ID: id, Kind: gateway.Direct, Title: id}, nil
}

// A call Twilio refused
type refusal struct {
	Status  int
	Code    int
	Message string
}

func (r *refusal) Error() string {
	if r.Message == "" {
		return fmt.Sprintf("Twilio refused it with %d %s.", r.Status, http.StatusText(r.Status))
	}
	return "Twilio refused it: " + strs.Sentence(r.Message)
}

// Calls Twilio's API as the account, a form sent when one is given, the answer read into out
func (n *number) call(ctx context.Context, method, path string, form url.Values, out any) error {
	ctx, cancel := context.WithTimeout(ctx, callLimit)
	defer cancel()
	var body io.Reader
	if form != nil {
		body = strings.NewReader(form.Encode())
	}
	request, err := http.NewRequestWithContext(ctx, method, n.base+path, body)
	if err != nil {
		return err
	}
	request.SetBasicAuth(n.sid, n.token)
	if form != nil {
		request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	err = wire.Do(n.client, request, out)
	if failed, ok := errors.AsType[*wire.Error](err); ok {
		var said struct {
			Code    int    `json:"code"`
			Message string `json:"message"`
		}
		json.Unmarshal([]byte(failed.Body), &said)
		refused := &refusal{Status: failed.Status, Code: said.Code, Message: said.Message}
		if final[refused.Code] {
			return gateway.Refuse(refused)
		}
		return refused
	}
	return err
}

// Whether Twilio signed the post with the account's token: the signature is made over the address Twilio posted to, as it was typed
// into the Twilio console with or without the port of its scheme, and every field of the form in the order of their names
func (n *number) signed(r *http.Request, form url.Values) bool {
	given := r.Header.Get("X-Twilio-Signature")
	if given == "" {
		return false
	}
	names := make([]string, 0, len(form))
	for name := range form {
		names = append(names, name)
	}
	slices.Sort(names)
	var fields strings.Builder
	for _, name := range names {
		for _, value := range form[name] {
			fields.WriteString(name + value)
		}
	}
	// The address Twilio posted to is the public one the profile names, otherwise the one of the request as a proxy before icebath tells it
	addresses := []string{n.public}
	if n.public == "" {
		host := strs.Filled(r.Header.Get("X-Forwarded-Host"), r.Host)
		addresses = []string{"https://" + host + r.URL.RequestURI(), "http://" + host + r.URL.RequestURI()}
	}
	for _, address := range addresses {
		for _, signed := range []string{address, toggled(address)} {
			if signed == "" {
				continue
			}
			mac := hmac.New(sha1.New, []byte(n.token))
			mac.Write([]byte(signed + fields.String()))
			if subtle.ConstantTimeCompare([]byte(given), []byte(base64.StdEncoding.EncodeToString(mac.Sum(nil)))) == 1 {
				return true
			}
		}
	}
	return false
}

// The address with the port of its scheme written out where it names no port, and left out where it names that port. Empty for an
// address with another port or of another scheme
func toggled(address string) string {
	parsed, err := url.Parse(address)
	if err != nil {
		return ""
	}
	head := parsed.Scheme + "://" + parsed.Host
	standard := map[string]string{"https": "443", "http": "80"}[parsed.Scheme]
	if standard == "" || !strings.HasPrefix(address, head) {
		return ""
	}
	var host string
	switch parsed.Port() {
	case standard:
		host = strings.TrimSuffix(parsed.Host, ":"+standard)
	case "":
		host = net.JoinHostPort(parsed.Hostname(), standard)
	default:
		return ""
	}
	return parsed.Scheme + "://" + host + address[len(head):]
}

// Takes one post of Twilio's: a text message someone sent to the number, with the pictures it carried
func (n *number) Posted(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, maxPost)
	if r.Method != http.MethodPost || r.ParseForm() != nil {
		http.Error(w, "Twilio posts here.", http.StatusBadRequest)
		return
	}
	form := r.PostForm
	if !n.signed(r, form) {
		http.Error(w, "The signature is wrong.", http.StatusForbidden)
		return
	}
	// An answer with nothing in it tells Twilio to send nothing back on its own
	w.Header().Set("Content-Type", "text/xml")
	io.WriteString(w, `<?xml version="1.0" encoding="UTF-8"?><Response></Response>`)
	from := form.Get("From")
	if from == "" || from == n.from {
		return
	}
	out := gateway.Message{ID: form.Get("MessageSid"), Chat: gateway.Chat{ID: from, Kind: gateway.Direct},
		From: gateway.Person{ID: from, Name: from}, Text: strings.TrimSpace(form.Get("Body")), Mentioned: true}
	count, _ := strconv.Atoi(form.Get("NumMedia"))
	for i := range count {
		address, kind := form.Get("MediaUrl"+strconv.Itoa(i)), form.Get("MediaContentType"+strconv.Itoa(i))
		if address == "" {
			continue
		}
		file := gateway.File{Kind: gateway.Document, ID: address, MIME: kind}
		switch family, _, _ := strings.Cut(kind, "/"); family {
		case "image":
			file.Kind = gateway.Image
		case "audio":
			file.Kind = gateway.Audio
		case "video":
			file.Kind = gateway.Video
		}
		out.Files = append(out.Files, file)
	}
	if out.Text == "" && len(out.Files) == 0 {
		return
	}
	n.link.Receive(out)
}

// Reads the bytes of a picture someone sent, which Twilio hands out to the account alone
func (n *number) Fetch(ctx context.Context, file gateway.File) (io.ReadCloser, error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, file.ID, nil)
	if err != nil {
		return nil, err
	}
	request.SetBasicAuth(n.sid, n.token)
	response, err := n.client.Do(request)
	if err != nil {
		return nil, err
	}
	if response.StatusCode/100 != 2 {
		response.Body.Close()
		return nil, &refusal{Status: response.StatusCode, Message: "the file can't be read"}
	}
	return response.Body, nil
}

// Sends the message as a text to the user's number. Twilio fetches what a message carries itself, so only a file with a public
// address goes along, and a file of this computer is refused for good
func (n *number) Send(ctx context.Context, place gateway.Chat, out gateway.Outgoing) (gateway.Sent, error) {
	form := url.Values{"From": {n.from}, "To": {place.ID}}
	if out.Text != "" {
		form.Set("Body", out.Text)
	}
	for _, file := range out.Files {
		if file.URL == "" {
			return gateway.Sent{}, gateway.Refuse(fmt.Errorf("A text message can only include files with a public address, so %s was not sent.",
				strs.Filled(file.Name, "the file")))
		}
		form.Add("MediaUrl", file.URL)
	}
	var sent struct {
		SID string `json:"sid"`
	}
	if err := n.call(ctx, http.MethodPost, "/2010-04-01/Accounts/"+url.PathEscape(n.sid)+"/Messages.json", form, &sent); err != nil {
		return gateway.Sent{}, err
	}
	return gateway.Sent{IDs: []string{sent.SID}}, nil
}
