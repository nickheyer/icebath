package gateway

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/gateway"
	"github.com/lotekrelay/icebath/v2/internal/gateway/wire"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// inlineLimit caps the size of images embedded inline as base64 data URLs.
const inlineLimit = 1 << 20

// Channel upload limits: files up to wholeLimit use a single PUT; larger files use Graph upload chunks aligned to Microsoft's 320 KiB requirement.
const (
	wholeLimit = 4 << 20
	pieceSize  = 16 * 320 << 10
)

// offerFor bounds how long a direct-chat file consent card remains valid.
const offerFor = 24 * time.Hour

// offer tracks a pending direct-chat file consent request awaiting user acceptance.
type offer struct {
	path, name string
	chat       gateway.Chat
	at         time.Time
}

// objectID matches a user's Azure AD object GUID for opening proactive 1:1 chats.
var objectID = lazyRegexp(`^[0-9a-fA-F]{8}(-[0-9a-fA-F]{4}){3}-[0-9a-fA-F]{12}$`)

// lazyRegexp returns an accessor that compiles expr on first use and returns the same regexp on every call.
func lazyRegexp(expr string) func() *regexp.Regexp {
	return sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(expr) })
}

// call executes a Microsoft API request with bearer auth, refreshing the token once on 401.
func (b *bot) call(ctx context.Context, token *wire.Token, method, address string, body, out any) error {
	ctx, cancel := context.WithTimeout(ctx, callLimit)
	defer cancel()
	for try := 0; ; try++ {
		bearer, err := token.Get(ctx)
		if err != nil {
			return err
		}
		err = wire.JSON(ctx, b.client, method, address, http.Header{"Authorization": {"Bearer " + bearer}}, body, out)
		if failed, ok := errors.AsType[*wire.Error](err); ok && failed.Status == http.StatusUnauthorized && try == 0 {
			token.Drop()
			continue
		}
		return err
	}
}

// target resolves the service URL and conversation ID (with optional channel thread) for chat, opening a 1:1 chat for unseen user IDs.
func (b *bot) target(ctx context.Context, chat gateway.Chat) (string, string, error) {
	b.mu.Lock()
	known, ok := b.chats[chat.ID]
	b.mu.Unlock()
	service := strs.Filled(known.Service, b.service)
	if !strings.HasSuffix(service, "/") {
		service += "/"
	}
	id := chat.ID
	if !ok && (objectID().MatchString(id) || strings.HasPrefix(id, "29:")) {
		var opened struct {
			ID string `json:"id"`
		}
		request := map[string]any{"bot": map[string]any{"id": "28:" + b.app}, "members": []map[string]any{{"id": id}}, "isGroup": false}
		if b.tenant != "" {
			request["tenantId"] = b.tenant
			request["channelData"] = map[string]any{"tenant": map[string]any{"id": b.tenant}}
		}
		if err := b.call(ctx, b.token, http.MethodPost, service+"v3/conversations", request, &opened); err != nil {
			return "", "", settled(fmt.Errorf("Teams failed to open a chat with %s: %w.", id, err))
		}
		b.mu.Lock()
		b.chats[opened.ID] = conversation{Service: service, Kind: gateway.Direct, Tenant: b.tenant}
		b.chats[id] = conversation{Service: service, Kind: gateway.Direct, Tenant: b.tenant, Opened: opened.ID}
		data, _ := json.MarshalIndent(b.chats, "", "  ")
		b.mu.Unlock()
		if err := fsx.Write(b.chatsPath(), data, 0o600); err != nil {
			b.link.Log().Warn().Err(err).Msg("Failed to save Teams conversation list")
		}
		return service, opened.ID, nil
	}
	// Reuse the existing 1:1 conversation ID when addressing a user by AAD object ID.
	if known.Opened != "" {
		id = known.Opened
	}
	if chat.Thread != "" {
		id += ";messageid=" + chat.Thread
	}
	return service, id, nil
}

// settled marks non-retryable 4xx Bot Framework/Graph errors as permanent gateway refusals.
func settled(err error) error {
	if failed, ok := errors.AsType[*wire.Error](err); ok && (failed.Status == http.StatusForbidden || failed.Status == http.StatusNotFound ||
		failed.Status == http.StatusBadRequest) {
		return gateway.Refuse(err)
	}
	return err
}

