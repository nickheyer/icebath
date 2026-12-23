package gateway

import (
	"context"

	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// ChatAsker is the chat a command such as /update came from, for work that reports back to it while it runs and after a restart. Post
// sends a line there now, Planned has it told notice once icebath is back after the restart this process stops for, Unplanned undoes
// that for a restart that did not happen, and Tell reports a failure there.
type ChatAsker struct {
	Post      func(ctx context.Context, text string) error
	Planned   func(notice string)
	Unplanned func()
	Tell      func(text string)
}

// Asker returns the chat session in profile is linked to, false when the session is not a chat of a connected chat app.
func (g *Gateway) Asker(profile, session string) (ChatAsker, bool) {
	link, r, ok := g.chatting(profile, session)
	if !ok {
		return ChatAsker{}, false
	}
	r.mu.Lock()
	chat, user := r.Chat, r.User
	r.mu.Unlock()
	asker := restartAsker{ID: strs.Random(12), Profile: link.Profile(), App: link.Platform.Name, Chat: chat}
	return ChatAsker{
		Post: func(ctx context.Context, text string) error {
			bounded, cancel := context.WithTimeout(context.WithoutCancel(ctx), restartNoticeWait)
			defer cancel()
			_, _, err := g.posts(g.inLanguage(bounded, link, r, user), link, chat, text, sending{role: Interim})
			return err
		},
		Planned: func(notice string) {
			told := asker
			told.Notice = notice
			g.restartAsked(told)
		},
		Unplanned: func() { g.restartUnasked(asker) },
		Tell:      func(text string) { g.tell(link.ctx, link, r, text) },
	}, true
}
