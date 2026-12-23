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

	"github.com/lotekrelay/icebath/v2/internal/gateway"
	"github.com/lotekrelay/icebath/v2/pkg/httpx"
)

// threadPages caps thread history pagination at 10 pages (200 replies per page).
const threadPages = 10

// slackOrigin reports whether an address is an HTTPS URL on port 443 of a Slack host eligible for the app token.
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

// fileTeam returns the workspace ID embedded in a Slack file path, or empty if absent.
func fileTeam(address *url.URL) string {
	for _, part := range strings.Split(address.Path, "/") {
		if team, _, ok := strings.Cut(part, "-"); ok && len(team) > 1 && (team[0] == 'T' || team[0] == 'E') && strings.ToUpper(team) == team {
			return team
		}
	}
	return ""
}

// File download failure sentinels; errUnread and errSignIn trigger retries with other workspace tokens.
var (
	errUnread  = errors.New("Slack refused the file download. Grant the files:read scope and reinstall the app.")
	errSignIn  = errors.New("Slack returned a sign-in page instead of the file. Grant the files:read scope and reinstall the app.")
	errMissing = errors.New("Slack file no longer exists.")
)

// Fetch downloads a user-sent file, trying the file's workspace token and then other workspace tokens for Slack-hosted HTTPS URLs.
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

// fetch downloads the file at address using token.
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
	// Slack returns an HTML sign-in page when the token lacks file-read permission.
	case strings.HasPrefix(response.Header.Get("Content-Type"), "text/html"):
		response.Body.Close()
		return nil, errSignIn
	}
	return response.Body, nil
}

// download constructs a GET request for address, attaching token for Slack origins.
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

// downloader returns an HTTP client configured with Slack redirect and token-stripping checks.
func (a *app) downloader(token string) *http.Client {
	client := a.link.Client(0)
	client.CheckRedirect = redirect(token)
	return client
}

// redirect caps downloads at 3 redirects and strips the Authorization token once a hop leaves Slack origins.
func redirect(token string) func(*http.Request, []*http.Request) error {
	return func(next *http.Request, via []*http.Request) error {
		if len(via) > 3 {
			return errors.New("Slack file download exceeded maximum redirects.")
		}
		if slackOrigin(next.URL) && !slices.ContainsFunc(via, func(hop *http.Request) bool { return !slackOrigin(hop.URL) }) {
			next.Header.Set("Authorization", "Bearer "+token)
			return nil
		}
		return httpx.Redirect(next, via)
	}
}

// Describe resolves metadata for a channel or opens a DM for a user ID across configured workspaces.
func (a *app) Describe(ctx context.Context, id string) (gateway.Chat, error) {
	var last error
	handle := handleTarget()
	for _, w := range a.reaching(id) {
		if personal(id) {
			user := id
			if handle.MatchString(id) {
				named, err := a.handled(ctx, w, id)
				if err != nil {
					last = err
					continue
				}
				user = named
			}
			opened, _, _, err := w.api.OpenConversationContext(ctx, &slack.OpenConversationParameters{Users: []string{user}, ReturnIM: true})
			if err != nil {
				last = err
				continue
			}
			a.learn(opened.ID, w.team)
			return gateway.Chat{ID: opened.ID, Kind: gateway.Direct, Title: a.person(w, user).Name, Scope: w.team}, nil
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

// reaching returns configured workspaces ordered with id's home workspace first.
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

// Chats returns accessible channels, DMs, and group DMs across all installed workspaces.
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
		a.link.Log().Warn().Err(errors.Join(failed...)).Msg("Slack returned partial chat list")
	}
	return out, nil
}

// History returns earlier messages in a channel or thread oldest-first, preserving the thread root when capped.
func (a *app) History(ctx context.Context, place gateway.Chat, limit int, before string) ([]gateway.Message, error) {
	w := a.at(place)
	var found []slack.Message
	limit = min(max(limit, 1), 200)
	if place.Thread != "" {
		// Thread replies are returned oldest-first up to the requested cutoff.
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
		// Channel history is returned newest-first.
		for i := len(history.Messages) - 1; i >= 0; i-- {
			found = append(found, history.Messages[i])
		}
	}
	out := make([]gateway.Message, 0, len(found))
	own := a.own()
	for _, message := range found {
		m := told(message)
		switch m.SubType {
		case "", "file_share", "thread_broadcast", "bot_message", "me_message", "document_mention":
		default:
			continue
		}
		// Map app messages to the shared bot identity across workspaces.
		from := a.Identity()
		if !a.ours(m.User, m.BotID) {
			from = a.writer(w, m)
		}
		earlier := gateway.Message{ID: m.TS, Chat: place, From: from, Time: stamp(m.TS), Text: a.written(w, recounted(m, w.user, own), nil)}
		for _, f := range withForwarded(m.Files, m.Attachments) {
			if file, ok := fileOf(f); ok {
				earlier.Files = append(earlier.Files, file)
			}
		}
		out = append(out, earlier)
	}
	return out, nil
}