// post sends a Bot Framework activity and records its ID for reply detection.
func (b *bot) post(ctx context.Context, chat gateway.Chat, activity map[string]any) (string, error) {
	service, id, err := b.target(ctx, chat)
	if err != nil {
		return "", err
	}
	var posted struct {
		ID string `json:"id"`
	}
	if err := b.call(ctx, b.token, http.MethodPost, service+"v3/conversations/"+url.PathEscape(id)+"/activities", activity, &posted); err != nil {
		// A conversation that refuses the bot (it was removed or the app uninstalled) or no longer exists is lost for good, so scheduled
		// deliveries stop trying it until it is reached again. A missing reply thread loses only that thread.
		if failed, ok := errors.AsType[*wire.Error](err); ok && (failed.Status == http.StatusForbidden ||
			failed.Status == http.StatusNotFound && chat.Thread == "") {
			return "", gateway.RefuseGone(err)
		}
		return "", settled(err)
	}
	b.mu.Lock()
	b.sent[posted.ID] = true
	if b.sends = append(b.sends, posted.ID); len(b.sends) > mostSent {
		delete(b.sent, b.sends[0])
		b.sends = b.sends[1:]
	}
	b.mu.Unlock()
	return posted.ID, nil
}

// styles returns the map from gateway button styles to Adaptive Card action styles.
var styles = sync.OnceValue(func() map[string]string {
	return map[string]string{gateway.ButtonGo: "positive", gateway.ButtonMain: "positive", gateway.ButtonStop: "destructive"}
})

// message builds a Teams message activity with optional Adaptive Card buttons.
func message(out gateway.Outgoing) map[string]any {
	activity := map[string]any{"type": "message", "text": out.Text, "textFormat": "markdown"}
	if out.Reply != "" {
		activity["replyToId"] = out.Reply
	}
	var actions []map[string]any
	looks := styles()
	for _, row := range out.Buttons {
		for _, button := range row {
			if button.URL != "" {
				actions = append(actions, map[string]any{"type": "Action.OpenUrl", "title": button.Label, "url": button.URL})
				continue
			}
			action := map[string]any{"type": "Action.Submit", "title": button.Label, "data": map[string]any{"icebath": button.Data}}
			if style := looks[button.Style]; style != "" {
				action["style"] = style
			}
			actions = append(actions, action)
		}
	}
	if len(actions) > 0 {
		activity["attachments"] = []map[string]any{{"contentType": "application/vnd.microsoft.card.adaptive", "content": map[string]any{
			"type": "AdaptiveCard", "$schema": "http://adaptivecards.io/schemas/adaptive-card.json", "version": "1.4", "actions": actions}}}
	}
	if out.Silent {
		activity["channelData"] = map[string]any{"notification": map[string]any{"alert": false}}
	}
	return activity
}

// Send posts text/buttons and any attached files to a Teams chat or channel.
func (b *bot) Send(ctx context.Context, chat gateway.Chat, out gateway.Outgoing) (gateway.Sent, error) {
	var sent gateway.Sent
	if out.Text != "" || len(out.Buttons) > 0 {
		id, err := b.post(ctx, chat, message(out))
		if err != nil {
			return sent, err
		}
		sent.IDs = append(sent.IDs, id)
	}
	for _, file := range out.Files {
		id, err := b.file(ctx, chat, file)
		if err != nil {
			return sent, err
		}
		sent.IDs = append(sent.IDs, id)
	}
	return sent, nil
}

