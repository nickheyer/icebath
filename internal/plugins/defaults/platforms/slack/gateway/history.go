package gateway

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"

	"github.com/slack-go/slack"

	"github.com/nickheyer/icebath/v2/internal/gateway"
)

// Most pages of a thread read to find the messages before one, each as many as Slack hands out at once
const threadPages = 10

// Whether an address is one of Slack's own, the one kind the app's token is sent to
func slackHost(address *url.URL) bool {
	host := strings.ToLower(address.Hostname())
	for _, own := range []string{"slack.com", "slack-edge.com", "slack-files.com", "slack-redir.net", "slackb.com"} {
		if host == own || strings.HasSuffix(host, "."+own) {
			return true
		}
	}
	return false
}

// The workspace a file of Slack is of, as its address names it, empty where it names none
func fileTeam(address *url.URL) string {
	for _, part := range strings.Split(address.Path, "/") {
		if team, _, ok := strings.Cut(part, "-"); ok && len(team) > 1 && (team[0] == 'T' || team[0] == 'E') && strings.ToUpper(team) == team {
			return team
		}
	}
	return ""
}

// Why Slack handed a file out to no token: it turned the token away, which a token of another workspace of the app may yet read the file
// with, or the file is gone
var (
	errUnread  = errors.New("Slack would not hand the file out to the app. Give the app the files read scope and install it again.")
	errSignIn  = errors.New("Slack answered with its sign-in page in place of the file. Give the app the files read scope and install it again.")
	errMissing = errors.New("Slack has the file no more.")
)

// Reads the bytes of a file a person sent, which Slack hands out to a token of the app alone: the token of the workspace the file is of,
// then those of the app's other workspaces where that one is turned away. A token goes to Slack's own addresses alone, those a download
// is sent on to among them, and a few times at most
func (a *app) Fetch(ctx context.Context, file gateway.File) (io.ReadCloser, error) {
	address, err := url.Parse(file.ID)
	if err != nil || address.Scheme != "https" {
		return nil, gateway.Refuse(fmt.Errorf("%q is no address of a file of Slack.", file.ID))
	}
	first := a.in(fileTeam(address))
	tried := []workspace{first}
	for _, w := range a.workspaces() {
		if w.team != first.team {
			tried = append(tried, w)
		}
	}
	for i, w := range tried {
		body, err := a.fetch(ctx, address, w.token)
		if (errors.Is(err, errUnread) || errors.Is(err, errSignIn)) && i+1 < len(tried) {
			continue
		}
		if errors.Is(err, errUnread) || errors.Is(err, errSignIn) || errors.Is(err, errMissing) {
			return nil, gateway.Refuse(err)
		}
		return body, err
	}
	return nil, gateway.Refuse(errUnread)
}

// Reads the bytes at the address with the token
func (a *app) fetch(ctx context.Context, address *url.URL, token string) (io.ReadCloser, error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, address.String(), nil)
	if err != nil {
		return nil, err
	}
	if slackHost(address) {
		request.Header.Set("Authorization", "Bearer "+token)
	}
	client := *a.link.Client(0)
	client.CheckRedirect = func(next *http.Request, via []*http.Request) error {
		if len(via) > 3 {
			return errors.New("Slack sent the download on too many times.")
		}
		if slackHost(next.URL) {
			next.Header.Set("Authorization", "Bearer "+token)
		} else {
			next.Header.Del("Authorization")
		}
		return nil
	}
	response, err := client.Do(request)
	if err != nil {
		return nil, err
	}
	switch {
	case response.StatusCode == http.StatusUnauthorized || response.StatusCode == http.StatusForbidden:
		response.Body.Close()
		return nil, errUnread
	case response.StatusCode == http.StatusNotFound:
		response.Body.Close()
		return nil, errMissing
	case response.StatusCode/100 != 2:
		response.Body.Close()
		return nil, &gateway.StatusError{Address: address.Host + address.Path, Code: response.StatusCode, Status: response.Status}
	// Slack answers a token that may not read files with its sign-in page rather than a refusal
	case strings.HasPrefix(response.Header.Get("Content-Type"), "text/html"):
		response.Body.Close()
		return nil, errSignIn
	}
	return response.Body, nil
}

// What Slack knows of a chat: a channel by its id, and a person by theirs, whose direct chat with the app is opened. Each workspace the
// app is installed in is asked in turn, the one the chat was heard of in first
func (a *app) Describe(ctx context.Context, id string) (gateway.Chat, error) {
	var last error
	for _, w := range a.reaching(id) {
		if strings.HasPrefix(id, "U") || strings.HasPrefix(id, "W") {
			opened, _, _, err := w.api.OpenConversationContext(ctx, &slack.OpenConversationParameters{Users: []string{id}, ReturnIM: true})
			if err != nil {
				last = err
				continue
			}
			a.learn(opened.ID, w.team)
			return gateway.Chat{ID: opened.ID, Kind: gateway.Direct, Title: a.person(w, id).Name, Scope: w.team}, nil
		}
		if place, ok := a.placed(w, id, ""); ok {
			return place, nil
		}
	}
	if last != nil {
		return gateway.Chat{}, settled(last)
	}
	return a.place(a.at(gateway.Chat{ID: id}), id, ""), nil
}

