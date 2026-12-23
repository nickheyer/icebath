package server

import (
	"context"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/config"
	protocolv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/extensions/protocol/v1"
	extensionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/extensions/v1"
)

// Size, in character cells, of the text a widget's slash command answers with: the server's own reply, sized as a chat message reads.
const (
	glanceCols = 60
	glanceRows = 20
)

// Glance answers the slash command of widget, given argument, for a client that does not show widgets itself: it opens the widget,
// ticks it once when its spec ticks, and renders it once as text in a code block (a picture becomes "[picture <type>]"). A widget that
// is closed after opening or ticking answers with its usage line.
func (v *Verbs) Glance(ctx context.Context, cfg *config.Config, widget *extensionsv1.Widget, argument string) (string, error) {
	w := &widgetService{host: v.service.host, config: v.service.config}
	extension, key, err := target(widget.GetExtension(), widget.GetKey())
	if err != nil {
		return "", err
	}
	spec, err := w.spec(cfg, extension, key)
	if err != nil {
		return "", err
	}
	state := &protocolv1.WidgetState{}
	if err := w.call(ctx, cfg, extension, key, &protocolv1.WidgetOpen{Argument: argument}, state); err != nil {
		return "", err
	}
	if state.GetOpen() && spec.GetTick() {
		ticked := &protocolv1.WidgetState{}
		if err := w.call(ctx, cfg, extension, key, &protocolv1.WidgetTick{State: state.GetState()}, ticked); err != nil {
			return "", err
		}
		state = ticked
	}
	if !state.GetOpen() {
		return usageLine(spec), nil
	}
	view, err := w.render(ctx, cfg, extension, key, state.GetState(), glanceCols, glanceRows)
	if err != nil {
		return "", err
	}
	return glanced(spec, view), nil
}

// glanced returns view as the text of a code block, one line per widget line with its spans joined, or a sentence saying the widget
// of spec shows nothing.
func glanced(spec *protocolv1.Widget, view *protocolv1.WidgetView) string {
	lines := make([]string, 0, len(view.GetLines()))
	for _, line := range view.GetLines() {
		if len(line.GetPicture()) > 0 {
			lines = append(lines, "[picture "+line.GetPictureMime()+"]")
			continue
		}
		var b strings.Builder
		for _, span := range line.GetSpans() {
			b.WriteString(span.GetText())
		}
		lines = append(lines, strings.TrimRight(b.String(), " "))
	}
	text := strings.Trim(strings.Join(lines, "\n"), "\n")
	if strings.TrimSpace(text) == "" {
		return "The widget /" + spec.GetId() + " shows nothing right now."
	}
	fence := strings.Repeat("`", max(3, longestRun(text, '`')+1))
	return fence + "\n" + text + "\n" + fence
}

// longestRun returns the length of the longest run of r in text.
func longestRun(text string, r rune) int {
	longest, run := 0, 0
	for _, c := range text {
		if c != r {
			run = 0
			continue
		}
		run++
		longest = max(longest, run)
	}
	return longest
}