// file sends an attachment inline (for small images), as a link/attachment (for remote URLs), via file consent (1:1), or via Graph upload (channel).
func (b *bot) file(ctx context.Context, chat gateway.Chat, file gateway.File) (string, error) {
	name := strs.Filled(file.Name, filepath.Base(file.Path), "file")
	kind := strs.Filled(file.MIME, mime.TypeByExtension(strings.ToLower(filepath.Ext(name))), "application/octet-stream")
	picture := file.Kind == gateway.Image || file.Kind == gateway.Animation || file.Kind == gateway.Sticker
	if file.Path == "" {
		if picture {
			return b.post(ctx, chat, map[string]any{"type": "message", "attachments": []map[string]any{{"contentType": kind,
				"contentUrl": file.URL, "name": name}}})
		}
		return b.post(ctx, chat, map[string]any{"type": "message", "textFormat": "markdown", "text": "[" + name + "](" + file.URL + ")"})
	}
	info, err := os.Stat(file.Path)
	if err != nil {
		return "", err
	}
	if picture && info.Size() <= inlineLimit {
		data, err := os.ReadFile(file.Path)
		if err != nil {
			return "", err
		}
		return b.post(ctx, chat, map[string]any{"type": "message", "attachments": []map[string]any{{"contentType": kind,
			"contentUrl": "data:" + kind + ";base64," + base64.StdEncoding.EncodeToString(data), "name": name}}})
	}
	b.mu.Lock()
	known := b.chats[chat.ID]
	b.mu.Unlock()
	switch strs.Filled(known.Kind, chat.Kind, gateway.Direct) {
	case gateway.Direct:
		return b.offer(ctx, chat, file.Path, name, info.Size())
	case gateway.Channel:
		return b.share(ctx, chat, known, file.Path, name, info.Size())
	}
	return "", gateway.Refuse(errors.New("Teams supports file uploads in direct chats and channels, not in group chats."))
}

// outbox returns the directory staging pending file consent copies.
func (b *bot) outbox() string {
	return filepath.Join(b.link.Folder(), "outbox")
}

// sweep deletes expired file consent copies from the outbox directory.
func (b *bot) sweep() {
	entries, _ := os.ReadDir(b.outbox())
	for _, entry := range entries {
		if info, err := entry.Info(); err == nil && time.Since(info.ModTime()) > offerFor {
			os.Remove(filepath.Join(b.outbox(), entry.Name()))
		}
	}
}

// offer stages a copy of the file and sends a Teams file consent card in a direct chat.
func (b *bot) offer(ctx context.Context, chat gateway.Chat, path, name string, size int64) (string, error) {
	if err := os.MkdirAll(b.outbox(), 0o700); err != nil {
		return "", err
	}
	word := strs.Token(18)
	kept := filepath.Join(b.outbox(), word)
	source, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer source.Close()
	copyTo, err := os.OpenFile(kept, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return "", err
	}
	_, err = io.Copy(copyTo, source)
	if closing := copyTo.Close(); err == nil {
		err = closing
	}
	if err != nil {
		os.Remove(kept)
		return "", err
	}
	b.mu.Lock()
	b.offers[word] = offer{path: kept, name: name, chat: chat, at: time.Now()}
	b.mu.Unlock()
	time.AfterFunc(offerFor, func() { b.withdraw(word) })
	id, err := b.post(ctx, chat, map[string]any{"type": "message", "attachments": []map[string]any{{
		"contentType": "application/vnd.microsoft.teams.card.file.consent", "name": name, "content": map[string]any{
			"description": "File from agent", "sizeInBytes": size, "acceptContext": map[string]any{"id": word},
			"declineContext": map[string]any{"id": word}}}}})
	if err != nil {
		b.withdraw(word)
	}
	return id, err
}

// withdraw removes a pending file offer and its staged copy.
func (b *bot) withdraw(word string) (offer, bool) {
	b.mu.Lock()
	offered, ok := b.offers[word]
	delete(b.offers, word)
	b.mu.Unlock()
	if ok {
		os.Remove(offered.path)
	}
	return offered, ok
}

// consent decodes the user's response to a Teams file consent card.
type consent struct {
	Action  string `json:"action"`
	Context struct {
		ID string `json:"id"`
	} `json:"context"`
	Upload struct {
		ContentURL string `json:"contentUrl"`
		Name       string `json:"name"`
		UploadURL  string `json:"uploadUrl"`
		UniqueID   string `json:"uniqueId"`
		FileType   string `json:"fileType"`
	} `json:"uploadInfo"`
}

