package app

import (
	"context"

	tea "charm.land/bubbletea/v2"

	agentv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/agent/v1"
	"github.com/nickheyer/icebath/v2/pkg/tui"
)

// sizing is what one chat window tells the server about the size of its transcript area, so commands the server runs for the session
// format their output for it.
type sizing struct {
	// Transcript area the window last laid out, in columns and rows
	wide, tall int
	// Session and size the server last took from this window, and the window the session named as its holder then. An empty session
	// means nothing was reported
	id         string
	cols, rows int
	holder     string
	// View laid out a size the server does not have and asked the UI loop to report it
	asked bool
	// A report is on its way, and stop cancels it
	sending bool
	stop    context.CancelFunc
}

// unreported reports whether this window holds its session and the server does not have the transcript area's size. Only the window
// that holds a session reports a size, as the server refuses one from any other. A window that may write a session nobody holds, or
// that writes beside its holder, is refused, and it reports again once the session names another holder, which is how it learns that
// it took the session over.
func (c *chat) unreported() bool {
	if c.id == "" || c.log.state == nil || c.readOnly() || c.size.wide < 1 || c.size.tall < 1 {
		return false
	}
	return c.size.id != c.id || c.size.cols != c.size.wide || c.size.rows != c.size.tall || c.size.holder != c.log.state.GetHolder()
}

// measured records the transcript area View laid out and asks the UI loop to report it when the server does not have it. View returns
// no command, so the ask reaches the loop as a message, and one ask stands for every frame drawn until the loop takes it.
func (c *chat) measured(wide, tall int) {
	c.size.wide, c.size.tall = wide, tall
	if c.size.asked || c.size.sending || !c.unreported() {
		return
	}
	c.size.asked = true
	go c.kit.ApplyTo(c, func() tea.Cmd {
		c.size.asked = false
		return c.resize()
	})
}

// resize reports the transcript area's size to the server when this window holds the session and the size is news to the server. One
// report is out at a time, and the size laid out when it returns is reported next, so dragging the terminal's edge sends the sizes the
// server can keep up with and always ends on the last one. A window that stops holding its session forgets what it reported, so it
// reports again when it takes the session over.
func (c *chat) resize() tea.Cmd {
	if c.log.state != nil && c.readOnly() {
		c.size.id = ""
	}
	if c.size.sending || !c.unreported() {
		return nil
	}
	id, on, cols, rows, holder, epoch := c.id, c.on(), c.size.wide, c.size.tall, c.log.state.GetHolder(), c.epoch
	ctx, stop := context.WithCancel(c.kit.Env.Ctx)
	c.size.sending, c.size.stop = true, stop
	return tui.AsyncTo(c, func() func() tea.Cmd {
		_, _ = c.desk.agents.Resize(ctx, &agentv1.ResizeRequest{SessionId: id, Profile: on, Columns: int32(cols), Rows: int32(rows)})
		stop()
		return func() tea.Cmd {
			c.size.sending, c.size.stop = false, nil
			if epoch != c.epoch {
				return nil
			}
			// A refused report counts as taken, so a session another window took in the meantime is not asked again and again. The
			// state event that tells this window it holds the session again, or that names another holder, asks for it again.
			c.size.id, c.size.cols, c.size.rows, c.size.holder = id, cols, rows, holder
			return c.resize()
		}
	})
}
