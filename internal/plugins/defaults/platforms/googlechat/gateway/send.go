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
	"sync"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/gateway"
	"github.com/lotekrelay/icebath/v2/internal/gateway/wire"
	chatconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/platforms/googlechat/config"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Maximum file upload size accepted by Google Chat.
const uploadLimit = 200 << 20

// Loopback OAuth redirect URI copied from the browser address bar during /setup-files.
const redirect = "http://localhost:1"

// Slash command users run to authorize file uploads.
const setupCommand = "/setup-files"

// Lifetime of a pending OAuth PKCE authorization state.
const signInFor = 15 * time.Minute

// Pending PKCE authorization flow.
type signIn struct {
	state, verifier string
	at              time.Time
}

// settled marks permanent 4xx Google Chat API errors as non-retryable.
func settled(err error) error {
	if failed, ok := errors.AsType[*wire.Error](err); ok && (failed.Status == http.StatusForbidden || failed.Status == http.StatusNotFound ||
		failed.Status == http.StatusBadRequest) {
		return gateway.Refuse(fmt.Errorf("Google Chat rejected the request: %s", strs.Sentence(refusal(failed))))
	}
	return err
}

// refusal extracts the error message from a Google API error response.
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

// card builds a Google Chat cardsV2 button widget from button rows.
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

// create posts a message to a space (and thread, if set) using the given token.
func (a *app) create(ctx context.Context, token *wire.Token, chat gateway.Chat, body map[string]any) (string, error) {
	address := a.api + "/v1/" + chat.ID + "/messages"
	if chat.Thread != "" {
		body["thread"] = map[string]any{"name": chat.Thread}
		address += "?messageReplyOption=REPLY_MESSAGE_FALLBACK_TO_NEW_THREAD"
	}
	var posted struct {
		Name   string `json:"name"`
		Thread struct {
			Name string `json:"name"`
		} `json:"thread"`
	}
	if err := a.as(ctx, token, http.MethodPost, address, body, &posted); err != nil {
		// A space that refuses the app or no longer exists is lost for good (a missing thread falls back to a new one), so scheduled
		// deliveries stop trying it until it is reached again.
		if failed, ok := errors.AsType[*wire.Error](err); ok && (failed.Status == http.StatusForbidden || failed.Status == http.StatusNotFound) {
			return "", gateway.RefuseGone(fmt.Errorf("Google Chat rejected the request: %s", strs.Sentence(refusal(failed))))
		}
		return "", settled(err)
	}
	// Count the thread the reply landed in, so a user replying in the bot's thread is read as a side thread, not the main flow.
	if chat.Kind == gateway.Direct {
		a.counted(chat.ID, posted.Thread.Name)
	}
	return posted.Name, nil
}

// Send delivers message text, buttons, and file attachments to a Google Chat space.
func (a *app) Send(ctx context.Context, chat gateway.Chat, out gateway.Outgoing) (gateway.Sent, error) {
	if !strings.HasPrefix(chat.ID, "spaces/") {
		return gateway.Sent{}, gateway.Refuse(fmt.Errorf("%q is not a valid Google Chat space ID (expected spaces/<id>).", chat.ID))
	}
	var sent gateway.Sent
	if out.Text != "" || len(out.Buttons) > 0 {
		// Reuse the placeholder typing message when present.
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

// Edit updates a previously sent message's text and card buttons.
func (a *app) Edit(ctx context.Context, _ gateway.Chat, target string, out gateway.Outgoing) error {
	body := map[string]any{"text": out.Text, "cardsV2": []map[string]any{}}
	if card := a.card(out.Buttons); card != nil {
		body["cardsV2"] = card
	}
	return settled(a.call(ctx, http.MethodPatch, a.api+"/v1/"+target+"?updateMask=text,cardsV2", body, nil))
}

// writingIn returns the map key for a space and optional thread.
func writingIn(chat gateway.Chat) string {
	return chat.ID + "|" + chat.Thread
}

// Typing posts a temporary status message because Google Chat has no native typing indicator.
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
		// Delete the placeholder if the reply finished before creation returned.
		if err == nil {
			a.call(ctx, http.MethodDelete, a.api+"/v1/"+name, nil, nil)
		}
		return err
	}
	a.typing[writingIn(chat)] = name
	a.mu.Unlock()
	return nil
}

// says returns the current status or typing placeholder text (caller must hold a.mu).
func (a *app) says(chat gateway.Chat) string {
	if doing := a.status[writingIn(chat)]; doing != "" {
		return "icebath " + doing
	}
	return strs.Filled(a.link.ThinkingWords(), chatconfig.ThinkingWords)
}

// ShowStatus updates the typing placeholder message with the current activity.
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
	// Skip patching if no placeholder message exists yet.
	if name == "" {
		return nil
	}
	return settled(a.call(ctx, http.MethodPatch, a.api+"/v1/"+name+"?updateMask=text", map[string]any{"text": says}, nil))
}

