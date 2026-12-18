package wire

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"sync"
)

// Link error codes, stable slugs a client can branch on.
const (
	LinkUnconfigured  = "relay_not_configured"
	LinkUnprovisioned = "relay_not_provisioned"
	LinkUnauthorized  = "relay_not_authorized"
	LinkNoPlatform    = "platform_not_provisioned"
	LinkUnbound       = "instance_not_bound"
	LinkUnavailable   = "connector_unavailable"
	LinkRefused       = "connector_refused"
	LinkUnreachable   = "connector_unreachable"
	LinkNotFronted    = "platform_not_fronted"
	LinkManaged       = "managed_elsewhere"
)

// LinkError is an account link call that cannot be served.
type LinkError struct {
	Code    string
	Message string
	// HTTP status the connector answered, or 0.
	Status int
}

func (e *LinkError) Error() string { return e.Message }

// linkRefusals returns the map from connector statuses to the errors a link client gets. Any other 4xx is a refusal with the
// connector's reason, and a 5xx, 408 or 429 means try again shortly.
var linkRefusals = sync.OnceValue(func() map[int]LinkError {
	return map[int]LinkError{
		http.StatusUnauthorized: {Code: LinkUnauthorized,
			Message: "The connector no longer accepts this agent's credentials. Reconnect the connector chat app to provision it again."},
		http.StatusForbidden: {Code: LinkNoPlatform, Message: "The connector is not set up for this chat app on this agent."},
		http.StatusConflict: {Code: LinkUnbound,
			Message: "This agent is not bound to the connector yet. Reconnect the connector chat app and try again."},
	}
})

// linked turns a failed management call into a LinkError.
func linked(err error) error {
	var answer *HTTPError
	if !errors.As(err, &answer) {
		return &LinkError{Code: LinkUnreachable, Message: "Could not reach the connector: " + strings.TrimSuffix(err.Error(), ".") + "."}
	}
	if refusal, ok := linkRefusals()[answer.Status]; ok {
		refusal.Status = answer.Status
		return &refusal
	}
	if answer.Status >= 500 || answer.Status == http.StatusRequestTimeout || answer.Status == http.StatusTooManyRequests {
		return &LinkError{Code: LinkUnavailable, Message: "The connector is not answering right now. Try again shortly.", Status: answer.Status}
	}
	reason := answer.Reason()
	if reason == "" {
		reason = fmt.Sprintf("The connector answered HTTP %d", answer.Status)
	}
	return &LinkError{Code: LinkRefused, Message: strings.TrimSuffix(reason, ".") + ".", Status: answer.Status}
}

// Manager reaches the connector's account management routes as this agent. Codes are minted with the per-gateway secret, which only
// the link holds, and the connector reads the instance from its stored secret record, never from a request body.
type Manager struct {
	Connector   Connector
	Credentials Credentials
}

// call posts body to path and returns the answer object.
func (m Manager) call(ctx context.Context, path string, body any) (object, error) {
	var answer object
	if _, err := m.Connector.post(ctx, path, m.Credentials.Bearer(), body, &answer); err != nil {
		return nil, linked(err)
	}
	return answer, nil
}

// ManagedBy reports who governs account linking for this agent: "connector" unless the connector names another service, which then
// is the only place accounts can be linked. A connector without the access route has no such service either.
func (m Manager) ManagedBy(ctx context.Context) (string, error) {
	var answer object
	if err := m.Connector.get(ctx, "/manage/access/list", m.Credentials.Bearer(), &answer); err != nil {
		var missing *HTTPError
		if errors.As(err, &missing) && missing.Status == http.StatusNotFound {
			return "connector", nil
		}
		return "", linked(err)
	}
	if by := strings.TrimSpace(answer.text("managedBy")); by != "" && by != "connector" {
		return by, nil
	}
	return "connector", nil
}

// Code is a one-time link code.
type Code struct {
	Code, Expires string
}