// consented handles a user accepting or declining a file consent card, uploading the file on acceptance.
func (b *bot) consented(a activity) {
	var answer consent
	json.Unmarshal(a.Value, &answer)
	chat := place(a)
	ctx, cancel := context.WithTimeout(b.link.Context(), 10*time.Minute)
	defer cancel()
	b.mu.Lock()
	offered, ok := b.offers[answer.Context.ID]
	b.mu.Unlock()
	if a.ReplyTo != "" {
		b.Delete(ctx, chat, a.ReplyTo)
	}
	if !ok {
		b.post(ctx, chat, map[string]any{"type": "message", "text": "That file offer has expired. Request it again."})
		return
	}
	defer b.withdraw(answer.Context.ID)
	if answer.Action != "accept" {
		return
	}
	if _, err := b.put(ctx, answer.Upload.UploadURL, offered.path); err != nil {
		b.link.Log().Warn().Str("file", offered.name).Err(err).Msg("Failed to upload consented file to Teams")
		b.post(ctx, chat, map[string]any{"type": "message", "text": "Failed to upload " + offered.name + ": " + strs.Full(err.Error())})
		return
	}
	b.post(ctx, chat, map[string]any{"type": "message", "attachments": []map[string]any{{
		"contentType": "application/vnd.microsoft.teams.card.file.info", "contentUrl": answer.Upload.ContentURL,
		"name": strs.Filled(answer.Upload.Name, offered.name), "content": map[string]any{"uniqueId": answer.Upload.UniqueID,
			"fileType": answer.Upload.FileType}}}})
}

// put uploads a file in pieceSize chunks using Content-Range headers to a pre-authenticated upload URL.
func (b *bot) put(ctx context.Context, address, path string) ([]byte, error) {
	source, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer source.Close()
	info, err := source.Stat()
	if err != nil {
		return nil, err
	}
	total := info.Size()
	if total == 0 {
		return nil, gateway.Refuse(errors.New("Cannot upload an empty file to Teams."))
	}
	var last []byte
	piece := make([]byte, pieceSize)
	for start := int64(0); start < total; {
		count, err := io.ReadFull(source, piece)
		if err != nil && !errors.Is(err, io.ErrUnexpectedEOF) {
			return nil, err
		}
		request, err := http.NewRequestWithContext(ctx, http.MethodPut, address, bytes.NewReader(piece[:count]))
		if err != nil {
			return nil, err
		}
		request.ContentLength = int64(count)
		request.Header.Set("Content-Type", "application/octet-stream")
		request.Header.Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, start+int64(count)-1, total))
		last = nil
		if err := wire.Do(b.client, request, &last); err != nil {
			return nil, err
		}
		start += int64(count)
	}
	return last, nil
}

// driveItem represents a file uploaded to a channel's SharePoint files folder via Microsoft Graph.
type driveItem struct {
	ID     string `json:"id"`
	Name   string `json:"name"`
	WebURL string `json:"webUrl"`
	ETag   string `json:"eTag"`
}

// itemID extracts the SharePoint file GUID from an ETag string.
var itemID = lazyRegexp(`[0-9a-fA-F]{8}(?:-[0-9a-fA-F]{4}){3}-[0-9a-fA-F]{12}`)

