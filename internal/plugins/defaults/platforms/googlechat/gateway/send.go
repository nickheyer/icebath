package gateway

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"mime"
	"mime/multipart"
	"net/http"
	"net/textproto"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/nickheyer/icebath/v2/internal/gateway"
	"github.com/nickheyer/icebath/v2/internal/gateway/wire"
	chatconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/platforms/googlechat/config"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Largest file Google Chat takes
const uploadLimit = 200 << 20

// Where Google sends a person back after they signed in: an address nothing answers, which the person copies from their browser
const redirect = "http://localhost:1"

// Command a person allows the agent to send files as them with
const setupCommand = "/setup-files"

// How long a sign-in that was started waits for its code
const signInFor = 15 * time.Minute

// A sign-in that was started and waits for the code Google gives the person
type signIn struct {
	state, verifier string
	at              time.Time
}

// Wraps a refusal no later try mends, a space the app is not in or may not write in, so the host gives the message up
func settled(err error) error {
	if failed, ok := errors.AsType[*wire.Error](err); ok && (failed.Status == http.StatusForbidden || failed.Status == http.StatusNotFound ||
		failed.Status == http.StatusBadRequest) {
		return gateway.Refuse(fmt.Errorf("Google Chat refused it: %s", strs.Sentence(refusal(failed))))
	}
	return err
}

// What Google said went wrong, in its own words where it gave any
func refusal(failed *wire.Error) string {
	var body struct {
		Error struct {
			Message string `json:"message"`
		} `json:"error"`
		Description string `json:"error_description"`
	}
	json.Unmarshal([]byte(failed.Body), &body)
	return strs.Line(strs.Filled(body.Error.Message, body.Description, failed.Error()))
}

// The choices under a message as a card of buttons, nil for none
func (a *app) card(rows [][]gateway.Button) []map[string]any {
	var buttons []map[string]any
	for _, row := range rows {
		for _, button := range row {
			click := map[string]any{"action": map[string]any{"function": a.function,
				"parameters": []map[string]string{{"key": "icebath", "value": button.Data}}}}
			if button.URL != "" {
				click = map[string]any{"openLink": map[string]any{"url": button.URL}}
			}
			buttons = append(buttons, map[string]any{"text": button.Label, "onClick": click})
		}
	}
	if len(buttons) == 0 {
		return nil
	}
	return []map[string]any{{"cardId": "choices", "card": map[string]any{"sections": []map[string]any{{"widgets": []map[string]any{
		{"buttonList": map[string]any{"buttons": buttons}}}}}}}}
}

// Posts a message into the space with the token given, in the thread of the chat where it has one
func (a *app) create(ctx context.Context, token *wire.Token, chat gateway.Chat, body map[string]any) (string, error) {
	address := a.api + "/v1/" + chat.ID + "/messages"
	if chat.Thread != "" {
		body["thread"] = map[string]any{"name": chat.Thread}
		address += "?messageReplyOption=REPLY_MESSAGE_FALLBACK_TO_NEW_THREAD"
	}
	var posted struct {
		Name string `json:"name"`
	}
	if err := a.as(ctx, token, http.MethodPost, address, body, &posted); err != nil {
		return "", settled(err)
	}
	return posted.Name, nil
}

// Posts the message: its text with its choices as a card, then each file the way Google takes files
func (a *app) Send(ctx context.Context, chat gateway.Chat, out gateway.Outgoing) (gateway.Sent, error) {
	if !strings.HasPrefix(chat.ID, "spaces/") {
		return gateway.Sent{}, gateway.Refuse(fmt.Errorf("%q is no space of Google Chat. A space is named as spaces/ and its id.", chat.ID))
	}
	var sent gateway.Sent
	if out.Text != "" || len(out.Buttons) > 0 {
		// The message that said a reply is being written becomes the reply, where it is still there
		if shown := a.taken(chat); shown != "" && a.Edit(ctx, chat, shown, out) == nil {
			sent.IDs = append(sent.IDs, shown)
		} else {
			body := map[string]any{"text": out.Text}
			if card := a.card(out.Buttons); card != nil {
				body["cardsV2"] = card
			}
			name, err := a.create(ctx, a.token, chat, body)
			if err != nil {
				return sent, err
			}
			sent.IDs = append(sent.IDs, name)
		}
	}
	for _, file := range out.Files {
		name, err := a.file(ctx, chat, file)
		if err != nil {
			return sent, err
		}
		sent.IDs = append(sent.IDs, name)
	}
	return sent, nil
}