// The workspaces to ask of a chat, the one it was heard of in first
func (a *app) reaching(id string) []workspace {
	first := a.at(gateway.Chat{ID: id})
	out := []workspace{first}
	for _, w := range a.workspaces() {
		if w.team != first.team {
			out = append(out, w)
		}
	}
	return out
}

// The chats the app is in, in every workspace it is installed in: its channels, and its direct chats and chats of several people. What
// could be read is told even when Slack would not tell the rest
func (a *app) Chats(ctx context.Context) ([]gateway.Chat, error) {
	var out []gateway.Chat
	var failed []error
	for _, w := range a.workspaces() {
		cursor := ""
		for {
			channels, next, err := w.api.GetConversationsForUserContext(ctx, &slack.GetConversationsForUserParameters{UserID: w.user,
				Cursor: cursor, ExcludeArchived: true, Limit: 200, Types: []string{"public_channel", "private_channel", "mpim", "im"}})
			if err != nil {
				failed = append(failed, err)
				break
			}
			for _, channel := range channels {
				chat := gateway.Chat{ID: channel.ID, Kind: gateway.Channel, Title: "#" + channel.Name, Scope: w.team}
				switch {
				case channel.IsIM:
					chat.Kind, chat.Title = gateway.Direct, a.person(w, channel.User).Name
				case channel.IsMpIM:
					chat.Kind, chat.Title = gateway.Group, channel.Purpose.Value
				}
				a.learn(channel.ID, w.team)
				out = append(out, chat)
			}
			if cursor = next; cursor == "" {
				break
			}
		}
	}
	if len(failed) > 0 {
		if len(out) == 0 {
			return nil, settled(errors.Join(failed...))
		}
		a.link.Log().Warn().Err(errors.Join(failed...)).Msg("Slack told only some of the chats of the app")
	}
	return out, nil
}

// The messages written in the chat before, or in its thread, oldest first, as the agent is shown them: Slack's marks written as what
// they stand for, what their blocks, previews and files hold, and the marks people set on them; what Slack writes into a chat itself
// left out. The message a thread hangs under is always among those of the thread, as it says what the thread is about
func (a *app) History(ctx context.Context, place gateway.Chat, limit int, before string) ([]gateway.Message, error) {
	w := a.at(place)
	var found []slack.Message
	limit = min(max(limit, 1), 200)
	if place.Thread != "" {
		// The replies of a thread come oldest first, so they are read to the message given and the last of them kept
		cursor := ""
		for page := 0; page < threadPages; page++ {
			replies, more, next, err := w.api.GetConversationRepliesContext(ctx, &slack.GetConversationRepliesParameters{ChannelID: place.ID,
				Timestamp: place.Thread, Latest: before, Limit: 200, Cursor: cursor})
			if err != nil {
				return nil, settled(err)
			}
			found = append(found, replies...)
			if cursor = next; !more || cursor == "" {
				break
			}
		}
		if before != "" {
			found = slices.DeleteFunc(found, func(m slack.Message) bool { return m.Timestamp >= before })
		}
		if len(found) > limit {
			if root := found[0]; root.Timestamp == place.Thread && limit > 1 {
				found = append([]slack.Message{root}, found[len(found)-limit+1:]...)
			} else {
				found = found[len(found)-limit:]
			}
		}
	} else {
		history, err := w.api.GetConversationHistoryContext(ctx, &slack.GetConversationHistoryParameters{ChannelID: place.ID, Latest: before,
			Limit: limit})
		if err != nil {
			return nil, settled(err)
		}
		// The history of a channel comes newest first
		for i := len(history.Messages) - 1; i >= 0; i-- {
			found = append(found, history.Messages[i])
		}
	}
	out := make([]gateway.Message, 0, len(found))
	for _, message := range found {
		m := told(message)
		switch m.SubType {
		case "", "file_share", "thread_broadcast", "bot_message", "me_message", "document_mention":
		default:
			continue
		}
		// The app's own messages are told as the app's, by the id it is known by wherever it is installed
		from := a.Identity()
		if !a.ours(m.User, m.BotID) {
			from = a.writer(w, m)
		}
		earlier := gateway.Message{ID: m.TS, Chat: place, From: from, Time: stamp(m.TS), Text: a.written(w, recounted(m, w.user), nil)}
		for _, f := range m.Files {
			if file, ok := fileOf(f); ok {
				earlier.Files = append(earlier.Files, file)
			}
		}
		out = append(out, earlier)
	}
	return out, nil
}
