package server

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connectinprocess"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/hooks"
	sqliteconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/sessions/sqlite/config"
	sqlitesessions "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/sessions/sqlite/sessions"
	"github.com/lotekrelay/icebath/v2/internal/running"
	"github.com/lotekrelay/icebath/v2/internal/server"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/terminal"
	terminalconfig "github.com/lotekrelay/icebath/v2/internal/terminal/config"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
	toolsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/tools/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/tools/v1/toolsv1connect"
)

// savedHost is a tool service over a real session store and a real terminal, with the profiles default and other.
type savedHost struct {
	cfg    *config.Config
	store  sessions.Store
	client toolsv1connect.ToolServiceClient
}

// newSavedHost starts the tool service of savedHost. The render tool declares an image file in its result.
func newSavedHost(t *testing.T) *savedHost {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv("USERPROFILE", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	stores := sessions.New(cfg, nil)
	self, err := running.Join(dir, running.Process{Purpose: running.AsServer})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { self.Close() })
	stores.Running(self)
	sqliteconfig.Register(cfg)
	sqlitesessions.Register(&stores.Registry, cfg)
	tm := terminal.New(cfg, nil)
	host := tools.New(cfg, hooks.New(cfg))
	nop := func(context.Context, *tools.Call) string { return "" }
	host.Register(testShelf{defs: []tools.Def{
		{Name: "terminal", Toolset: "terminal", Schema: tools.Schema("Runs commands.", nil, nil), Handler: nop},
		{Name: "render", Toolset: "media", Schema: tools.Schema("Makes an image.", nil, nil), Handler: nop,
			Returns: tools.Returned("", []string{"image"}, map[string]any{"image": tools.SavedFile("The image the call made.")})},
	}})
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"default", "other"} {
		if err := os.MkdirAll(cfg.ProfileDir(name), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	store, err := stores.Current()
	if err != nil {
		t.Fatal(err)
	}
	srv := server.New(cfg)
	Register(srv, cfg, host, stores, tm)
	t.Cleanup(func() {
		srv.Close()
		tm.Close()
		stores.Close()
		cfg.Close()
	})
	return &savedHost{cfg: cfg, store: store, client: toolsv1connect.NewToolServiceClient(connect.NewClient(connectinprocess.New(srv.Services())))}
}

// stored creates a session of profile holding a call of tool and its result text, and returns the session's ID and the result's row
// ID.
func (h *savedHost) stored(t *testing.T, profile, tool, text string) (string, int64) {
	t.Helper()
	made, err := h.store.Create(t.Context(), &sessionsv1.Session{Profile: profile, Source: "local", Directory: t.TempDir()},
		&sessionsv1.Message{Role: sessionsv1.Role_ROLE_USER, Text: "Run it."},
		&sessionsv1.Message{Role: sessionsv1.Role_ROLE_ASSISTANT, ToolCalls: []*sessionsv1.ToolCall{{Id: "call-1", Name: tool, Arguments: "{}"}}},
		&sessionsv1.Message{Role: sessionsv1.Role_ROLE_TOOL, ToolCallId: "call-1", ToolName: tool, Text: text})
	if err != nil {
		t.Fatal(err)
	}
	messages, err := h.store.Messages(t.Context(), made.GetId(), sessions.Display)
	if err != nil {
		t.Fatal(err)
	}
	for _, message := range messages {
		if message.GetRole() == sessionsv1.Role_ROLE_TOOL {
			return made.GetId(), message.GetId()
		}
	}
	t.Fatal("the session holds no tool result")
	return "", 0
}

// spilled saves content as the whole output of a terminal call in profile's spill folder and returns the result text that names it
// and the path it names.
func (h *savedHost) spilled(t *testing.T, profile, content string) (string, string) {
	t.Helper()
	block := tools.Spill(&tools.Env{Config: h.cfg.In(profile)}, content, "terminal", "call-1", 1000, 200)
	path, _, _, ok := tools.Saved(block)
	if !ok {
		t.Fatalf("the output was not spilled: %q", block)
	}
	return block, path
}

// read reads through ToolService.Saved until the stream ends, and returns the parts it sent.
func (h *savedHost) read(t *testing.T, request *toolsv1.SavedRequest) ([]*toolsv1.SavedResponse, error) {
	t.Helper()
	stream, err := h.client.Saved(t.Context(), request)
	if err != nil {
		return nil, err
	}
	defer stream.Close()
	var parts []*toolsv1.SavedResponse
	for {
		part, err := stream.Receive()
		if errors.Is(err, io.EOF) {
			return parts, nil
		}
		if err != nil {
			return parts, err
		}
		parts = append(parts, part)
	}
}

// refused fails the test unless err carries code.
func refused(t *testing.T, what string, err error, code connect.Code) {
	t.Helper()
	if connect.CodeOf(err) != code {
		t.Errorf("%s = %v, want %v", what, err, code)
	}
}

// TestSavedStreamsASpilledOutputInParts verifies that the whole output a stored result spilled to a file reads back in parts of at
// most 64 KiB, each saying where it starts and how large the file is, the last one done, and that an offset and a limit read the
// part they name.
func TestSavedStreamsASpilledOutputInParts(t *testing.T) {
	h := newSavedHost(t)
	content := strings.Repeat("0123456789", 10_000)
	block, path := h.spilled(t, "default", content)
	session, message := h.stored(t, "default", "terminal", block)
	parts, err := h.read(t, &toolsv1.SavedRequest{SessionId: session, Message: message, Path: path})
	if err != nil {
		t.Fatal(err)
	}
	var whole bytes.Buffer
	for i, part := range parts {
		if part.GetOffset() != int64(whole.Len()) || part.GetSize() != int64(len(content)) || part.GetDone() != (i == len(parts)-1) ||
			part.GetMimeType() != "text/plain; charset=utf-8" || len(part.GetData()) > 64<<10 {
			t.Errorf("part %d = offset %d, size %d, done %v, %s, %d bytes", i, part.GetOffset(), part.GetSize(), part.GetDone(),
				part.GetMimeType(), len(part.GetData()))
		}
		whole.Write(part.GetData())
	}
	if len(parts) != 2 || whole.String() != content {
		t.Fatalf("read %d parts holding %d bytes, want 2 parts holding the %d bytes saved", len(parts), whole.Len(), len(content))
	}
	for _, c := range []struct {
		offset, limit int64
		want          string
	}{{99_990, 0, "0123456789"}, {10, 5, "01234"}, {200_000, 0, ""}} {
		parts, err := h.read(t, &toolsv1.SavedRequest{SessionId: session, Message: message, Path: path, Offset: c.offset, Limit: c.limit})
		if err != nil || len(parts) != 1 || string(parts[0].GetData()) != c.want || !parts[0].GetDone() {
			t.Errorf("offset %d limit %d = %v, %v, want one part %q", c.offset, c.limit, parts, err, c.want)
		}
	}
}

// TestSavedReadsAFileTheToolDeclares verifies that a file a tool names in a result field it declares as a saved file reads back with
// the MIME type of its bytes.
func TestSavedReadsAFileTheToolDeclares(t *testing.T) {
	h := newSavedHost(t)
	image := filepath.Join(h.cfg.ProfileDir("default"), "cache", "generated", "a.png")
	if err := os.MkdirAll(filepath.Dir(image), 0o700); err != nil {
		t.Fatal(err)
	}
	png := append([]byte("\x89PNG\r\n\x1a\n"), make([]byte, 64)...)
	if err := os.WriteFile(image, png, 0o600); err != nil {
		t.Fatal(err)
	}
	session, message := h.stored(t, "default", "render", tools.JSON(map[string]any{"image": image}))
	parts, err := h.read(t, &toolsv1.SavedRequest{SessionId: session, Message: message, Path: image})
	if err != nil || len(parts) != 1 || !bytes.Equal(parts[0].GetData(), png) || parts[0].GetMimeType() != "image/png" {
		t.Fatalf("declared image = %v, %v", parts, err)
	}
}

// TestSavedRefusesAPathNoStoredResultNames verifies that a file the stored result does not name is never read: another file of the
// same cache folder, a file of the profile outside its cache folders, and a message that is not there.
func TestSavedRefusesAPathNoStoredResultNames(t *testing.T) {
	h := newSavedHost(t)
	block, _ := h.spilled(t, "default", strings.Repeat("a", 5000))
	loose := tools.Save(h.cfg, "a file no result names", "loose")
	if loose == "" {
		t.Fatal("the loose file was not saved")
	}
	keys := filepath.Join(h.cfg.ProfileDir("default"), ".env")
	if err := os.WriteFile(keys, []byte("TOKEN=secret\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	session, message := h.stored(t, "default", "terminal", block)
	for _, path := range []string{loose, keys, "/etc/passwd"} {
		parts, err := h.read(t, &toolsv1.SavedRequest{SessionId: session, Message: message, Path: path})
		refused(t, "reading "+path, err, connect.CodePermissionDenied)
		if len(parts) > 0 {
			t.Errorf("reading %s sent %v", path, parts)
		}
	}
	_, err := h.read(t, &toolsv1.SavedRequest{SessionId: session, Message: message + 1000, Path: loose})
	refused(t, "a message that is not there", err, connect.CodeNotFound)
}

// TestSavedRefusesAResultOfAnotherProfilesSession verifies that a session of another profile is not found under the caller's profile,
// that a file only the other profile's result names is not read through a result of the caller's profile, and that the other profile's
// own file reads when the request names that profile.
func TestSavedRefusesAResultOfAnotherProfilesSession(t *testing.T) {
	h := newSavedHost(t)
	mine, _ := h.spilled(t, "default", strings.Repeat("m", 5000))
	theirs, theirPath := h.spilled(t, "other", strings.Repeat("t", 5000))
	session, message := h.stored(t, "default", "terminal", mine)
	otherSession, otherMessage := h.stored(t, "other", "terminal", theirs)
	_, err := h.read(t, &toolsv1.SavedRequest{SessionId: otherSession, Message: otherMessage, Path: theirPath})
	refused(t, "a session of another profile", err, connect.CodeNotFound)
	_, err = h.read(t, &toolsv1.SavedRequest{SessionId: session, Message: message, Path: theirPath})
	refused(t, "another profile's file through my result", err, connect.CodePermissionDenied)
	parts, err := h.read(t, &toolsv1.SavedRequest{Profile: "other", SessionId: otherSession, Message: otherMessage, Path: theirPath})
	if err != nil || len(parts) != 1 || string(parts[0].GetData()) != strings.Repeat("t", 5000) {
		t.Errorf("the other profile's own file = %v, %v", parts, err)
	}
}

// TestSavedRefusesAPathWithDotDot verifies that a path with a ".." element is refused even when the stored result names exactly that
// path, so a result cannot lead a read out of the folder its file lies in.
func TestSavedRefusesAPathWithDotDot(t *testing.T) {
	h := newSavedHost(t)
	block, path := h.spilled(t, "default", strings.Repeat("d", 5000))
	keys := filepath.Join(h.cfg.ProfileDir("default"), ".env")
	if err := os.WriteFile(keys, []byte("TOKEN=secret\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	// Joined by hand, because filepath.Join would clean the ".." away.
	sep := string(filepath.Separator)
	climbing := filepath.Dir(path) + sep + ".." + sep + ".." + sep + ".env"
	session, message := h.stored(t, "default", "terminal", strings.Replace(block, path, climbing, 1))
	parts, err := h.read(t, &toolsv1.SavedRequest{SessionId: session, Message: message, Path: climbing})
	refused(t, "a path with ..", err, connect.CodePermissionDenied)
	if len(parts) > 0 {
		t.Errorf("a path with .. sent %v", parts)
	}
}

// TestSavedAnswersARemovedFileWithExpired verifies that a saved file icebath already removed answers one message that says so.
func TestSavedAnswersARemovedFileWithExpired(t *testing.T) {
	h := newSavedHost(t)
	block, path := h.spilled(t, "default", strings.Repeat("e", 5000))
	session, message := h.stored(t, "default", "terminal", block)
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	parts, err := h.read(t, &toolsv1.SavedRequest{SessionId: session, Message: message, Path: path})
	if err != nil || len(parts) != 1 || parts[0].GetExpired() != tools.Expired(path) || parts[0].GetExpired() == "" || !parts[0].GetDone() {
		t.Errorf("a removed file = %v, %v, want one expired message", parts, err)
	}
}

// TestListCarriesTheResultShape verifies that ToolService.List gives a client the shape a tool declares for its result, with the
// field that names a saved file marked as one.
func TestListCarriesTheResultShape(t *testing.T) {
	h := newSavedHost(t)
	listing, err := h.client.List(t.Context(), &toolsv1.ListRequest{})
	if err != nil {
		t.Fatal(err)
	}
	for _, tool := range listing.GetTools() {
		if tool.GetName() != "render" {
			continue
		}
		image := tool.GetDisplay().GetReturns().GetFields()["properties"].GetStructValue().GetFields()["image"].GetStructValue().GetFields()
		if image["format"].GetStringValue() != tools.SavedFormat {
			t.Errorf("render returns = %v, want image marked a saved file", tool.GetDisplay().GetReturns())
		}
		return
	}
	t.Error("ToolService.List did not list render")
}

// TestClientEnvRulesTellAClientWhatToSend verifies that a client on the server's computer is told it is local, gets the toolchain
// names with the profile's passthrough names, the toolchain prefixes, the secret fragments, the limits of a session, and the variables
// that mean icebath started its process.
func TestClientEnvRulesTellAClientWhatToSend(t *testing.T) {
	h := newSavedHost(t)
	if err := h.cfg.Set(terminalconfig.ClientEnvPassthrough, []string{"MY_TOOL_HOME"}); err != nil {
		t.Fatal(err)
	}
	rules, err := h.client.ClientEnvRules(t.Context(), &toolsv1.ClientEnvRulesRequest{ClientHost: "laptop"})
	if err != nil {
		t.Fatal(err)
	}
	if !rules.GetLocal() || !slices.Contains(rules.GetNames(), "MY_TOOL_HOME") || !slices.Contains(rules.GetNames(), "PATH") ||
		!slices.Contains(rules.GetPrefixes(), "CONDA_") || !slices.Contains(rules.GetSecret(), "TOKEN") ||
		!slices.Contains(rules.GetBehaviour(), "ICEBATH_INFERENCE_PROVIDER") || rules.GetMaxNames() != tools.ClientMaxNames ||
		rules.GetMaxChars() != tools.ClientMaxChars || rules.GetAnyCase() != tools.FoldsNames() {
		t.Errorf("rules = %v", rules)
	}
	for _, name := range []string{terminal.LineageEnv, tools.DelegatedMarker, terminal.SpawnEnv} {
		if !slices.Contains(rules.GetLaunched(), name) {
			t.Errorf("launched names = %v, want %s among them", rules.GetLaunched(), name)
		}
	}
	kept := tools.ClientRules(rules.GetLocal(), []string{"MY_TOOL_HOME"}).Kept(map[string]string{"MY_TOOL_HOME": "/opt/tool",
		"GITHUB_TOKEN": "secret", "CONDA_PREFIX": "/opt/conda", "ICEBATH_HOME": "/x"})
	if len(kept) != 2 || kept["MY_TOOL_HOME"] == "" || kept["CONDA_PREFIX"] == "" {
		t.Errorf("the rules keep %v, want the passthrough name and the toolchain prefix only", kept)
	}
}
