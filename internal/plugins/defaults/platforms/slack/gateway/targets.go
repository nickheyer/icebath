package gateway

import (
	"context"
	"fmt"
	"regexp"
	"strings"

	"github.com/slack-go/slack"

	"github.com/nickheyer/icebath/v2/internal/gateway"
)

// Send target shapes: a conversation ID with an optional thread timestamp, a user ID, a user mention tag as Slack writes it in text,
// and an @handle. Slack does not post to a user ID, so user targets open the user's direct message channel first.
var (
	threadTarget = regexp.MustCompile(`^([CGD][A-Z0-9]{8,}):([^\s:]+)$`)
	userTarget   = regexp.MustCompile(`^[UW][A-Z0-9]{8,}$`)
	tagTarget    = regexp.MustCompile(`^<@([UW][A-Z0-9]{8,})(?:\|[^>]+)?>$`)
	handleTarget = regexp.MustCompile(`^@([A-Za-z0-9._-]{1,80})$`)
)

// handlesKept caps the cached @handle to user ID lookups.
const handlesKept = 1024

// targeted parses a Slack send target into a chat. User mention tags become the bare user ID and @handles are kept for Send to resolve
// through the workspace member list.
func targeted(target string) gateway.Chat {
	target = strings.TrimSpace(target)
	if found := threadTarget.FindStringSubmatch(target); found != nil {
		return gateway.Chat{ID: found[1], Thread: found[2]}
	}
	if found := tagTarget.FindStringSubmatch(target); found != nil {
		return gateway.Chat{ID: found[1]}
	}
	if handleTarget.MatchString(target) {
		return gateway.Chat{ID: target}
	}
	id, thread, _ := strings.Cut(target, ":")
	return gateway.Chat{ID: strings.TrimSpace(id), Thread: strings.TrimSpace(thread)}
}

// personal reports whether id names a person (a user ID or an @handle) rather than a conversation.
func personal(id string) bool {
	return userTarget.MatchString(id) || handleTarget.MatchString(id)
}

// reach replaces a user ID or @handle target with that person's direct message channel, keeping the requested thread.
func (a *app) reach(ctx context.Context, place gateway.Chat) (gateway.Chat, error) {
	if !personal(place.ID) {
		return place, nil
	}
	chat, err := a.Describe(ctx, place.ID)
	if err != nil {
		return place, err
	}
	chat.Thread = place.Thread
	return chat, nil
}

// handled resolves an @handle to a user ID in w, matching the Slack username first and then a unique display or real name.
func (a *app) handled(ctx context.Context, w workspace, handle string) (string, error) {
	name := strings.ToLower(strings.TrimPrefix(handle, "@"))
	key := w.team + "\x00" + name
	a.mu.Lock()
	id, ok := a.handles.get(key)
	a.mu.Unlock()
	if ok {
		return id, nil
	}
	users, err := w.api.GetUsersContext(ctx, slack.GetUsersOptionLimit(200))
	if err != nil {
		return "", err
	}
	var named []string
	for _, user := range users {
		if user.Deleted {
			continue
		}
		if strings.ToLower(user.Name) == name {
			id = user.ID
			break
		}
		for _, other := range []string{user.Profile.DisplayName, user.Profile.DisplayNameNormalized, user.RealName} {
			if other != "" && strings.ToLower(other) == name {
				named = append(named, user.ID)
				break
			}
		}
	}
	switch {
	case id != "":
	case len(named) == 1:
		id = named[0]
	case len(named) > 1:
		return "", gateway.Refuse(fmt.Errorf("Several Slack members are named %s. Use their user ID instead.", handle))
	default:
		return "", gateway.Refuse(fmt.Errorf("No Slack member is named %s. Check the handle, or use their user ID.", handle))
	}
	a.mu.Lock()
	a.handles.put(key, id, handlesKept)
	a.mu.Unlock()
	return id, nil
}