// RequestLink mints a code that binds the chat account which sends it to the shared bot to this agent.
func (m Manager) RequestLink(ctx context.Context, platform string) (Code, error) {
	by, err := m.ManagedBy(ctx)
	if err != nil {
		return Code{}, err
	}
	if by != "connector" {
		return Code{}, &LinkError{Code: LinkManaged, Status: http.StatusConflict,
			Message: "Accounts for this agent are linked through " + by + ", which manages its access, so the connector cannot issue a code here."}
	}
	answer, err := m.call(ctx, "/manage/link", struct {
		Platform string `json:"platform"`
	}{platform})
	if err != nil {
		return Code{}, err
	}
	code := strings.TrimSpace(answer.text("code"))
	if code == "" {
		return Code{}, &LinkError{Code: LinkRefused, Message: "The connector did not issue a link code."}
	}
	return Code{Code: code, Expires: answer.text("expiresAt")}, nil
}

// LinkState reports "pending" until code is redeemed, "inactive" once used or expired, or "refused" with the connector's reason.
func (m Manager) LinkState(ctx context.Context, code string) (state, reason string, err error) {
	answer, err := m.call(ctx, "/manage/link/state", struct {
		Code string `json:"code"`
	}{code})
	if err != nil {
		return "", "", err
	}
	return firstOf(answer.text("state"), "inactive"), answer.text("reason"), nil
}

// Account is a chat account linked to this agent.
type Account struct {
	ID, Name, Linked string
}

// Accounts lists the accounts linked to this agent on each of platforms.
func (m Manager) Accounts(ctx context.Context, platforms []string) (map[string][]Account, error) {
	out := map[string][]Account{}
	if len(platforms) == 0 {
		return out, nil
	}
	answer, err := m.call(ctx, "/manage/link-status", struct {
		Platforms []string `json:"platforms"`
	}{platforms})
	if err != nil {
		return nil, err
	}
	for _, raw := range answer.list("statuses") {
		row := parse(raw)
		platform := row.text("platform")
		if platform == "" {
			continue
		}
		for _, entry := range row.list("accounts") {
			account := parse(entry)
			if account == nil {
				var id string
				if text := strings.Trim(strings.TrimSpace(string(entry)), `"`); text != "" {
					id = text
				}
				out[platform] = append(out[platform], Account{ID: id})
				continue
			}
			out[platform] = append(out[platform], Account{
				ID:     firstOf(account.text("platformUserId"), account.text("userId"), account.text("id")),
				Name:   firstOf(account.text("displayName"), account.text("username"), account.text("name")),
				Linked: firstOf(account.text("linkedAt"), account.text("createdAt")),
			})
		}
	}
	return out, nil
}

// Unlink removes a linked account from this agent.
func (m Manager) Unlink(ctx context.Context, platform, user string) error {
	_, err := m.call(ctx, "/manage/unlink", struct {
		Platform string `json:"platform"`
		User     string `json:"platformUserId"`
	}{platform, user})
	return err
}

// Bot is the shared bot account behind one fronted chat app.
type Bot struct {
	ID, Username, Phone string
}

// BotURL returns the address that opens a direct chat with the shared bot, prefilled with the link command for chat apps that take
// one, or "" when the entry names no reachable handle.
func BotURL(platform string, bot Bot, code string) string {
	switch platform {
	case "telegram":
		if username := strings.TrimPrefix(strings.TrimSpace(bot.Username), "@"); username != "" {
			return "https://t.me/" + username
		}
	case "discord":
		if id := strings.TrimSpace(bot.ID); id != "" {
			return "https://discord.com/users/" + id
		}
	case "whatsapp":
		number := strings.Map(func(r rune) rune {
			if r >= '0' && r <= '9' {
				return r
			}
			return -1
		}, firstOf(bot.Phone, bot.ID))
		if number == "" {
			return ""
		}
		text := "/link"
		if code != "" {
			text += " " + code
		}
		return "https://wa.me/" + number + "?text=" + strings.ReplaceAll(url.QueryEscape(text), "+", "%20")
	}
	return ""
}