// taken pops and returns the active placeholder message name for chat.
func (a *app) taken(chat gateway.Chat) string {
	a.mu.Lock()
	defer a.mu.Unlock()
	name := a.typing[writingIn(chat)]
	delete(a.typing, writingIn(chat))
	return name
}

// Finished deletes any leftover typing placeholder message.
func (a *app) Finished(ctx context.Context, chat gateway.Chat) {
	a.mu.Lock()
	delete(a.status, writingIn(chat))
	a.mu.Unlock()
	if name := a.taken(chat); name != "" {
		a.call(ctx, http.MethodDelete, a.api+"/v1/"+name, nil, nil)
	}
}

// Delete removes a message posted by the app.
func (a *app) Delete(ctx context.Context, _ gateway.Chat, target string) error {
	return settled(a.call(ctx, http.MethodDelete, a.api+"/v1/"+target, nil, nil))
}

// Describe fetches metadata for a Google Chat space.
func (a *app) Describe(ctx context.Context, id string) (gateway.Chat, error) {
	if !strings.HasPrefix(id, "spaces/") {
		return gateway.Chat{}, gateway.Refuse(fmt.Errorf("%q is not a valid Google Chat space ID (expected spaces/<id>).", id))
	}
	var found space
	if err := a.call(ctx, http.MethodGet, a.api+"/v1/"+id, nil, &found); err != nil {
		return gateway.Chat{}, settled(err)
	}
	return place(found, ""), nil
}

// Chats lists all Google Chat spaces the app belongs to.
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

// file sends a single attachment using a public URL or an authorized user's OAuth token.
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
		return "", gateway.Refuse(fmt.Errorf("File size (%s) exceeds Google Chat's %s upload limit.", strs.Size(float64(info.Size())),
			strs.Size(uploadLimit)))
	}
	if info.Size() == 0 {
		return "", gateway.Refuse(errors.New("Cannot upload an empty file to Google Chat."))
	}
	a.mu.Lock()
	last := a.senders[chat.ID]
	a.mu.Unlock()
	people := a.allowed()
	// Prefer the most recent sender in this space since uploads require space membership.
	sort.SliceStable(people, func(i, j int) bool { return people[i] == last && people[j] != last })
	kind := strs.Filled(file.MIME, mime.TypeByExtension(strings.ToLower(filepath.Ext(name))), "application/octet-stream")
	for _, email := range people {
		token := a.user(email)
		reference, err := a.upload(ctx, token, chat, file.Path, name, kind)
		if failed, ok := errors.AsType[*wire.Error](err); ok && (failed.Status == http.StatusUnauthorized || failed.Status == http.StatusForbidden) {
			// Skip users outside the space or with revoked tokens.
			continue
		}
		if err != nil {
			return "", settled(err)
		}
		return a.create(ctx, token, chat, map[string]any{"attachment": []map[string]any{{"attachmentDataRef": reference}}})
	}
	if a.clientID == "" || a.clientSecret == "" {
		return "", gateway.Refuse(errors.New("Google Chat only accepts file uploads from users, not apps. Set OAuth client ID " +
			"and OAuth client secret in /settings google chat, then run " + setupCommand + " in a direct chat."))
	}
	return "", gateway.Refuse(errors.New("Google Chat only accepts file uploads from users, not apps. Run " + setupCommand +
		" in a direct chat to authorize uploads as you."))
}

// upload transfers a file to a Google Chat space using a user's OAuth token and returns the attachment data reference.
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
		return nil, errors.New("Google Chat accepted the file but did not return its reference.")
	}
	return uploaded.Reference, nil
}

// Directory storing per-user OAuth refresh tokens.
func (a *app) usersFolder() string {
	return filepath.Join(a.link.Folder(), "users")
}

// Pattern of characters sanitized from email filenames.
var unfit = sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(`[^a-z0-9._@-]+`) })

// File path for a user's stored OAuth credentials.
func (a *app) userPath(email string) string {
	return filepath.Join(a.usersFolder(), unfit().ReplaceAllString(strings.ToLower(email), "_")+".json")
}

// Returns emails with stored upload authorization.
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

// Persisted per-user OAuth refresh token.
type kept struct {
	Email   string `json:"email"`
	Refresh string `json:"refresh_token"`
}

// Returns a refreshing OAuth token for an authorized user.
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
			return "", 0, &wire.Error{Status: http.StatusUnauthorized, Body: "the sign-in is not saved"}
		}
		return a.grant(ctx, a.tokenURL, url.Values{"grant_type": {"refresh_token"}, "refresh_token": {saved.Refresh},
			"client_id": {a.clientID}, "client_secret": {a.clientSecret}})
	}}
	a.users[email] = token
	return token
}

