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
	"github.com/nickheyer/icebath/v2/pkg/httpx"
)

// threadPages caps the pages read from a thread to find the messages before one message. Each page asks Slack for 200 replies, its
// limit for one page
const threadPages = 10

// slackOrigin reports whether an address is an https address at port 443 on one of Slack's own hosts. Only such an address gets the
// app's token
func slackOrigin(address *url.URL) bool {
	origin := httpx.BaseOrigin(address.String())
	if origin.Scheme != "https" || origin.Port != 443 {
		return false
	}
	for _, own := range []string{"slack.com", "slack-edge.com", "slack-files.com", "slack-redir.net", "slackb.com"} {
		if origin.Host == own || strings.HasSuffix(origin.Host, "."+own) {
			return true
		}
	}
	return false
}

// fileTeam returns the workspace id in a Slack file address, or an empty string when the path lacks a workspace id
func fileTeam(address *url.URL) string {
	for _, part := range strings.Split(address.Path, "/") {
		if team, _, ok := strings.Cut(part, "-"); ok && len(team) > 1 && (team[0] == 'T' || team[0] == 'E') && strings.ToUpper(team) == team {
			return team
		}
	}
	return ""
}

// Reasons a download with one token fails: Slack refused the token, and a token from another app workspace may still read the file, or
// the file is gone
var (
	errUnread  = errors.New("Slack refused the app's file download. Give the app the files read scope and install it again.")
	errSignIn  = errors.New("Slack answered with its sign-in page in place of the file. Give the app the files read scope and install it again.")
	errMissing = errors.New("Slack has the file no more.")
)

// Fetch reads the bytes of a file a user sent. Slack gives a file only to an app token: first the token for the workspace in the file
// address, then the tokens for the app's other workspaces when Slack refuses one. A token goes only to https addresses on Slack's own
// hosts at port 443, through three redirects at most, and never again once a redirect leaves them. An https address outside Slack's
// hosts never gets a token, so the gateway reads it the way it reads any file address, and refuses an address that leads into a
// private network
func (a *app) Fetch(ctx context.Context, file gateway.File) (io.ReadCloser, error) {
	address, err := url.Parse(file.ID)
	if err != nil || address.Scheme != "https" {
		return nil, gateway.Refuse(fmt.Errorf("%q is not a Slack file address.", file.ID))
	}
	if !slackOrigin(address) {
		body, _, err := a.link.Open(ctx, gateway.File{URL: file.ID})
		return body, err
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

// fetch reads the bytes at the address with the token
func (a *app) fetch(ctx context.Context, address *url.URL, token string) (io.ReadCloser, error) {
	request, err := download(ctx, address, token)
	if err != nil {
		return nil, err
	}
	response, err := a.downloader(token).Do(request)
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

// download returns the request for the file at the address, with the token when the address is a Slack origin
func download(ctx context.Context, address *url.URL, token string) (*http.Request, error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, address.String(), nil)
	if err != nil {
		return nil, err
	}
	if slackOrigin(address) {
		request.Header.Set("Authorization", "Bearer "+token)
	}
	return request, nil
}

// downloader returns the client for a file download with the token: the app client on the profile proxy and authorities, with no time
// limit, and the redirect check for the token
func (a *app) downloader(token string) *http.Client {
	client := a.link.Client(0)
	client.CheckRedirect = redirect(token)
	return client
}

// redirect returns the check that a download with the token runs on each redirect. Two parts are specific to Slack. A download follows
// three redirects at most, fewer than httpx.Redirect allows. A Slack file moves between Slack's hosts (files.slack.com to
// files-origin.slack.com, for example), so the token goes to every hop while each address in the chain is a Slack origin, and the
// check sets the token again on such a hop because Go drops Authorization on a change of host. Once the chain leaves Slack's origins,
// httpx.Redirect applies the credential rule: that hop and every later hop, back on Slack too, lose the token, every other header that
// is not portable, the Referer, the user info and each repeated credential query parameter, such as pub_secret in a public file link
func redirect(token string) func(*http.Request, []*http.Request) error {
	return func(next *http.Request, via []*http.Request) error {
		if len(via) > 3 {
			return errors.New("Slack sent the download on too many times.")
		}
		if slackOrigin(next.URL) && !slices.ContainsFunc(via, func(hop *http.Request) bool { return !slackOrigin(hop.URL) }) {
			next.Header.Set("Authorization", "Bearer "+token)
			return nil
		}
		return httpx.Redirect(next, via)
	}
}

// Describe returns what Slack knows about a chat: a channel by its id, or a person by their id, after opening their direct chat with the
// app. It asks each app workspace in turn, starting with the workspace where the chat was heard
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

// reaching returns the workspaces to ask about a chat, starting with the workspace where it was heard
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

// Chats returns the app's channels, direct chats and group chats in every workspace where it is installed. The chats it could read come
// back even when Slack refused the rest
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
		a.link.Log().Warn().Err(errors.Join(failed...)).Msg("Slack only returned some of the app's chats")
	}
	return out, nil
}

// History returns the earlier messages in the chat or its thread, oldest first, in the form the agent sees: Slack's marks spelled out,
// the text in their blocks, previews and files, and the reactions on them. Notices that Slack itself writes into a chat are left out. A
// thread always includes its root message, since the root says what the thread is about
func (a *app) History(ctx context.Context, place gateway.Chat, limit int, before string) ([]gateway.Message, error) {
	w := a.at(place)
	var found []slack.Message
	limit = min(max(limit, 1), 200)
	if place.Thread != "" {
		// A thread lists its replies oldest first, so they are read up to the message given and the last ones are kept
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
		// The app's own messages come from the app, under the id it has in every workspace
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
