package extensionsdk

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/anypb"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/structpb"

	protocolv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/extensions/protocol/v1"
)

type host struct {
	peer *peer
}

func (h *host) Info() Info {
	h.peer.mu.Lock()
	defer h.peer.mu.Unlock()
	return h.peer.info
}

func (h *host) Register(r Registration) (*Handle, error) {
	return h.peer.add(r)
}

func (h *host) OnUnload(fn func() error) {
	if fn == nil {
		return
	}
	h.peer.mu.Lock()
	defer h.peer.mu.Unlock()
	h.peer.unload = append(h.peer.unload, fn)
}

func (h *host) ask(ctx context.Context, request *protocolv1.Frame, result proto.Message) error {
	link, err := h.peer.connection()
	if err != nil {
		return err
	}
	if ctx == nil {
		ctx = context.Background()
	}
	return link.call(ctx, request, result)
}

func (h *host) Emit(ctx context.Context, event string, payload any) (int, error) {
	data, err := json.Marshal(payload)
	if err != nil {
		return 0, err
	}
	var out protocolv1.Count
	err = h.ask(ctx, &protocolv1.Frame{Body: &protocolv1.Frame_Emit{Emit: &protocolv1.Emit{Event: event, Payload: data}}}, &out)
	return int(out.GetCount()), err
}

func (h *host) Setting(ctx context.Context, key string, def any) (any, error) {
	var out protocolv1.Setting
	if err := h.ask(ctx, &protocolv1.Frame{Body: &protocolv1.Frame_GetSetting{GetSetting: &protocolv1.GetSetting{Key: key}}}, &out); err != nil {
		return def, err
	}
	if !out.GetSet() {
		return def, nil
	}
	val := out.GetValue().AsInterface()
	if val == nil {
		return def, nil
	}
	value, err := typed(val, def)
	if err != nil {
		return def, fmt.Errorf("setting %s is not a %T: %w", key, def, err)
	}
	return value, nil
}

func (h *host) SetSetting(ctx context.Context, key string, value any) error {
	var pbVal *structpb.Value
	if value != nil {
		var err error
		if pbVal, err = valueOf(value); err != nil {
			return err
		}
	}
	return h.ask(ctx, &protocolv1.Frame{Body: &protocolv1.Frame_SetSetting{SetSetting: &protocolv1.SetSetting{Key: key, Value: pbVal}}}, nil)
}

func (h *host) Env(ctx context.Context, name string) (string, bool, error) {
	var out protocolv1.Variable
	err := h.ask(ctx, &protocolv1.Frame{Body: &protocolv1.Frame_GetEnv{GetEnv: &protocolv1.GetEnv{Name: name}}}, &out)
	return out.GetValue(), out.GetSet(), err
}

func (h *host) ReadFile(ctx context.Context, path string) ([]byte, error) {
	var out protocolv1.File
	err := h.ask(ctx, &protocolv1.Frame{Body: &protocolv1.Frame_ReadFile{ReadFile: &protocolv1.ReadFile{Path: path}}}, &out)
	return out.GetData(), err
}

func (h *host) WriteFile(ctx context.Context, path string, data []byte) error {
	return h.ask(ctx, &protocolv1.Frame{Body: &protocolv1.Frame_WriteFile{WriteFile: &protocolv1.WriteFile{Path: path, Data: data}}}, nil)
}

func (h *host) ListFolder(ctx context.Context, path string) ([]FolderEntry, error) {
	var out protocolv1.Folder
	if err := h.ask(ctx, &protocolv1.Frame{Body: &protocolv1.Frame_ListFolder{ListFolder: &protocolv1.ListFolder{Path: path}}}, &out); err != nil {
		return nil, err
	}
	entries := make([]FolderEntry, 0, len(out.GetEntries()))
	for _, entry := range out.GetEntries() {
		entries = append(entries, FolderEntry{Name: entry.GetName(), Dir: entry.GetDir(), Size: entry.GetSize()})
	}
	return entries, nil
}

func (h *host) Remove(ctx context.Context, path string) error {
	return h.ask(ctx, &protocolv1.Frame{Body: &protocolv1.Frame_RemoveFile{RemoveFile: &protocolv1.RemoveFile{Path: path}}}, nil)
}

func (h *host) Fetch(ctx context.Context, request Request) (*Response, error) {
	fetch := &protocolv1.Fetch{Method: request.Method, Url: request.URL, Headers: request.Headers, Body: request.Body, SignIn: request.SignIn}
	if request.Timeout > 0 {
		fetch.Timeout = durationpb.New(request.Timeout)
	}
	var out protocolv1.Response
	if err := h.ask(ctx, &protocolv1.Frame{Body: &protocolv1.Frame_Fetch{Fetch: fetch}}, &out); err != nil {
		return nil, err
	}
	return &Response{Status: int(out.GetStatus()), Headers: out.GetHeaders(), Body: out.GetBody()}, nil
}

func (h *host) request(ctx context.Context, request, result proto.Message) error {
	asked, err := anypb.New(request)
	if err != nil {
		return err
	}
	return h.ask(ctx, &protocolv1.Frame{Body: &protocolv1.Frame_Ask{Ask: &protocolv1.Ask{Request: asked}}}, result)
}

func (h *host) RunTool(ctx context.Context, sessionID, cwd, name string, args map[string]any) (string, error) {
	pbArgs, err := structOf(args)
	if err != nil {
		return "", err
	}
	var out protocolv1.Text
	err = h.request(ctx, &protocolv1.RunTool{Session: sessionID, Name: name, Args: pbArgs, Cwd: cwd}, &out)
	return out.GetText(), err
}

func (h *host) Send(ctx context.Context, sessionID, text string) error {
	if strings.TrimSpace(text) == "" {
		return errors.New("message text is required")
	}
	return h.request(ctx, &protocolv1.Send{Session: sessionID, Text: text}, nil)
}

func (h *host) On(ctx context.Context, name string) (bool, error) {
	var out protocolv1.Found
	err := h.ask(ctx, &protocolv1.Frame{Body: &protocolv1.Frame_Lookup{Lookup: &protocolv1.Lookup{Name: name}}}, &out)
	return out.GetOn(), err
}

// Log writes to stderr before the host connection is established so icebath captures startup logs.
func (h *host) Log(level Level, message string) {
	link, err := h.peer.connection()
	if err != nil {
		fmt.Fprintln(os.Stderr, message)
		return
	}
	link.notify(&protocolv1.Frame{Body: &protocolv1.Frame_Log{Log: &protocolv1.Log{Level: level, Message: message}}})
}
