package server

import (
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"slices"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/gateway"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// statusTail returns the last lines of /status: when the session started and was last active, for a chat app session the chat it
// lives in, and the chat apps of the session's profile linked now.
func (a *Agent) statusTail(r *run, session *sessionsv1.Session) string {
	var out strings.Builder
	if started := session.GetCreated(); started != nil {
		fmt.Fprintf(&out, "- **Started** %s\n", strs.Relative(started.AsTime()))
	}
	if active := session.GetUpdated(); active != nil {
		fmt.Fprintf(&out, "- **Last active** %s\n", strs.Relative(active.AsTime()))
	}
	if peer := session.GetPeer(); peer.GetChatId() != "" {
		chat := "`" + peer.GetChatId() + "`"
		if name := strings.TrimSpace(peer.GetDisplayName()); name != "" {
			chat = name + " (" + chat + ")"
		}
		fmt.Fprintf(&out, "- **Chat** %s on %s\n", chat, cmp.Or(platformOf(session), "a chat app"))
		if thread := peer.GetThreadId(); thread != "" {
			fmt.Fprintf(&out, "- **Thread** `%s`\n", thread)
		}
		if key := peer.GetSessionKey(); key != "" {
			// The routing key names the chat's members, so a status shown in a shared chat gives a fingerprint of it, never the key.
			sum := sha256.Sum256([]byte(key))
			fmt.Fprintf(&out, "- **Chat key** sha256:%s\n", hex.EncodeToString(sum[:])[:12])
		}
	}
	if linked := a.linkedChats(r.profileName()); len(linked) > 0 {
		fmt.Fprintf(&out, "- **Chat apps** %s connected\n", strings.Join(linked, ", "))
	}
	return out.String()
}

// linkedChats returns the titles of the profile's chat apps connected now, sorted, or nil when none is or chat apps are not served.
func (a *Agent) linkedChats(profile string) []string {
	if a.chats == nil || a.chats.Host() == nil {
		return nil
	}
	var linked []string
	for _, status := range a.chats.Host().Statuses(profile) {
		if status.State == gateway.Connected {
			linked = append(linked, cmp.Or(status.Platform.Title, status.Platform.Name))
		}
	}
	slices.Sort(linked)
	return slices.Compact(linked)
}
