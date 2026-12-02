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
	"time"

	"github.com/nickheyer/icebath/v2/internal/gateway"
	"github.com/nickheyer/icebath/v2/internal/gateway/wire"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Largest picture Teams shows when it is sent inside the message itself
const inlineLimit = 1 << 20

// Largest file put into a channel's folder in one request, and the size of the pieces a larger one goes in, a multiple of the 320 KiB
// Microsoft asks for
const (
	wholeLimit = 4 << 20
	pieceSize  = 16 * 320 << 10
)

// How long a file offered to a person waits for their yes
const offerFor = 24 * time.Hour

// A file offered to a person in a chat with them alone, which Teams asks them to allow before the bot may put it into their files
type offer struct {
	path, name string
	chat       gateway.Chat
	at         time.Time
}

// An id an organisation gives a person, which a chat with them is opened by
var objectID = regexp.MustCompile(`^[0-9a-fA-F]{8}(-[0-9a-fA-F]{4}){3}-[0-9a-fA-F]{12}$`)

// Calls a service of Microsoft's with a token of the bot, once more with a new token when the service no longer takes the one kept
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

// Where a chat is written to: the address of its service and its id there, with the message a thread of a channel hangs under. A person
// the bot never heard from, named by the id of their organisation's, gets a chat opened with them
func (b *bot) target(ctx context.Context, chat gateway.Chat) (string, string, error) {
	b.mu.Lock()
	known, ok := b.chats[chat.ID]
	b.mu.Unlock()
	service := strs.Filled(known.Service, b.service)
	if !strings.HasSuffix(service, "/") {
		service += "/"
	}
	id := chat.ID
	if !ok && (objectID.MatchString(id) || strings.HasPrefix(id, "29:")) {
		var opened struct {
			ID string `json:"id"`
		}
		request := map[string]any{"bot": map[string]any{"id": "28:" + b.app}, "members": []map[string]any{{"id": id}}, "isGroup": false}
		if b.tenant != "" {
			request["tenantId"] = b.tenant
			request["channelData"] = map[string]any{"tenant": map[string]any{"id": b.tenant}}
		}
		if err := b.call(ctx, b.token, http.MethodPost, service+"v3/conversations", request, &opened); err != nil {
			return "", "", settled(fmt.Errorf("Teams would not open a chat with %s: %w.", id, err))
		}
		b.mu.Lock()
		b.chats[opened.ID] = conversation{Service: service, Kind: gateway.Direct, Tenant: b.tenant}
		b.chats[id] = conversation{Service: service, Kind: gateway.Direct, Tenant: b.tenant, Opened: opened.ID}
		data, _ := json.MarshalIndent(b.chats, "", "  ")
		b.mu.Unlock()
		if err := fsx.Write(b.chatsPath(), data, 0o600); err != nil {
			b.link.Log().Warn().Err(err).Msg("The chats of Teams could not be kept")
		}
		return service, opened.ID, nil
	}
	// A person a chat was opened with before is written to in that chat
	if known.Opened != "" {
		id = known.Opened
	}
	if chat.Thread != "" {
		id += ";messageid=" + chat.Thread
	}
	return service, id, nil
}

// Wraps a refusal no later try mends, a chat the bot is not in or may not write in, so the host gives the message up
func settled(err error) error {
	if failed, ok := errors.AsType[*wire.Error](err); ok && (failed.Status == http.StatusForbidden || failed.Status == http.StatusNotFound ||
		failed.Status == http.StatusBadRequest) {
		return gateway.Refuse(err)
	}
	return err
}

