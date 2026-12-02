package gateway

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"encoding/base64"
	"encoding/json"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nickheyer/icebath/v2/internal/gateway"
	"github.com/nickheyer/icebath/v2/internal/gateway/gatewaytest"
	"github.com/nickheyer/icebath/v2/internal/gateway/wire"
	teamsconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/platforms/teams/config"
)

// A Microsoft of the test's own: it signs the bot in, publishes the key it signs posts with, and keeps what the bot sends
type fake struct {
	key *rsa.PrivateKey
	url string

	mu       sync.Mutex
	scopes   []string
	posted   []map[string]any
	paths    []string
	deleted  []string
	edited   []map[string]any
	uploaded map[string][]byte
	ranges   []string
}

func (f *fake) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	raw, _ := io.ReadAll(r.Body)
	var body map[string]any
	json.Unmarshal(raw, &body)
	f.mu.Lock()
	defer f.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	path := r.URL.Path
	switch {
	case strings.HasSuffix(path, "/oauth2/v2.0/token"):
		form, _ := urlValues(string(raw))
		if form["client_secret"] != "SECRET" {
			w.WriteHeader(http.StatusUnauthorized)
			io.WriteString(w, `{"error":"invalid_client","error_description":"AADSTS7000215: Invalid client secret provided."}`)
			return
		}
		f.scopes = append(f.scopes, path+" "+form["scope"])
		io.WriteString(w, `{"access_token":"BEARER","expires_in":3600}`)
	case path == "/keys":
		json.NewEncoder(w).Encode(map[string]any{"keys": []map[string]string{{"kid": "k1",
			"n": base64.RawURLEncoding.EncodeToString(f.key.N.Bytes()), "e": base64.RawURLEncoding.EncodeToString(big.NewInt(int64(f.key.E)).Bytes())}}})
	case r.Header.Get("Authorization") != "Bearer BEARER" && !strings.HasPrefix(path, "/upload/"):
		w.WriteHeader(http.StatusUnauthorized)
	case path == "/teams/v3/conversations":
		io.WriteString(w, `{"id":"a:opened"}`)
	case strings.HasPrefix(path, "/teams/v3/teams/"):
		io.WriteString(w, `{"id":"19:team","aadGroupId":"GROUP"}`)
	case strings.HasSuffix(path, "/activities") && r.Method == http.MethodPost:
		f.posted = append(f.posted, body)
		f.paths = append(f.paths, path)
		io.WriteString(w, `{"id":"act`+string(rune('0'+len(f.posted)))+`"}`)
	case strings.Contains(path, "/activities/") && r.Method == http.MethodDelete:
		f.deleted = append(f.deleted, path)
	case strings.Contains(path, "/activities/") && r.Method == http.MethodPut:
		f.edited = append(f.edited, body)
	case strings.HasSuffix(path, "/filesFolder"):
		io.WriteString(w, `{"id":"FOLDER","parentReference":{"driveId":"DRIVE"}}`)
	case strings.HasSuffix(path, ":/content"):
		f.uploaded[path] = raw
		io.WriteString(w, `{"id":"ITEM","name":"report.pdf","webUrl":"https://contoso.sharepoint.com/report.pdf","eTag":"\"{11111111-2222-3333-4444-555555555555},1\""}`)
	case strings.HasPrefix(path, "/upload/"):
		f.uploaded[path] = append(f.uploaded[path], raw...)
		f.ranges = append(f.ranges, r.Header.Get("Content-Range"))
		io.WriteString(w, `{}`)
	case path == "/files/picture":
		io.WriteString(w, "png bytes")
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

// The fields of a form, each with its one value
func urlValues(form string) (map[string]string, error) {
	out := map[string]string{}
	for _, pair := range strings.Split(form, "&") {
		name, value, _ := strings.Cut(pair, "=")
		value = strings.NewReplacer("%3A", ":", "%2F", "/").Replace(value)
		out[name] = value
	}
	return out, nil
}

func TestTeams(t *testing.T) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	api := &fake{key: key, uploaded: map[string][]byte{}}
	server := httptest.NewServer(api)
	defer server.Close()
	api.url = server.URL
	service := server.URL + "/teams/"
	values := map[string]any{teamsconfig.ClientID: "APP", teamsconfig.ClientSecret: "SECRET", teamsconfig.TenantID: "TENANT",
		teamsconfig.WebhookListen: "127.0.0.1:0", teamsconfig.LoginURL: server.URL, teamsconfig.KeysURL: server.URL + "/keys",
		teamsconfig.ServiceURL: service, teamsconfig.GraphURL: server.URL + "/graph"}
	cfg := gatewaytest.Config(t, teamsconfig.Register, values)
	platform := gatewaytest.Platform(t, Register)
	link, heard := gatewaytest.Link(t, cfg, platform)
	conn, err := platform.Connect(context.Background(), link)
	if err != nil {
		t.Fatal(err)
	}
	b := conn.(*bot)
	post := func(token string, activity map[string]any) (int, string) {
		activity["serviceUrl"] = service
		activity["recipient"] = map[string]any{"id": "28:APP", "name": "Ice"}
		data, _ := json.Marshal(activity)
		request, _ := http.NewRequest(http.MethodPost, "http://"+b.address+"/api/messages", bytes.NewReader(data))
		request.Header.Set("Authorization", "Bearer "+token)
		response, err := http.DefaultClient.Do(request)
		if err != nil {
			t.Fatal(err)
		}
		defer response.Body.Close()
		said, _ := io.ReadAll(response.Body)
		return response.StatusCode, string(said)
	}
	sign := func(claims wire.Claims) string {
		claims["exp"] = time.Now().Add(time.Hour).Unix()
		token, err := wire.Sign(claims, key, "k1")
		if err != nil {
			t.Fatal(err)
		}
		return token
	}
	good := sign(wire.Claims{"iss": "https://api.botframework.com", "aud": "APP", "serviceurl": service})
	ada := map[string]any{"id": "29:ada", "name": "Ada", "aadObjectId": "11111111-1111-1111-1111-111111111111"}
	channel := map[string]any{"type": "message", "id": "1700000000001", "timestamp": "2023-11-14T22:13:20Z", "from": ada,
		"text":         "<at>Ice</at> what is new, <at>Bob</at>?",
		"conversation": map[string]any{"id": "19:chan@thread.tacv2;messageid=1700000000001", "conversationType": "channel", "tenantId": "TENANT"},
		"channelData":  map[string]any{"team": map[string]any{"id": "19:team", "name": "Lab"}, "channel": map[string]any{"id": "19:chan@thread.tacv2", "name": "General"}},
		"entities": []map[string]any{{"type": "mention", "text": "<at>Ice</at>", "mentioned": map[string]any{"id": "28:APP"}},
			{"type": "mention", "text": "<at>Bob</at>", "mentioned": map[string]any{"id": "29:bob"}}},
		"attachments": []map[string]any{{"contentType": "text/html", "content": "<p>what is new</p>"},
			{"contentType": "image/png", "contentUrl": server.URL + "/files/picture", "name": "shot.png"}}}

	// A post nobody signed, one signed for another bot and one signed for another service are all turned away
	for name, token := range map[string]string{"no token": "", "another bot": sign(wire.Claims{"iss": "https://api.botframework.com", "aud": "OTHER", "serviceurl": service}),
		"another service": sign(wire.Claims{"iss": "https://api.botframework.com", "aud": "APP", "serviceurl": "https://elsewhere.example/"}),
		"another signer":  sign(wire.Claims{"iss": "https://evil.example", "aud": "APP", "serviceurl": service})} {
		if status, _ := post(token, channel); status != http.StatusUnauthorized {
			t.Errorf("a post with %s was answered %d", name, status)
		}
	}
	if status, _ := post(good, channel); status != http.StatusOK {
		t.Fatalf("a post of Teams' was answered %d", status)
	}
	got := heard.Next(t)
	if got.ID != "1700000000001" || got.Chat.ID != "19:chan@thread.tacv2" || got.Chat.Thread != "1700000000001" || got.Chat.Kind != gateway.Channel ||
		got.Chat.Title != "Lab General" || got.Text != "what is new, @Bob?" || !got.Mentioned || got.Others ||
		got.From.ID != "11111111-1111-1111-1111-111111111111" || got.From.Name != "Ada" {
		t.Errorf("the channel's message came as %+v", got)
	}
	if len(got.Files) != 1 || got.Files[0].Kind != gateway.Image || got.Files[0].ID == "" {
		t.Fatalf("the picture came as %+v", got.Files)
	}
	body, err := b.Fetch(context.Background(), got.Files[0])
	if err != nil {
		t.Fatal(err)
	}
	if data, _ := io.ReadAll(body); string(data) != "png bytes" {
		t.Errorf("the picture's bytes came as %q", data)
	}
	if name := b.Identity().Name; name != "Ice" {
		t.Errorf("the bot is called %q", name)
	}

	ctx := context.Background()
	sent, err := b.Send(ctx, got.Chat, gateway.Outgoing{Text: "**Pick** one", Buttons: [][]gateway.Button{{{Label: "Yes", Data: "ap:1:once"},
		{Label: "Docs", URL: "https://example.com"}}}})
	if err != nil || sent.ID() != "act1" {
		t.Fatalf("Send = %v, %v", sent, err)
	}
	api.mu.Lock()
	first, where := api.posted[0], api.paths[0]
	api.mu.Unlock()
	if where != "/teams/v3/conversations/19:chan@thread.tacv2;messageid=1700000000001/activities" || first["text"] != "**Pick** one" {
		t.Errorf("the answer went to %s as %v", where, first)
	}
	actions := first["attachments"].([]any)[0].(map[string]any)["content"].(map[string]any)["actions"].([]any)
	if len(actions) != 2 || actions[0].(map[string]any)["data"].(map[string]any)["icebath"] != "ap:1:once" || actions[1].(map[string]any)["type"] != "Action.OpenUrl" {
		t.Errorf("the choices went as %v", actions)
	}
	// A pressed choice comes as a press under the bot's message, and an answer to the bot's message as one that calls it
	if status, _ := post(good, map[string]any{"type": "message", "id": "p1", "from": ada, "replyToId": "act1", "value": map[string]any{"icebath": "ap:1:once"},
		"conversation": map[string]any{"id": "19:chan@thread.tacv2;messageid=1700000000001", "conversationType": "channel"}}); status != http.StatusOK {
		t.Fatalf("a pressed choice was answered %d", status)
	}
	if press := heard.Next(t); press.Press == nil || press.Press.Data != "ap:1:once" || press.Press.Message != "act1" {
		t.Errorf("the pressed choice came as %+v", press.Press)
	}
	status, line := post(good, map[string]any{"type": "invoke", "name": "adaptiveCard/action", "id": "p2", "from": ada, "replyToId": "act1",
		"value":        map[string]any{"action": map[string]any{"type": "Action.Execute", "data": map[string]any{"icebath": "ap:1:deny"}}},
		"conversation": map[string]any{"id": "a:direct", "conversationType": "personal"}})
	if status != http.StatusOK || !strings.Contains(line, "Got it.") {
		t.Errorf("a choice pressed the newer way was answered %d %s", status, line)
	}
	if press := heard.Next(t); press.Press == nil || press.Press.Data != "ap:1:deny" || press.Chat.Kind != gateway.Direct {
		t.Errorf("the choice pressed the newer way came as %+v", press)
	}
	post(good, map[string]any{"type": "message", "id": "m3", "from": ada, "replyToId": "act1", "text": "and then?",
		"conversation": map[string]any{"id": "19:group@thread.v2", "conversationType": "groupChat"}})
	if reply := heard.Next(t); !reply.Mentioned || reply.Reply == nil || !reply.Reply.Own || reply.Chat.Kind != gateway.Group {
		t.Errorf("an answer to the bot's message came as %+v", reply)
	}
	// A message its writer changed comes as it stands now under the id it had, and one taken back as one that is gone
	post(good, map[string]any{"type": "messageUpdate", "id": "m3", "from": ada, "text": "and what then?", "channelData": map[string]any{"eventType": "editMessage"},
		"conversation": map[string]any{"id": "19:group@thread.v2", "conversationType": "groupChat"}})
	if changed := heard.Next(t); changed.ID != "m3" || !changed.Edited || changed.Text != "and what then?" || changed.Chat.ID != "19:group@thread.v2" {
		t.Errorf("the changed message came as %+v", changed)
	}
	post(good, map[string]any{"type": "messageDelete", "id": "m3", "from": ada, "channelData": map[string]any{"eventType": "softDeleteMessage"},
		"conversation": map[string]any{"id": "19:group@thread.v2", "conversationType": "groupChat"}})
	if gone := heard.Next(t); gone.ID != "m3" || !gone.Withdrawn || gone.Chat.ID != "19:group@thread.v2" || gone.Text != "" {
		t.Errorf("the message taken back came as %+v", gone)
	}

	if err := b.Edit(ctx, got.Chat, "act1", gateway.Outgoing{Text: "Picked."}); err != nil {
		t.Fatal(err)
	}
	if err := b.Typing(ctx, got.Chat); err != nil {
		t.Fatal(err)
	}

	// A small picture goes inside the message, a file in a channel into the channel's files, and in a group chat nowhere
	folder := t.TempDir()
	picture, report := filepath.Join(folder, "chart.png"), filepath.Join(folder, "report.pdf")
	os.WriteFile(picture, []byte("png"), 0o600)
	os.WriteFile(report, []byte("%PDF"), 0o600)
	if _, err := b.Send(ctx, got.Chat, gateway.Outgoing{Files: []gateway.File{{Kind: gateway.Image, Name: "chart.png", Path: picture}}}); err != nil {
		t.Fatal(err)
	}
	if _, err := b.Send(ctx, got.Chat, gateway.Outgoing{Files: []gateway.File{{Kind: gateway.Document, Name: "report.pdf", Path: report}}}); err != nil {
		t.Fatal(err)
	}
	if _, err := b.Send(ctx, gateway.Chat{ID: "19:group@thread.v2", Kind: gateway.Group}, gateway.Outgoing{Files: []gateway.File{{Kind: gateway.Document,
		Name: "report.pdf", Path: report}}}); err == nil {
		t.Error("a file was sent into a group chat, where Teams gives a bot no place for one")
	} else if _, ok := err.(*gateway.Refusal); !ok {
		t.Errorf("a file for a group chat gave %v, want a refusal for good", err)
	}

	// In a chat with one person the file is offered, and sent once the person says yes
	direct := gateway.Chat{ID: "a:direct", Kind: gateway.Direct}
	offered, err := b.Send(ctx, direct, gateway.Outgoing{Files: []gateway.File{{Kind: gateway.Document, Name: "report.pdf", Path: report}}})
	if err != nil {
		t.Fatal(err)
	}
	api.mu.Lock()
	card := api.posted[len(api.posted)-1]["attachments"].([]any)[0].(map[string]any)
	api.mu.Unlock()
	word := card["content"].(map[string]any)["acceptContext"].(map[string]any)["id"].(string)
	if card["contentType"] != "application/vnd.microsoft.teams.card.file.consent" || word == "" {
		t.Fatalf("the file was offered as %v", card)
	}
	os.Remove(report)
	post(good, map[string]any{"type": "invoke", "name": "fileConsent/invoke", "id": "c1", "from": ada, "replyToId": offered.ID(),
		"conversation": map[string]any{"id": "a:direct", "conversationType": "personal"},
		"value": map[string]any{"type": "fileUpload", "action": "accept", "context": map[string]any{"id": word}, "uploadInfo": map[string]any{
			"uploadUrl": server.URL + "/upload/one", "contentUrl": "https://contoso-my.sharepoint.com/report.pdf", "name": "report.pdf",
			"uniqueId": "UNIQUE", "fileType": "pdf"}}})
	deadline := time.Now().Add(5 * time.Second)
	for {
		api.mu.Lock()
		last := api.posted[len(api.posted)-1]
		api.mu.Unlock()
		if attachments, ok := last["attachments"].([]any); ok && attachments[0].(map[string]any)["contentType"] == "application/vnd.microsoft.teams.card.file.info" &&
			attachments[0].(map[string]any)["contentUrl"] == "https://contoso-my.sharepoint.com/report.pdf" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the file a person allowed was never shown: the last post is %v", last)
		}
		time.Sleep(20 * time.Millisecond)
	}

	// A person the bot never heard from, named by the id of their organisation's, gets a chat opened with them
	if _, err := b.Send(ctx, gateway.Chat{ID: "22222222-2222-2222-2222-222222222222"}, gateway.Outgoing{Text: "hello"}); err != nil {
		t.Fatal(err)
	}

	api.mu.Lock()
	defer api.mu.Unlock()
	if len(api.edited) != 1 || api.edited[0]["text"] != "Picked." || api.edited[0]["attachments"] != nil {
		t.Errorf("the edit went as %v", api.edited)
	}
	if string(api.uploaded["/upload/one"]) != "%PDF" || len(api.ranges) != 1 || api.ranges[0] != "bytes 0-3/4" {
		t.Errorf("the allowed file was put as %q in %v", api.uploaded["/upload/one"], api.ranges)
	}
	if string(api.uploaded["/graph/drives/DRIVE/items/FOLDER:/report.pdf:/content"]) != "%PDF" {
		t.Errorf("the channel's file was put as %v", api.uploaded)
	}
	if len(api.deleted) != 1 || !strings.HasSuffix(api.deleted[0], "/activities/"+offered.ID()) {
		t.Errorf("the question of the offer was taken out as %v", api.deleted)
	}
	var inline, shared, typing bool
	for _, activity := range api.posted {
		typing = typing || activity["type"] == "typing"
		attachments, _ := activity["attachments"].([]any)
		for _, attachment := range attachments {
			one := attachment.(map[string]any)
			address, _ := one["contentUrl"].(string)
			inline = inline || address == "data:image/png;base64,"+base64.StdEncoding.EncodeToString([]byte("png"))
			if address == "https://contoso.sharepoint.com/report.pdf" {
				shared = one["content"].(map[string]any)["uniqueId"] == "11111111-2222-3333-4444-555555555555"
			}
		}
	}
	if !inline || !shared || !typing {
		t.Errorf("of the picture inside a message, the channel's file and the writing mark, sent were %v %v %v", inline, shared, typing)
	}
	if last := api.paths[len(api.paths)-1]; last != "/teams/v3/conversations/a:opened/activities" {
		t.Errorf("the message for a person never heard from went to %s", last)
	}
	bot, files := false, false
	for _, scope := range api.scopes {
		bot = bot || scope == "/TENANT/oauth2/v2.0/token https://api.botframework.com/.default"
		files = files || scope == "/TENANT/oauth2/v2.0/token https://graph.microsoft.com/.default"
	}
	if !bot || !files {
		t.Errorf("the bot signed in as %v", api.scopes)
	}
	if kept, err := os.ReadFile(filepath.Join(link.Folder(), "conversations.json")); err != nil || !strings.Contains(string(kept), "19:chan@thread.tacv2") {
		t.Errorf("the chats are kept as %s, %v", kept, err)
	}
}