// share uploads a file to the channel's SharePoint folder via Graph and posts a file info card in the channel.
func (b *bot) share(ctx context.Context, chat gateway.Chat, known conversation, path, name string, size int64) (string, error) {
	if known.Team == "" {
		return "", gateway.Refuse(errors.New("Unknown team for this channel. Send a message in the channel first, then try again."))
	}
	service := known.Service
	if !strings.HasSuffix(service, "/") {
		service += "/"
	}
	var team struct {
		Group string `json:"aadGroupId"`
	}
	if err := b.call(ctx, b.token, http.MethodGet, service+"v3/teams/"+url.PathEscape(known.Team), nil, &team); err != nil {
		return "", settled(fmt.Errorf("Failed to look up channel team: %w.", err))
	}
	if team.Group == "" {
		return "", gateway.Refuse(errors.New("Teams did not return the channel's team group ID, so its files folder cannot be located."))
	}
	var folder struct {
		ID     string `json:"id"`
		Parent struct {
			Drive string `json:"driveId"`
		} `json:"parentReference"`
	}
	channel := b.graphBase + "/teams/" + url.PathEscape(team.Group) + "/channels/" + url.PathEscape(chat.ID) + "/filesFolder"
	if err := b.call(ctx, b.graph, http.MethodGet, channel, nil, &folder); err != nil {
		if failed, ok := errors.AsType[*wire.Error](err); ok && (failed.Status == http.StatusForbidden || failed.Status == http.StatusUnauthorized) {
			return "", gateway.Refuse(errors.New("Permission denied uploading files to the channel. Grant the app registration the " +
				"Microsoft Graph Files.ReadWrite.All application permission with admin consent."))
		}
		return "", settled(fmt.Errorf("Failed to find the channel files folder: %w.", err))
	}
	item := b.graphBase + "/drives/" + url.PathEscape(folder.Parent.Drive) + "/items/" + url.PathEscape(folder.ID) + ":/" + url.PathEscape(name)
	var kept driveItem
	if size <= wholeLimit {
		data, err := os.ReadFile(path)
		if err != nil {
			return "", err
		}
		bearer, err := b.graph.Get(ctx)
		if err != nil {
			return "", err
		}
		request, err := http.NewRequestWithContext(ctx, http.MethodPut, item+":/content?@microsoft.graph.conflictBehavior=rename", bytes.NewReader(data))
		if err != nil {
			return "", err
		}
		request.Header.Set("Authorization", "Bearer "+bearer)
		request.Header.Set("Content-Type", "application/octet-stream")
		if err := wire.Do(b.client, request, &kept); err != nil {
			return "", settled(fmt.Errorf("Failed to upload file to channel folder: %w.", err))
		}
	} else {
		var session struct {
			URL string `json:"uploadUrl"`
		}
		asked := map[string]any{"item": map[string]any{"@microsoft.graph.conflictBehavior": "rename"}}
		if err := b.call(ctx, b.graph, http.MethodPost, item+":/createUploadSession", asked, &session); err != nil {
			return "", settled(fmt.Errorf("Failed to create channel file upload session: %w.", err))
		}
		last, err := b.put(ctx, session.URL, path)
		if err != nil {
			return "", fmt.Errorf("Failed to upload file to channel folder: %w.", err)
		}
		json.Unmarshal(last, &kept)
	}
	if kept.WebURL == "" {
		return "", errors.New("Channel file upload succeeded without returning a webUrl.")
	}
	return b.post(ctx, chat, map[string]any{"type": "message", "attachments": []map[string]any{{
		"contentType": "application/vnd.microsoft.teams.card.file.info", "contentUrl": kept.WebURL, "name": strs.Filled(kept.Name, name),
		"content": map[string]any{"uniqueId": itemID().FindString(kept.ETag), "fileType": strings.TrimPrefix(strings.ToLower(filepath.Ext(name)), ".")}}}})
}

// Edit updates an existing bot activity in place.
func (b *bot) Edit(ctx context.Context, chat gateway.Chat, target string, out gateway.Outgoing) error {
	service, id, err := b.target(ctx, chat)
	if err != nil {
		return err
	}
	activity := message(out)
	activity["id"] = target
	delete(activity, "replyToId")
	return settled(b.call(ctx, b.token, http.MethodPut,
		service+"v3/conversations/"+url.PathEscape(id)+"/activities/"+url.PathEscape(target), activity, nil))
}

// Delete removes an existing bot activity.
func (b *bot) Delete(ctx context.Context, chat gateway.Chat, target string) error {
	service, id, err := b.target(ctx, chat)
	if err != nil {
		return err
	}
	return settled(b.call(ctx, b.token, http.MethodDelete,
		service+"v3/conversations/"+url.PathEscape(id)+"/activities/"+url.PathEscape(target), nil, nil))
}

// Typing sends a typing indicator activity to the chat.
func (b *bot) Typing(ctx context.Context, chat gateway.Chat) error {
	service, id, err := b.target(ctx, chat)
	if err != nil {
		return err
	}
	return b.call(ctx, b.token, http.MethodPost, service+"v3/conversations/"+url.PathEscape(id)+"/activities", map[string]any{"type": "typing"}, nil)
}

// Confidential reports that a direct chat here reaches only the person in it (a personal chat with one person), so /login may post a sign-in link and code
// there.
func (b *bot) Confidential(chat gateway.Chat) bool { return chat.Kind == gateway.Direct }
