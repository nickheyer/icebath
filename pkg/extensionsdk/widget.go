package extensionsdk

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/durationpb"

	protocolv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/extensions/protocol/v1"
)

const shortestRefresh = 100 * time.Millisecond

// Mode selects whether a widget renders alongside the UI or as a modal overlay.
type Mode = protocolv1.Mode

const (
	ModeAmbient = protocolv1.Mode_MODE_AMBIENT
	ModeModal   = protocolv1.Mode_MODE_MODAL
)

// Zone selects where an ambient widget is anchored.
type Zone = protocolv1.Zone

const (
	ZoneTopLeft     = protocolv1.Zone_ZONE_TOP_LEFT
	ZoneTopRight    = protocolv1.Zone_ZONE_TOP_RIGHT
	ZoneBottomLeft  = protocolv1.Zone_ZONE_BOTTOM_LEFT
	ZoneBottomRight = protocolv1.Zone_ZONE_BOTTOM_RIGHT
	ZoneDockTop     = protocolv1.Zone_ZONE_DOCK_TOP
	ZoneDockBottom  = protocolv1.Zone_ZONE_DOCK_BOTTOM
)

// Role selects a semantic theme color for a Span.
type Role = protocolv1.Role

const (
	RolePrimary = protocolv1.Role_ROLE_PRIMARY
	RoleAccent  = protocolv1.Role_ROLE_ACCENT
	RoleText    = protocolv1.Role_ROLE_TEXT
	RoleMuted   = protocolv1.Role_ROLE_MUTED
	RoleLabel   = protocolv1.Role_ROLE_LABEL
	RoleOK      = protocolv1.Role_ROLE_OK
	RoleError   = protocolv1.Role_ROLE_ERROR
	RoleWarn    = protocolv1.Role_ROLE_WARN
)

// Span is a styled text run within a widget Line.
type Span struct {
	Text      string
	Role      Role
	Bold      bool
	Dim       bool
	Italic    bool
	Underline bool
	Inverse   bool
	picture   []byte
}

// Line represents a single horizontal row in a widget view.
type Line []Span

// PictureLine creates a widget line containing an encoded image (PNG, JPEG, GIF, WebP, BMP, TIFF, or ICO).
func PictureLine(data []byte) Line { return Line{{picture: data}} }

// Key represents a keypress or text input event delivered to a modal widget.
type Key struct {
	Text  string
	Name  string
	Ctrl  bool
	Alt   bool
	Shift bool
	// Paste is true when Text is pasted content rather than a single key press.
	Paste bool
}

// WidgetFrame provides dimensions and current state to Widget.Render.
type WidgetFrame[S any] struct {
	Cols  int
	Rows  int
	State S
}

// Widget registers an interactive terminal UI widget backed by a slash command and JSON-serialized state S.
type Widget[S any] struct {
	ID      string
	Help    string
	Usage   string
	Mode    Mode
	Zone    Zone
	Width   int
	Refresh time.Duration
	Open    func(ctx context.Context, argument string) (state S, open bool, err error)
	Input   func(ctx context.Context, state S, key Key) (next S, open bool, err error)
	Tick    func(ctx context.Context, state S) (next S, err error)
	Render  func(ctx context.Context, frame WidgetFrame[S]) ([]Line, error)
}

func decodeState[S any](data []byte) (S, error) {
	var state S
	if len(data) == 0 {
		return state, nil
	}
	err := json.Unmarshal(data, &state)
	return state, err
}

func encodeState[S any](state S, open bool) (*protocolv1.WidgetState, error) {
	data, err := json.Marshal(state)
	if err != nil {
		return nil, err
	}
	return &protocolv1.WidgetState{State: data, Open: open}, nil
}