// Posts one activity into the chat and remembers it as the bot's own
func (b *bot) post(ctx context.Context, chat gateway.Chat, activity map[string]any) (string, error) {
	service, id, err := b.target(ctx, chat)
	if err != nil {
		return "", err
	}
	var posted struct {
		ID string `json:"id"`
	}
	if err := b.call(ctx, b.token, http.MethodPost, service+"v3/conversations/"+url.PathEscape(id)+"/activities", activity, &posted); err != nil {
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

// The style of an action of a card each look of a choice is drawn in: Teams draws a positive action in its own colour and a
// destructive one in red
var styles = map[string]string{gateway.ButtonGo: "positive", gateway.ButtonMain: "positive", gateway.ButtonStop: "destructive"}

// A message of text as Teams takes it, with the choices under it as a card, each drawn as its look asks
func message(out gateway.Outgoing) map[string]any {
	activity := map[string]any{"type": "message", "text": out.Text, "textFormat": "markdown"}
	if out.Reply != "" {
		activity["replyToId"] = out.Reply
	}
	var actions []map[string]any
	for _, row := range out.Buttons {
		for _, button := range row {
			if button.URL != "" {
				actions = append(actions, map[string]any{"type": "Action.OpenUrl", "title": button.Label, "url": button.URL})
				continue
			}
			action := map[string]any{"type": "Action.Submit", "title": button.Label, "data": map[string]any{"icebath": button.Data}}
			if style := styles[button.Style]; style != "" {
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

// Posts the message: its text with its choices, then each file the way the chat takes files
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

// Sends one file: a picture inside the message itself, a file with an address of its own as that address, and any other file offered
// to the person in a chat with them alone or put into the files of a channel. Teams gives a bot no place for a file in a group chat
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
	return "", gateway.Refuse(errors.New("Teams gives a bot a place for files in a chat with one person and in a channel, and none in " +
		"a group chat."))
}

// Folder the files offered to people wait in
func (b *bot) outbox() string {
	return filepath.Join(b.link.Folder(), "outbox")
}

// Removes the files nobody said yes to in time
func (b *bot) sweep() {
	entries, _ := os.ReadDir(b.outbox())
	for _, entry := range entries {
		if info, err := entry.Info(); err == nil && time.Since(info.ModTime()) > offerFor {
			os.Remove(filepath.Join(b.outbox(), entry.Name()))
		}
	}
}

// Offers a file to the person: Teams asks them whether the bot may put it into their files, and the file is sent once they say yes. A
// copy waits for that, as the file itself may be gone by then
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
			"description": "A file from the agent", "sizeInBytes": size, "acceptContext": map[string]any{"id": word},
			"declineContext": map[string]any{"id": word}}}}})
	if err != nil {
		b.withdraw(word)
	}
	return id, err
}

// Forgets an offer and removes the copy that waited for it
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

// What a person answered an offered file with, and where Teams takes the file when they said yes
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

// Takes a person's yes or no to an offered file: on a yes the file is put where Teams says and shown in the chat, and either way the
// question is taken out of the chat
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
		b.post(ctx, chat, map[string]any{"type": "message", "text": "That file is no longer offered. Ask for it again."})
		return
	}
	defer b.withdraw(answer.Context.ID)
	if answer.Action != "accept" {
		return
	}
	if _, err := b.put(ctx, answer.Upload.UploadURL, offered.path); err != nil {
		b.link.Log().Warn().Str("file", offered.name).Err(err).Msg("A file a person allowed could not be put into their files")
		b.post(ctx, chat, map[string]any{"type": "message", "text": offered.name + " could not be sent here: " + strs.Full(err.Error())})
		return
	}
	b.post(ctx, chat, map[string]any{"type": "message", "attachments": []map[string]any{{
		"contentType": "application/vnd.microsoft.teams.card.file.info", "contentUrl": answer.Upload.ContentURL,
		"name": strs.Filled(answer.Upload.Name, offered.name), "content": map[string]any{"uniqueId": answer.Upload.UniqueID,
			"fileType": answer.Upload.FileType}}}})
}

// Puts the bytes of a file at an address that takes them in pieces, each saying which bytes of the whole it is, and gives what the
// address answered the last piece with. No token goes along, as such an address carries its own leave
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
		return nil, gateway.Refuse(errors.New("The file is empty of bytes, which Teams takes no file of."))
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