// Changes a message the app posted to the text and choices given
func (a *app) Edit(ctx context.Context, _ gateway.Chat, target string, out gateway.Outgoing) error {
	body := map[string]any{"text": out.Text, "cardsV2": []map[string]any{}}
	if card := a.card(out.Buttons); card != nil {
		body["cardsV2"] = card
	}
	return settled(a.call(ctx, http.MethodPatch, a.api+"/v1/"+target+"?updateMask=text,cardsV2", body, nil))
}

// Where the message that says a reply is being written is kept: by the space and the thread
func writingIn(chat gateway.Chat) string {
	return chat.ID + "|" + chat.Thread
}

// Shows that a reply is being written, as Google Chat has no sign of writing of its own: a message that says so is posted once, and
// the reply takes its place. A profile that turns the sign of writing off is asked for none, so none is posted
func (a *app) Typing(ctx context.Context, chat gateway.Chat) error {
	if !strings.HasPrefix(chat.ID, "spaces/") {
		return nil
	}
	a.mu.Lock()
	if _, shown := a.typing[writingIn(chat)]; shown {
		a.mu.Unlock()
		return nil
	}
	a.typing[writingIn(chat)] = ""
	says := a.says(chat)
	a.mu.Unlock()
	name, err := a.create(ctx, a.token, chat, map[string]any{"text": says})
	a.mu.Lock()
	_, wanted := a.typing[writingIn(chat)]
	if err != nil || !wanted {
		delete(a.typing, writingIn(chat))
		a.mu.Unlock()
		// A reply that came while the message was posted needs it no longer
		if err == nil {
			a.call(ctx, http.MethodDelete, a.api+"/v1/"+name, nil, nil)
		}
		return err
	}
	a.typing[writingIn(chat)] = name
	a.mu.Unlock()
	return nil
}

// What the message that says a reply is being written says in the chat: what the bot does now, else the thinking words of the profile,
// the app's own where it set none; the lock held
func (a *app) says(chat gateway.Chat) string {
	if doing := a.status[writingIn(chat)]; doing != "" {
		return "icebath " + doing
	}
	return strs.Filled(a.link.ThinkingWords(), chatconfig.ThinkingWords)
}

// Shows what the bot does now in the message that says a reply is being written, which goes back to the thinking words once the text
// is empty; Google Chat has no line of its own for it, so nothing else shows it. Without such a message, as for a profile that turned
// the sign of writing off, nothing is shown
func (a *app) ShowStatus(ctx context.Context, chat gateway.Chat, text string) error {
	if !strings.HasPrefix(chat.ID, "spaces/") {
		return nil
	}
	a.mu.Lock()
	if text = strings.TrimSpace(text); text == "" {
		delete(a.status, writingIn(chat))
	} else {
		a.status[writingIn(chat)] = text
	}
	name, says := a.typing[writingIn(chat)], a.says(chat)
	a.mu.Unlock()
	// None is shown yet, or one is being posted, which says the status itself
	if name == "" {
		return nil
	}
	return settled(a.call(ctx, http.MethodPatch, a.api+"/v1/"+name+"?updateMask=text", map[string]any{"text": says}, nil))
}

// The message of the chat that says a reply is being written, which is the chat's no longer; empty where there is none yet
func (a *app) taken(chat gateway.Chat) string {
	a.mu.Lock()
	defer a.mu.Unlock()
	name := a.typing[writingIn(chat)]
	delete(a.typing, writingIn(chat))
	return name
}

// Takes back the message that said a reply is being written once the agent has nothing more to write in the chat, as no reply took
// its place
func (a *app) Finished(ctx context.Context, chat gateway.Chat) {
	a.mu.Lock()
	delete(a.status, writingIn(chat))
	a.mu.Unlock()
	if name := a.taken(chat); name != "" {
		a.call(ctx, http.MethodDelete, a.api+"/v1/"+name, nil, nil)
	}
}

// Takes back a message the app posted
func (a *app) Delete(ctx context.Context, _ gateway.Chat, target string) error {
	return settled(a.call(ctx, http.MethodDelete, a.api+"/v1/"+target, nil, nil))
}

// What Google Chat tells of a space: its name, and whether it is a chat with one person
func (a *app) Describe(ctx context.Context, id string) (gateway.Chat, error) {
	if !strings.HasPrefix(id, "spaces/") {
		return gateway.Chat{}, gateway.Refuse(fmt.Errorf("%q is no space of Google Chat. A space is named as spaces/ and its id.", id))
	}
	var found space
	if err := a.call(ctx, http.MethodGet, a.api+"/v1/"+id, nil, &found); err != nil {
		return gateway.Chat{}, settled(err)
	}
	return place(found, ""), nil
}