// Command handles the /setup-files slash command for authorizing or revoking user file uploads.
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
		return "Run " + setupCommand + " in a direct chat so the authorization link stays private.", true
	case email == "":
		return "Google Chat did not provide your email address, so file uploads cannot be authorized.", true
	case a.clientID == "" || a.clientSecret == "":
		return "File uploads are not configured. Set OAuth client ID and OAuth client secret in Google Chat settings first.", true
	}
	argument := strings.TrimSpace(strings.TrimSpace(message.Text)[len(fields[0]):])
	switch strings.ToLower(argument) {
	case "":
		if _, err := os.Stat(a.userPath(email)); err == nil {
			return "File uploads are authorized as " + email + ". Run " + setupCommand + " revoke to remove access.", true
		}
		return "Google Chat only accepts file uploads from users, not apps. Run " + setupCommand + " start to authorize uploads as you.", true
	case "start":
		verifier, state := strs.Token(64), strs.Token(24)
		challenge := sha256.Sum256([]byte(verifier))
		a.mu.Lock()
		a.pending[email] = signIn{state: state, verifier: verifier, at: time.Now()}
		a.mu.Unlock()
		query := url.Values{"response_type": {"code"}, "client_id": {a.clientID}, "redirect_uri": {redirect}, "scope": {userScope},
			"state": {state}, "code_challenge": {base64.RawURLEncoding.EncodeToString(challenge[:])}, "code_challenge_method": {"S256"},
			"access_type": {"offline"}, "prompt": {"consent"}, "login_hint": {email}}
		return "Open this URL and grant access:\n\n" + a.authURL + "?" + query.Encode() + "\n\nYour browser will redirect to a page " +
			"that does not load. Copy its full URL from the address bar and send it after " + setupCommand + ".", true
	case "revoke":
		return a.revoke(ctx, email), true
	}
	return a.exchange(ctx, email, argument), true
}

// exchange trades the authorization code for a refresh token and stores it for email.
func (a *app) exchange(ctx context.Context, email, pasted string) string {
	a.mu.Lock()
	started, ok := a.pending[email]
	a.mu.Unlock()
	if !ok || time.Since(started.at) > signInFor {
		return "No authorization flow is pending. Run " + setupCommand + " start first."
	}
	code, state := pasted, ""
	if parsed, err := url.Parse(pasted); err == nil && parsed.Query().Get("code") != "" {
		code, state = parsed.Query().Get("code"), parsed.Query().Get("state")
	} else if parsed != nil && parsed.Query().Get("error") != "" {
		return "Google denied the request: " + parsed.Query().Get("error") + ". Run " + setupCommand + " start to try again."
	}
	if state != "" && state != started.state {
		return "That URL belongs to an earlier authorization attempt. Run " + setupCommand + " start to try again."
	}
	form := url.Values{"grant_type": {"authorization_code"}, "code": {code}, "redirect_uri": {redirect}, "client_id": {a.clientID},
		"client_secret": {a.clientSecret}, "code_verifier": {started.verifier}}
	reading, cancel := context.WithTimeout(ctx, callLimit)
	defer cancel()
	request, err := http.NewRequestWithContext(reading, http.MethodPost, a.tokenURL, strings.NewReader(form.Encode()))
	if err != nil {
		return "Failed to complete authorization: " + strs.Full(err.Error())
	}
	request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	var granted struct {
		Refresh string `json:"refresh_token"`
	}
	if err := wire.Do(a.client, request, &granted); err != nil {
		if failed, ok := errors.AsType[*wire.Error](err); ok {
			return "Google rejected the authorization code: " + refusal(failed) + ". It may have expired; run " + setupCommand + " start to try again."
		}
		return "Failed to reach Google to complete authorization: " + strs.Full(err.Error())
	}
	if granted.Refresh == "" {
		return "Google did not return a refresh token. Run " + setupCommand + " start to try again."
	}
	data, _ := json.MarshalIndent(kept{Email: email, Refresh: granted.Refresh}, "", "  ")
	if err := os.MkdirAll(a.usersFolder(), 0o700); err == nil {
		err = fsx.Write(a.userPath(email), data, 0o600)
	}
	if err != nil {
		return "Failed to save authorization: " + strs.Full(err.Error())
	}
	a.mu.Lock()
	delete(a.pending, email)
	delete(a.users, email)
	a.mu.Unlock()
	return "File uploads are now authorized as " + email + ". Run " + setupCommand + " revoke to remove access."
}

// revoke deletes stored credentials and revokes the refresh token at Google.
func (a *app) revoke(ctx context.Context, email string) string {
	var saved kept
	data, err := os.ReadFile(a.userPath(email))
	if err != nil || json.Unmarshal(data, &saved) != nil {
		return "File uploads are not currently authorized for " + email + "."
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
	// Treat 400 Bad Request as already revoked on Google's side.
	if failed, ok := errors.AsType[*wire.Error](err); err != nil && !(ok && failed.Status == http.StatusBadRequest) {
		told = false
	}
	os.Remove(a.userPath(email))
	a.mu.Lock()
	delete(a.users, email)
	a.mu.Unlock()
	if !told {
		return "Revoked file upload access for " + email + ". Google could not be notified, so also remove access in your Google account " +
			"under Security -> Third-party access."
	}
	return "Revoked file upload access for " + email + "."
}

// Confidential reports that a direct chat here reaches only the person in it (a DM space with one person), so /login may post a sign-in link and code
// there.
func (a *app) Confidential(chat gateway.Chat) bool { return chat.Kind == gateway.Direct }
