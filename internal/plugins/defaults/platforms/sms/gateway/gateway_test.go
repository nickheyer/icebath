package gateway

import (
	"context"
	"crypto/hmac"
	"crypto/sha1"
	"encoding/base64"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/gateway"
	"github.com/nickheyer/icebath/v2/internal/gateway/gatewaytest"
	smsconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/platforms/sms/config"
)

// A Twilio of the test's own, which keeps the messages the number sends
type fake struct {
	mu   sync.Mutex
	sent []url.Values
}

func (f *fake) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if user, pass, _ := r.BasicAuth(); user != "AC1" || pass != "TOKEN" {
		w.WriteHeader(http.StatusUnauthorized)
		io.WriteString(w, `{"code":20003,"message":"Authenticate"}`)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	switch {
	case strings.HasSuffix(r.URL.Path, "/Messages.json"):
		r.ParseForm()
		f.mu.Lock()
		f.sent = append(f.sent, r.PostForm)
		f.mu.Unlock()
		if r.PostForm.Get("To") == "+1000" {
			w.WriteHeader(http.StatusBadRequest)
			io.WriteString(w, `{"code":21211,"message":"The 'To' number +1000 is not a valid phone number"}`)
			return
		}
		io.WriteString(w, `{"sid":"SM9"}`)
	case strings.HasPrefix(r.URL.Path, "/media/"):
		io.WriteString(w, "picture")
	default:
		io.WriteString(w, `{"sid":"AC1","status":"active"}`)
	}
}

// Posts to the number's address as Twilio does, signed with the token over the public address
func deliver(t *testing.T, address, public, token string, form url.Values) int {
	t.Helper()
	names := make([]string, 0, len(form))
	for name := range form {
		names = append(names, name)
	}
	slices.Sort(names)
	signed := public
	for _, name := range names {
		signed += name + form.Get(name)
	}
	mac := hmac.New(sha1.New, []byte(token))
	mac.Write([]byte(signed))
	request, _ := http.NewRequest(http.MethodPost, "http://"+address+"/sms/webhook", strings.NewReader(form.Encode()))
	request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	request.Header.Set("X-Twilio-Signature", base64.StdEncoding.EncodeToString(mac.Sum(nil)))
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	response.Body.Close()
	return response.StatusCode
}

func TestSMS(t *testing.T) {
	api := &fake{}
	server := httptest.NewServer(api)
	defer server.Close()
	public := "https://sms.example.com/sms/webhook"
	cfg := gatewaytest.Config(t, smsconfig.Register, map[string]any{smsconfig.AccountSID: "AC1", smsconfig.AuthToken: "TOKEN",
		smsconfig.PhoneNumber: "+1555", smsconfig.WebhookListen: "127.0.0.1:0", smsconfig.WebhookURL: public, smsconfig.BaseURL: server.URL})
	platform := gatewaytest.Platform(t, Register)
	if !platform.Ready(cfg) {
		t.Fatal("a profile with an account, a token and a number is not ready")
	}
	link, heard := gatewaytest.Link(t, cfg, platform)
	conn, err := platform.Connect(context.Background(), link)
	if err != nil {
		t.Fatal(err)
	}
	n := conn.(*number)
	form := url.Values{"From": {"+1777"}, "To": {"+1555"}, "Body": {"hello there"}, "MessageSid": {"SM1"}, "NumMedia": {"1"},
		"MediaUrl0": {server.URL + "/media/1"}, "MediaContentType0": {"image/jpeg"}}
	if status := deliver(t, n.address, public, "WRONG", form); status != http.StatusForbidden {
		t.Errorf("a post signed with another token was answered %d", status)
	}
	if status := deliver(t, n.address, public, "TOKEN", form); status != http.StatusOK {
		t.Fatalf("a signed post was answered %d", status)
	}
	got := heard.Next(t)
	if got.ID != "SM1" || got.Chat.ID != "+1777" || got.Chat.Kind != gateway.Direct || got.Text != "hello there" || len(got.Files) != 1 ||
		got.Files[0].Kind != gateway.Image {
		t.Fatalf("the text message came as %+v", got)
	}
	body, err := n.Fetch(context.Background(), got.Files[0])
	if err != nil {
		t.Fatal(err)
	}
	if data, _ := io.ReadAll(body); string(data) != "picture" {
		t.Errorf("the picture's bytes came as %q", data)
	}

	sent, err := n.Send(context.Background(), got.Chat, gateway.Outgoing{Text: "hi back", Files: []gateway.File{{URL: "https://example.com/a.png"}}})
	if err != nil || sent.ID() != "SM9" {
		t.Fatalf("Send = %v, %v", sent, err)
	}
	if out := api.sent[0]; out.Get("From") != "+1555" || out.Get("To") != "+1777" || out.Get("Body") != "hi back" ||
		out.Get("MediaUrl") != "https://example.com/a.png" {
		t.Errorf("the answer went as %v", out)
	}
	for name, out := range map[string]gateway.Outgoing{"a file of this computer": {Files: []gateway.File{{Path: "/tmp/x.png", Name: "x.png"}}}} {
		if _, err := n.Send(context.Background(), got.Chat, out); err == nil {
			t.Errorf("%s was sent", name)
		} else if _, ok := err.(*gateway.Refusal); !ok {
			t.Errorf("%s gave %v, want a refusal for good", name, err)
		}
	}
	if _, err := n.Send(context.Background(), gateway.Chat{ID: "+1000"}, gateway.Outgoing{Text: "x"}); err == nil {
		t.Error("a number that is no phone was sent to")
	} else if _, ok := err.(*gateway.Refusal); !ok {
		t.Errorf("a number that is no phone gave %v, want a refusal for good", err)
	}
}