// The spaces the app is in
func (a *app) Chats(ctx context.Context) ([]gateway.Chat, error) {
	var out []gateway.Chat
	for page := ""; ; {
		var listed struct {
			Spaces []space `json:"spaces"`
			Next   string  `json:"nextPageToken"`
		}
		if err := a.call(ctx, http.MethodGet, a.api+"/v1/spaces?pageSize=200&pageToken="+url.QueryEscape(page), nil, &listed); err != nil {
			return nil, err
		}
		for _, one := range listed.Spaces {
			out = append(out, place(one, ""))
		}
		if page = listed.Next; page == "" {
			return out, nil
		}
	}
}

// Sends one file. A file with an address of its own is shown by that address, a picture as a picture; a file of this computer is put
// into the space as a person who allowed that, the one who wrote last there before the others
func (a *app) file(ctx context.Context, chat gateway.Chat, file gateway.File) (string, error) {
	name := strs.Filled(file.Name, filepath.Base(file.Path), "file")
	if file.Path == "" {
		if file.Kind == gateway.Image || file.Kind == gateway.Animation || file.Kind == gateway.Sticker {
			return a.create(ctx, a.token, chat, map[string]any{"cardsV2": []map[string]any{{"cardId": "picture", "card": map[string]any{
				"sections": []map[string]any{{"widgets": []map[string]any{{"image": map[string]any{"imageUrl": file.URL, "altText": name}}}}}}}}})
		}
		return a.create(ctx, a.token, chat, map[string]any{"text": "<" + file.URL + "|" + name + ">"})
	}
	info, err := os.Stat(file.Path)
	if err != nil {
		return "", err
	}
	if info.Size() > uploadLimit {
		return "", gateway.Refuse(fmt.Errorf("The file is %s, more than the %s Google Chat takes.", strs.Size(float64(info.Size())),
			strs.Size(uploadLimit)))
	}
	if info.Size() == 0 {
		return "", gateway.Refuse(errors.New("The file holds nothing, and Google Chat takes no such file."))
	}
	a.mu.Lock()
	last := a.senders[chat.ID]
	a.mu.Unlock()
	people := a.allowed()
	// The person who wrote last in the chat is tried first, as a file is sent as someone who is in the space
	sort.SliceStable(people, func(i, j int) bool { return people[i] == last && people[j] != last })
	kind := strs.Filled(file.MIME, mime.TypeByExtension(strings.ToLower(filepath.Ext(name))), "application/octet-stream")
	for _, email := range people {
		token := a.user(email)
		reference, err := a.upload(ctx, token, chat, file.Path, name, kind)
		if failed, ok := errors.AsType[*wire.Error](err); ok && (failed.Status == http.StatusUnauthorized || failed.Status == http.StatusForbidden) {
			// Someone who is not in the space, or who took their leave back, is no one to send as here
			continue
		}
		if err != nil {
			return "", settled(err)
		}
		return a.create(ctx, token, chat, map[string]any{"attachment": []map[string]any{{"attachmentDataRef": reference}}})
	}
	if a.clientID == "" || a.clientSecret == "" {
		return "", gateway.Refuse(errors.New("Google Chat takes files from a person and not from an app. To send files, set Sign-in client " +
			"and Sign-in secret in /settings google chat, then write " + setupCommand + " to the app in a chat with it alone."))
	}
	return "", gateway.Refuse(errors.New("Google Chat takes files from a person and not from an app. Write " + setupCommand +
		" to the app in a chat with it alone to let it send files as you."))
}

// Puts the bytes of a file into the space as the person of the token, and gives what a message names the file by
func (a *app) upload(ctx context.Context, token *wire.Token, chat gateway.Chat, path, name, kind string) (json.RawMessage, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var body bytes.Buffer
	parts := multipart.NewWriter(&body)
	described, _ := parts.CreatePart(textproto.MIMEHeader{"Content-Type": {"application/json; charset=UTF-8"}})
	json.NewEncoder(described).Encode(map[string]string{"filename": name})
	content, _ := parts.CreatePart(textproto.MIMEHeader{"Content-Type": {kind}})
	content.Write(data)
	parts.Close()
	bearer, err := token.Get(ctx)
	if err != nil {
		return nil, err
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, a.api+"/upload/v1/"+chat.ID+"/attachments:upload?uploadType=multipart", &body)
	if err != nil {
		return nil, err
	}
	request.Header.Set("Authorization", "Bearer "+bearer)
	request.Header.Set("Content-Type", "multipart/related; boundary="+parts.Boundary())
	var uploaded struct {
		Reference json.RawMessage `json:"attachmentDataRef"`
	}
	if err := wire.Do(a.client, request, &uploaded); err != nil {
		return nil, err
	}
	if len(uploaded.Reference) == 0 {
		return nil, errors.New("Google Chat took the file and did not say what to name it by.")
	}
	return uploaded.Reference, nil
}