func TestTeamsSecretRefused(t *testing.T) {
	server := httptest.NewServer(&fake{uploaded: map[string][]byte{}})
	defer server.Close()
	cfg := gatewaytest.Config(t, teamsconfig.Register, map[string]any{teamsconfig.ClientID: "APP", teamsconfig.ClientSecret: "WRONG",
		teamsconfig.WebhookListen: "127.0.0.1:0", teamsconfig.LoginURL: server.URL})
	platform := gatewaytest.Platform(t, Register)
	link, _ := gatewaytest.Link(t, cfg, platform)
	if _, err := platform.Connect(context.Background(), link); err == nil || !strings.Contains(err.Error(), "Invalid client secret") {
		t.Errorf("a secret Microsoft does not take gave %v", err)
	}
}

func TestTeamsAddresses(t *testing.T) {
	platform := gatewaytest.Platform(t, Register)
	for address, want := range map[string]gateway.Chat{"19:chan@thread.tacv2": {ID: "19:chan@thread.tacv2"}, "a:1xyz": {ID: "a:1xyz"},
		"19:chan@thread.tacv2:1700000000001":   {ID: "19:chan@thread.tacv2", Thread: "1700000000001"},
		"11111111-1111-1111-1111-111111111111": {ID: "11111111-1111-1111-1111-111111111111"}} {
		if got := platform.Address(address); got != want {
			t.Errorf("the address %q names %+v, want %+v", address, got, want)
		}
	}
}