func (w Widget[S]) bind() (*binding, error) {
	id, err := named("widget", "an id", slashless(w.ID))
	if err != nil {
		return nil, err
	}
	mode, zone := w.Mode, w.Zone
	if mode == protocolv1.Mode_MODE_UNSPECIFIED {
		mode = ModeAmbient
	}
	if zone == protocolv1.Zone_ZONE_UNSPECIFIED {
		zone = ZoneTopRight
	}
	if _, ok := protocolv1.Mode_name[int32(mode)]; !ok {
		return nil, fmt.Errorf("widget %s specifies an invalid mode", id)
	}
	if _, ok := protocolv1.Zone_name[int32(zone)]; !ok {
		return nil, fmt.Errorf("widget %s specifies an unknown zone", id)
	}
	if w.Render == nil {
		return nil, fmt.Errorf("widget %s is missing a Render function", id)
	}
	if w.Tick != nil && w.Refresh <= 0 {
		return nil, fmt.Errorf("widget %s sets Tick without a Refresh interval", id)
	}
	spec := &protocolv1.Widget{Id: id, Help: w.Help, Usage: w.Usage, Mode: mode, Zone: zone, Width: count(w.Width), Tick: w.Tick != nil,
		Input: w.Input != nil}
	if w.Refresh > 0 {
		spec.Refresh = durationpb.New(max(w.Refresh, shortestRefresh))
	}
	return &binding{noun: "widget", key: id, spec: spec, serve: func(ctx context.Context, request proto.Message) (proto.Message, error) {
		switch asked := request.(type) {
		case *protocolv1.WidgetOpen:
			if w.Open == nil {
				var state S
				return encodeState(state, true)
			}
			state, open, err := w.Open(ctx, asked.GetArgument())
			if err != nil {
				return nil, err
			}
			return encodeState(state, open)
		case *protocolv1.WidgetInput:
			key := asked.GetKey()
			if w.Input == nil {
				name := strings.ToLower(key.GetName())
				closing := name == "esc" || name == "q" || key.GetText() == "q" || (key.GetCtrl() && name == "c")
				return &protocolv1.WidgetState{State: asked.GetState(), Open: !closing}, nil
			}
			state, err := decodeState[S](asked.GetState())
			if err != nil {
				return nil, err
			}
			next, open, err := w.Input(ctx, state, Key{Text: key.GetText(), Name: key.GetName(), Ctrl: key.GetCtrl(), Alt: key.GetAlt(),
				Shift: key.GetShift(), Paste: key.GetPaste()})
			if err != nil {
				return nil, err
			}
			return encodeState(next, open)
		case *protocolv1.WidgetTick:
			if w.Tick == nil {
				return &protocolv1.WidgetState{State: asked.GetState(), Open: true}, nil
			}
			state, err := decodeState[S](asked.GetState())
			if err != nil {
				return nil, err
			}
			next, err := w.Tick(ctx, state)
			if err != nil {
				return nil, err
			}
			return encodeState(next, true)
		case *protocolv1.WidgetRender:
			state, err := decodeState[S](asked.GetState())
			if err != nil {
				return nil, err
			}
			lines, err := w.Render(ctx, WidgetFrame[S]{Cols: int(asked.GetCols()), Rows: int(asked.GetRows()), State: state})
			if err != nil {
				return nil, err
			}
			return view(lines), nil
		}
		return nil, unserved("widget", id, request)
	}}, nil
}

func view(lines []Line) *protocolv1.WidgetView {
	out := &protocolv1.WidgetView{Lines: make([]*protocolv1.WidgetLine, len(lines))}
	for i, line := range lines {
		if len(line) == 1 && line[0].picture != nil {
			out.Lines[i] = &protocolv1.WidgetLine{Picture: line[0].picture}
			continue
		}
		spans := make([]*protocolv1.Span, len(line))
		for j, span := range line {
			spans[j] = &protocolv1.Span{Text: span.Text, Role: span.Role, Bold: span.Bold, Dim: span.Dim, Italic: span.Italic,
				Underline: span.Underline, Inverse: span.Inverse}
		}
		out.Lines[i] = &protocolv1.WidgetLine{Spans: spans}
	}
	return out
}