// Folder the sign-ins of the people who allowed the agent to send files as them are kept in
func (a *app) usersFolder() string {
	return filepath.Join(a.link.Folder(), "users")
}

// Characters of an address that are no part of the name of the file its sign-in is kept in
var unfit = regexp.MustCompile(`[^a-z0-9._@-]+`)

// File the sign-in of the person of the address is kept in
func (a *app) userPath(email string) string {
	return filepath.Join(a.usersFolder(), unfit.ReplaceAllString(strings.ToLower(email), "_")+".json")
}

// Addresses of the people who allowed the agent to send files as them
func (a *app) allowed() []string {
	entries, _ := os.ReadDir(a.usersFolder())
	var out []string
	for _, entry := range entries {
		if email, ok := strings.CutSuffix(entry.Name(), ".json"); ok {
			out = append(out, email)
		}
	}
	return out
}

// What is kept of a person's sign-in
type kept struct {
	Email   string `json:"email"`
	Refresh string `json:"refresh_token"`
}

// The token of a person who allowed the agent to send files as them, renewed from what is kept of their sign-in
func (a *app) user(email string) *wire.Token {
	a.mu.Lock()
	defer a.mu.Unlock()
	if token := a.users[email]; token != nil {
		return token
	}
	token := &wire.Token{Fetch: func(ctx context.Context) (string, time.Duration, error) {
		var saved kept
		data, err := os.ReadFile(a.userPath(email))
		if err != nil || json.Unmarshal(data, &saved) != nil || saved.Refresh == "" {
			return "", 0, &wire.Error{Status: http.StatusUnauthorized, Body: "nothing is kept of the sign-in"}
		}
		return a.grant(ctx, a.tokenURL, url.Values{"grant_type": {"refresh_token"}, "refresh_token": {saved.Refresh},
			"client_id": {a.clientID}, "client_secret": {a.clientSecret}})
	}}
	a.users[email] = token
	return token
}

// Answers the command a person allows the agent to send files as them with: it says how things stand, starts a sign-in, takes the code
// Google gave the person, or takes the leave back
func (a *app) Command(ctx context.Context, message gateway.Message) (string, bool) {
	fields := strings.Fields(message.Text)
	if len(fields) == 0 || !strings.EqualFold(fields[0], setupCommand) {
		return "", false
	}
	email := ""
	for _, alias := range message.From.Aliases {
		if strings.Contains(alias, "@") {
			email = strings.ToLower(alias)
		}
	}
	switch {
	case message.Chat.Kind != gateway.Direct:
		return "Write " + setupCommand + " to me in a chat with me alone, as its answer carries a code that is yours.", true
	case email == "":
		return "Google Chat did not say what your address is, so I can't send files as you.", true
	case a.clientID == "" || a.clientSecret == "":
		return "Sending files is not set up here. Whoever runs this agent sets Sign-in client and Sign-in secret in its settings for " +
			"Google Chat first.", true
	}
	argument := strings.TrimSpace(strings.TrimSpace(message.Text)[len(fields[0]):])
	switch strings.ToLower(argument) {
	case "":
		if _, err := os.Stat(a.userPath(email)); err == nil {
			return "I may send files as " + email + ". Write " + setupCommand + " revoke to take that back.", true
		}
		return "Google Chat takes files from a person and not from an app, so I send files as you once you allow it. Write " +
			setupCommand + " start to begin.", true
	case "start":
		verifier, state := strs.Token(64), strs.Token(24)
		challenge := sha256.Sum256([]byte(verifier))
		a.mu.Lock()
		a.pending[email] = signIn{state: state, verifier: verifier, at: time.Now()}
		a.mu.Unlock()
		query := url.Values{"response_type": {"code"}, "client_id": {a.clientID}, "redirect_uri": {redirect}, "scope": {userScope},
			"state": {state}, "code_challenge": {base64.RawURLEncoding.EncodeToString(challenge[:])}, "code_challenge_method": {"S256"},
			"access_type": {"offline"}, "prompt": {"consent"}, "login_hint": {email}}
		return "Open this address and allow what it asks:\n\n" + a.authURL + "?" + query.Encode() + "\n\nYour browser then lands on a page " +
			"that does not load. Copy the whole address of that page and write it to me after " + setupCommand + ".", true
	case "revoke":
		return a.revoke(ctx, email), true
	}
	return a.exchange(ctx, email, argument), true
}

