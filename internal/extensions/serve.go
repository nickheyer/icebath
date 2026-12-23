package extensions

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/rs/zerolog"
	"github.com/rs/zerolog/log"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/structpb"

	"github.com/lotekrelay/icebath/v2/internal/config"
	extensionsconfig "github.com/lotekrelay/icebath/v2/internal/extensions/config"
	"github.com/lotekrelay/icebath/v2/internal/mcp"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/web"
	"github.com/lotekrelay/icebath/v2/pkg/extensionsdk/wire"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	protocolv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/extensions/protocol/v1"
	"github.com/lotekrelay/icebath/v2/pkg/httpx"
)

const (
	// Default HTTP request timeout and response body size limit for extensions.
	httpTimeout = 30 * time.Second
	httpMaxBody = 64 << 20
	// Maximum file size readable in a single extension ReadFile frame.
	fileMax = 64 << 20
)

// serve dispatches one incoming frame from a guest extension under its manifest grants.
func (g *Guest) serve(ctx context.Context, frame *protocolv1.Frame) (proto.Message, error) {
	cfg := g.host.Config(g.profile)
	if g.fetching.Load() > 0 {
		// Bypass secret stores while this extension is fetching secrets to avoid recursive store calls.
		cfg = cfg.Plain()
	}
	// Tag config during load-chain calls so downstream lookups do not wait on starting guests.
	if loading(ctx) {
		defer g.host.asking(cfg)()
	}
	// Handle trial-run and project-extension overrides and record grant usage.
	if answer, done, err := g.aside(ctx, cfg, frame); done {
		return answer, err
	}
	m := g.extension.Manifest
	switch body := frame.GetBody().(type) {
	case *protocolv1.Frame_Log:
		level := zerolog.InfoLevel
		switch body.Log.GetLevel() {
		case protocolv1.Level_LEVEL_DEBUG:
			level = zerolog.DebugLevel
		case protocolv1.Level_LEVEL_WARN:
			level = zerolog.WarnLevel
		case protocolv1.Level_LEVEL_ERROR:
			level = zerolog.ErrorLevel
		}
		log.WithLevel(level).Ctx(ctx).Str("extension", m.Name).Str("profile", g.profile).Msg(body.Log.GetMessage())
		return nil, nil
	case *protocolv1.Frame_Changed:
		regs := g.host.accepted(g.extension, body.Changed.GetRegistrations().GetRegistrations())
		g.mu.Lock()
		g.regs = regs
		g.changes++
		g.mu.Unlock()
		g.host.changed(g.profile)
		return nil, nil
	case *protocolv1.Frame_GetSetting:
		key, err := settingKey(m.Name, body.GetSetting.GetKey())
		if err != nil {
			return nil, err
		}
		if _, _, declared := cfg.Setting(key); !declared && !cfg.Holds(key) {
			return &protocolv1.Setting{}, nil
		}
		value, err := structpb.NewValue(plain(cfg.Get(key)))
		return &protocolv1.Setting{Set: true, Value: value}, err
	case *protocolv1.Frame_SetSetting:
		key, err := settingKey(m.Name, body.SetSetting.GetKey())
		if err != nil {
			return nil, err
		}
		var value any
		if v := body.SetSetting.GetValue(); v != nil {
			value = v.AsInterface()
		}
		if referencing(value) {
			// Reject ${...} references because reading the setting back would expand profile env vars not granted to the extension.
			return nil, wire.Denied("Settings stored by %s cannot contain ${...} variable references.", m.Name)
		}
		return nil, cfg.Set(key, value)
	case *protocolv1.Frame_GetEnv:
		name := body.GetEnv.GetName()
		if !slices.Contains(m.Readable(), name) {
			return nil, wire.Denied("%s manifest does not grant access to variable %s.", m.Name, name)
		}
		if mcp.KeyName(name) {
			return nil, wire.Denied("%s cannot read %s, which holds the API key of an MCP server sign-in that icebath keeps from extensions.",
				m.Name, name)
		}
		value, ok := cfg.LookupEnv(name)
		return &protocolv1.Variable{Value: value, Set: ok}, nil
	case *protocolv1.Frame_ReadFile:
		target, err := g.granted(cfg, body.ReadFile.GetPath(), false)
		if err != nil {
			return nil, err
		}
		return read(target)
	case *protocolv1.Frame_ListFolder:
		target, err := g.granted(cfg, body.ListFolder.GetPath(), false)
		if err != nil {
			return nil, err
		}
		return list(target)
	case *protocolv1.Frame_WriteFile:
		target, err := g.granted(cfg, body.WriteFile.GetPath(), true)
		if err != nil {
			return nil, err
		}
		return nil, fsx.Write(target, body.WriteFile.GetData(), 0o644)
	case *protocolv1.Frame_RemoveFile:
		target, err := g.granted(cfg, body.RemoveFile.GetPath(), true)
		if err != nil {
			return nil, err
		}
		return nil, os.Remove(target)
	case *protocolv1.Frame_Fetch:
		return g.fetch(ctx, cfg, body.Fetch)
	case *protocolv1.Frame_Ask:
		return g.answered(ctx, cfg, body.Ask.GetRequest())
	case *protocolv1.Frame_Emit:
		count := g.host.emit(cfg, m.Name+":"+body.Emit.GetEvent(), body.Emit.GetPayload())
		return &protocolv1.Count{Count: int32(count)}, nil
	case *protocolv1.Frame_Lookup:
		name := body.Lookup.GetName()
		return &protocolv1.Found{On: slices.ContainsFunc(g.host.Active(cfg), func(other *Extension) bool { return other.Name == name })}, nil
	}
	return nil, wire.Unknown("Unsupported extension request.")
}