// A file as the files of a channel keep it
type driveItem struct {
	ID     string `json:"id"`
	Name   string `json:"name"`
	WebURL string `json:"webUrl"`
	ETag   string `json:"eTag"`
}

// The id Teams knows a kept file by, which is the first part of the mark its version carries
var itemID = regexp.MustCompile(`[0-9a-fA-F]{8}(?:-[0-9a-fA-F]{4}){3}-[0-9a-fA-F]{12}`)

// Puts a file into the folder of the channel's files and shows it in the channel
func (b *bot) share(ctx context.Context, chat gateway.Chat, known conversation, path, name string, size int64) (string, error) {
	if known.Team == "" {
		return "", gateway.Refuse(errors.New("Teams has not said which team the channel belongs to. Write to the bot there once, then ask again."))
	}
	service := known.Service
	if !strings.HasSuffix(service, "/") {
		service += "/"
	}
	var team struct {
		Group string `json:"aadGroupId"`
	}
	if err := b.call(ctx, b.token, http.MethodGet, service+"v3/teams/"+url.PathEscape(known.Team), nil, &team); err != nil {
		return "", settled(fmt.Errorf("Teams would not tell which team the channel belongs to: %w.", err))
	}
	if team.Group == "" {
		return "", gateway.Refuse(errors.New("Teams did not tell which team the channel belongs to, so its files can't be found."))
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
			return "", gateway.Refuse(errors.New("The bot may not put files into the channel. Grant its app registration the application " +
				"permission Files.ReadWrite.All of Microsoft Graph, and have an administrator consent to it."))
		}
		return "", settled(fmt.Errorf("The folder of the channel's files can't be found: %w.", err))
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
			return "", settled(fmt.Errorf("The file can't be put into the channel's files: %w.", err))
		}
	} else {
		var session struct {
			URL string `json:"uploadUrl"`
		}
		asked := map[string]any{"item": map[string]any{"@microsoft.graph.conflictBehavior": "rename"}}
		if err := b.call(ctx, b.graph, http.MethodPost, item+":/createUploadSession", asked, &session); err != nil {
			return "", settled(fmt.Errorf("The channel's files would not take a file of that size: %w.", err))
		}
		last, err := b.put(ctx, session.URL, path)
		if err != nil {
			return "", fmt.Errorf("The file can't be put into the channel's files: %w.", err)
		}
		json.Unmarshal(last, &kept)
	}
	if kept.WebURL == "" {
		return "", errors.New("The channel's files took the file and did not say where it is kept.")
	}
	return b.post(ctx, chat, map[string]any{"type": "message", "attachments": []map[string]any{{
		"contentType": "application/vnd.microsoft.teams.card.file.info", "contentUrl": kept.WebURL, "name": strs.Filled(kept.Name, name),
		"content": map[string]any{"uniqueId": itemID.FindString(kept.ETag), "fileType": strings.TrimPrefix(strings.ToLower(filepath.Ext(name)), ".")}}}})
}

// Changes a message the bot posted to the text and choices given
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

// Takes back a message the bot posted
func (b *bot) Delete(ctx context.Context, chat gateway.Chat, target string) error {
	service, id, err := b.target(ctx, chat)
	if err != nil {
		return err
	}
	return settled(b.call(ctx, b.token, http.MethodDelete,
		service+"v3/conversations/"+url.PathEscape(id)+"/activities/"+url.PathEscape(target), nil, nil))
}

// Shows that the bot is writing
func (b *bot) Typing(ctx context.Context, chat gateway.Chat) error {
	service, id, err := b.target(ctx, chat)
	if err != nil {
		return err
	}
	return b.call(ctx, b.token, http.MethodPost, service+"v3/conversations/"+url.PathEscape(id)+"/activities", map[string]any{"type": "typing"}, nil)
}