// Turns the code Google gave a person into a sign-in that is kept, and says how that went
func (a *app) exchange(ctx context.Context, email, pasted string) string {
	a.mu.Lock()
	started, ok := a.pending[email]
	a.mu.Unlock()
	if !ok || time.Since(started.at) > signInFor {
		return "No sign-in of yours waits for a code. Write " + setupCommand + " start to begin one."
	}
	code, state := pasted, ""
	if parsed, err := url.Parse(pasted); err == nil && parsed.Query().Get("code") != "" {
		code, state = parsed.Query().Get("code"), parsed.Query().Get("state")
	} else if parsed != nil && parsed.Query().Get("error") != "" {
		return "Google did not allow it: " + parsed.Query().Get("error") + ". Write " + setupCommand + " start to try again."
	}
	if state != "" && state != started.state {
		return "That address is of another sign-in than the one you started last. Write " + setupCommand + " start to begin anew."
	}
	form := url.Values{"grant_type": {"authorization_code"}, "code": {code}, "redirect_uri": {redirect}, "client_id": {a.clientID},
		"client_secret": {a.clientSecret}, "code_verifier": {started.verifier}}
	reading, cancel := context.WithTimeout(ctx, callLimit)
	defer cancel()
	request, err := http.NewRequestWithContext(reading, http.MethodPost, a.tokenURL, strings.NewReader(form.Encode()))
	if err != nil {
		return "The sign-in could not be finished: " + strs.Full(err.Error())
	}
	request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	var granted struct {
		Refresh string `json:"refresh_token"`
	}
	if err := wire.Do(a.client, request, &granted); err != nil {
		if failed, ok := errors.AsType[*wire.Error](err); ok {
			return "Google did not take the code: " + refusal(failed) + ". It may have run out. Write " + setupCommand + " start to try again."
		}
		return "Google could not be reached to finish the sign-in: " + strs.Full(err.Error())
	}
	if granted.Refresh == "" {
		return "Google gave nothing to keep the sign-in by. Write " + setupCommand + " start to try again."
	}
	data, _ := json.MarshalIndent(kept{Email: email, Refresh: granted.Refresh}, "", "  ")
	if err := os.MkdirAll(a.usersFolder(), 0o700); err == nil {
		err = fsx.Write(a.userPath(email), data, 0o600)
	}
	if err != nil {
		return "The sign-in could not be kept: " + strs.Full(err.Error())
	}
	a.mu.Lock()
	delete(a.pending, email)
	delete(a.users, email)
	a.mu.Unlock()
	return "I may now send files as " + email + ". Write " + setupCommand + " revoke to take that back."
}

// Takes back a person's leave to send files as them, at Google and here
func (a *app) revoke(ctx context.Context, email string) string {
	var saved kept
	data, err := os.ReadFile(a.userPath(email))
	if err != nil || json.Unmarshal(data, &saved) != nil {
		return "I may not send files as " + email + ", so there is nothing to take back."
	}
	reading, cancel := context.WithTimeout(ctx, callLimit)
	defer cancel()
	told := true
	request, err := http.NewRequestWithContext(reading, http.MethodPost, strings.TrimSuffix(a.tokenURL, "/token")+"/revoke",
		strings.NewReader(url.Values{"token": {saved.Refresh}}.Encode()))
	if err == nil {
		request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		err = wire.Do(a.client, request, nil)
	}
	// A sign-in Google no longer knows is taken back already
	if failed, ok := errors.AsType[*wire.Error](err); err != nil && !(ok && failed.Status == http.StatusBadRequest) {
		told = false
	}
	os.Remove(a.userPath(email))
	a.mu.Lock()
	delete(a.users, email)
	a.mu.Unlock()
	if !told {
		return "I no longer send files as " + email + ". Google could not be told, so take the leave back in your Google account too, " +
			"under Security, Third-party access."
	}
	return "I no longer send files as " + email + "."
}