// owned returns an error if session does not exist or belongs to a different profile.
func (h *Extensions) owned(ctx context.Context, cfg *config.Config, session string) error {
	found, err := h.sessions.Profile(ctx, cfg, session)
	switch {
	case errors.Is(err, sessions.ErrNotFound):
		return wire.Unknown("Session %s not found.", session)
	case err != nil:
		return err
	case found.Profile() != cfg.Profile():
		return wire.Denied("Session %s belongs to another profile.", session)
	}
	return nil
}

// settingKey validates and namespaces an extension setting key, rejecting reserved host keys.
func settingKey(extension, key string) (string, error) {
	parts := strings.Split(key, ".")
	if slices.ContainsFunc(parts, func(part string) bool { return !config.Named(part) }) || slices.Contains(extensionsconfig.Reserved, parts[0]) {
		return "", fmt.Errorf("invalid setting key %q", key)
	}
	return extensionsconfig.Of(extension, key), nil
}

// referencing reports whether value contains any ${...} variable reference.
func referencing(value any) bool {
	switch v := value.(type) {
	case string:
		return strings.Contains(v, "${")
	case []any:
		return slices.ContainsFunc(v, referencing)
	case map[string]any:
		for key, item := range v {
			if strings.Contains(key, "${") || referencing(item) {
				return true
			}
		}
	}
	return false
}

// plain converts a setting value into JSON-compatible primitives (durations as seconds, string slices as []any).
func plain(value any) any {
	switch v := value.(type) {
	case time.Duration:
		return v.Seconds()
	case []string:
		out := make([]any, len(v))
		for i, item := range v {
			out[i] = item
		}
		return out
	}
	data, err := json.Marshal(value)
	if err != nil {
		return nil
	}
	var out any
	json.Unmarshal(data, &out)
	return out
}

// emit delivers an event to all subscribed extensions in cfg's profile and returns the number of deliveries dispatched.
func (h *Extensions) emit(cfg *config.Config, event string, payload []byte) int {
	kind := KindOf(&protocolv1.Subscription{})
	count := 0
	for _, guest := range h.Guests(cfg) {
		for _, item := range Specs[protocolv1.Subscription](guest) {
			if item.Spec.GetEvent() != event {
				continue
			}
			count++
			h.Go(func() {
				if err := guest.Call(h.ctx, kind, item.Key, &protocolv1.Delivery{Event: event, Payload: payload}, nil, 0); err != nil {
					log.Warn().Str("extension", guest.extension.Name).Str("event", event).Err(err).Msg("Extension event delivery failed")
				}
			})
		}
	}
	return count
}

// read reads target up to fileMax bytes.
func read(target string) (*protocolv1.File, error) {
	file, err := os.Open(target)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	data, err := io.ReadAll(io.LimitReader(file, fileMax+1))
	if err != nil {
		return nil, err
	}
	if len(data) > fileMax {
		return nil, fmt.Errorf("%s exceeds the %d MB extension read limit", target, fileMax>>20)
	}
	return &protocolv1.File{Data: data}, nil
}

func list(target string) (*protocolv1.Folder, error) {
	entries, err := os.ReadDir(target)
	if err != nil {
		return nil, err
	}
	out := &protocolv1.Folder{}
	for _, entry := range entries {
		var size int64
		if info, err := entry.Info(); err == nil && !entry.IsDir() {
			size = info.Size()
		}
		out.Entries = append(out.Entries, &protocolv1.FolderEntry{Name: entry.Name(), Dir: entry.IsDir(), Size: size})
	}
	return out, nil
}

// roots returns the named path prefixes available to guest file operations.
func (g *Guest) roots(cfg *config.Config) map[string]string {
	return map[string]string{"$ICEBATH_HOME": cfg.ProfileDir(g.profile), "$EXTENSION_DIR": g.extension.Dir,
		"$EXTENSION_DATA": g.extension.DataDir(cfg)}
}

// resolve expands ~ and named path prefixes, validates absoluteness, and resolves symlinks.
func resolve(p string, roots map[string]string) (string, error) {
	p = strings.TrimSpace(p)
	for prefix, dir := range roots {
		if p == prefix || strings.HasPrefix(p, prefix+"/") {
			p = dir + strings.TrimPrefix(p, prefix)
		}
	}
	p = fsx.ExpandHome(p)
	if !filepath.IsAbs(p) {
		return "", fmt.Errorf("path %q must be absolute or start with ~, $ICEBATH_HOME, $EXTENSION_DIR, or $EXTENSION_DATA", p)
	}
	return fsx.Resolved(p), nil
}

// granted resolves p and verifies both manifest grants and profile file-access guards.
func (g *Guest) granted(cfg *config.Config, p string, write bool) (string, error) {
	roots := g.roots(cfg)
	target, err := resolve(p, roots)
	if err != nil {
		return "", err
	}
	allowed := []string{"$EXTENSION_DATA"}
	allowed = append(allowed, g.extension.Manifest.Grants.Write...)
	if !write {
		allowed = append(allowed, "$EXTENSION_DIR")
		allowed = append(allowed, g.extension.Manifest.Grants.Read...)
	}
	covered := slices.ContainsFunc(allowed, func(grant string) bool {
		root, err := resolve(grant, roots)
		return err == nil && fsx.Within(target, root)
	})
	kind := "read"
	if write {
		kind = "write"
	}
	if !covered {
		return "", wire.Denied("%s manifest does not grant %s access to %s.", g.extension.Name, kind, p)
	}
	// icebath's own records about extensions, such as their sign-ins and what each registered, stay out of every extension's reach,
	// whatever folder around them its manifest grants. Paths are compared without case or Unicode form on every system, so another
	// spelling of the folder cannot pass on a volume that takes it for the same one, whichever system mounts it.
	if fsx.Within(fsx.FoldAll(target), fsx.FoldAll(fsx.Resolved(filepath.Join(cfg.ProfileDir(g.profile), stateFolderName)))) {
		return "", wire.Denied("%s cannot %s %s: icebath keeps its own records about extensions there.", g.extension.Name, kind, p)
	}
	refusal := g.host.tools.Unreadable(cfg, target)
	if write {
		refusal = g.host.tools.Unprompted(cfg, target)
	}
	if refusal != "" {
		return "", wire.Denied("%s", refusal)
	}
	return target, nil
}

// reaches reports whether host matches any granted hostname or *.suffix wildcard.
func reaches(net []string, host string) bool {
	host = strings.ToLower(host)
	for _, pattern := range net {
		pattern = strings.ToLower(strings.TrimSpace(pattern))
		if pattern == host || pattern == "*" {
			return true
		}
		if suffix, ok := strings.CutPrefix(pattern, "*."); ok && (host == suffix || strings.HasSuffix(host, "."+suffix)) {
			return true
		}
	}
	return false
}

// fetch executes an HTTP request for an extension with SSRF protection, per-hop grant validation, and cross-origin credential stripping.
func (g *Guest) fetch(ctx context.Context, cfg *config.Config, request *protocolv1.Fetch) (*protocolv1.Response, error) {
	if request.GetSignIn() != "" {
		return g.signedFetch(ctx, cfg, request)
	}
	net := g.extension.Manifest.Grants.Net
	allowed := func(u *url.URL) error {
		if u.Scheme != "http" && u.Scheme != "https" {
			return wire.Denied("Extensions only support http and https URLs, not %s.", u.Scheme)
		}
		if !reaches(net, u.Hostname()) {
			return wire.Denied("%s manifest does not grant network access to %s.", g.extension.Name, u.Hostname())
		}
		return nil
	}
	target, err := url.Parse(request.GetUrl())
	if err != nil {
		return nil, err
	}
	if err := allowed(target); err != nil {
		return nil, err
	}
	timeout := httpTimeout
	if limit := request.GetTimeout().AsDuration(); limit > 0 {
		timeout = limit
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	var body io.Reader
	if len(request.GetBody()) > 0 {
		body = bytes.NewReader(request.GetBody())
	}
	req, err := http.NewRequestWithContext(ctx, cmp.Or(strings.ToUpper(request.GetMethod()), http.MethodGet), target.String(), body)
	if err != nil {
		return nil, err
	}
	for name, value := range request.GetHeaders() {
		req.Header.Set(name, value)
	}
	client := web.Client(cfg, timeout, true)
	safe := client.CheckRedirect
	client.CheckRedirect = func(next *http.Request, via []*http.Request) error {
		if err := allowed(next.URL); err != nil {
			return err
		}
		// Run httpx.Redirect before the web client check so cross-origin POST/307 redirects return the redirect response cleanly.
		if err := httpx.Redirect(next, via); err != nil {
			return err
		}
		return safe(next, via)
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	return responded(resp, target)
}

// responded reads resp into the reply an extension receives, up to httpMaxBody.
func responded(resp *http.Response, target *url.URL) (*protocolv1.Response, error) {
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, httpMaxBody+1))
	if err != nil {
		return nil, err
	}
	if len(data) > httpMaxBody {
		return nil, fmt.Errorf("response from %s exceeds the 64 MB limit", target.Host)
	}
	headers := map[string]string{}
	for name, values := range resp.Header {
		headers[name] = strings.Join(values, ", ")
	}
	return &protocolv1.Response{Status: int32(resp.StatusCode), Headers: headers, Body: data}, nil
}
