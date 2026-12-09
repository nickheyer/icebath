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

	"github.com/nickheyer/icebath/v2/internal/config"
	extensionsconfig "github.com/nickheyer/icebath/v2/internal/extensions/config"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/internal/web"
	"github.com/nickheyer/icebath/v2/pkg/extensionsdk/wire"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	protocolv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/extensions/protocol/v1"
	"github.com/nickheyer/icebath/v2/pkg/httpx"
)

const (
	// httpTimeout limits an extension request that leaves its timeout unset, and httpMaxBody caps the body it may read
	httpTimeout = 30 * time.Second
	httpMaxBody = 64 << 20
	// fileMax caps the size of a file an extension reads, since the answer carries the whole file
	fileMax = 64 << 20
)

// serve answers one extension request under the grants in its manifest
func (g *Guest) serve(ctx context.Context, frame *protocolv1.Frame) (proto.Message, error) {
	cfg := g.host.Config(g.profile)
	if g.fetching.Load() > 0 {
		// The stores are being fetched for the profile and wait on this extension, so they are left out of what it reads
		cfg = cfg.Plain()
	}
	// A request that is part of a load has its own settings, so the load does not wait on the guests found through them
	if loading(ctx) {
		defer g.host.asking(cfg)()
	}
	// aside answers the requests that a trial run or a project extension gets answered another way, and notes which grants each extension
	// uses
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
			// Read back, the reference would be the profile's variable, which the manifest may not grant
			return nil, wire.Denied("Settings stored by %s can't contain ${...}, which would read a profile variable.", m.Name)
		}
		return nil, cfg.Set(key, value)
	case *protocolv1.Frame_GetEnv:
		name := body.GetEnv.GetName()
		if !slices.Contains(m.Readable(), name) {
			return nil, wire.Denied("%s's manifest does not grant access to the variable %s.", m.Name, name)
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
	return nil, wire.Unknown("icebath does not serve that request.")
}

// owned refuses a session that another profile owns, so an extension reaches only its own profile's sessions
func (h *Extensions) owned(ctx context.Context, cfg *config.Config, session string) error {
	found, err := h.sessions.Profile(ctx, cfg, session)
	switch {
	case errors.Is(err, sessions.ErrNotFound):
		return wire.Unknown("There is no session %s.", session)
	case err != nil:
		return err
	case found.Profile() != cfg.Profile():
		return wire.Denied("The session %s belongs to another profile.", session)
	}
	return nil
}

// settingKey returns the config key for one extension setting. A key is refused when any dot-separated part is not a valid name, or
// when its first part is reserved for the host, such as Allowed
func settingKey(extension, key string) (string, error) {
	parts := strings.Split(key, ".")
	if slices.ContainsFunc(parts, func(part string) bool { return !config.Named(part) }) || slices.Contains(extensionsconfig.Reserved, parts[0]) {
		return "", fmt.Errorf("%q is not a valid setting key.", key)
	}
	return extensionsconfig.Of(extension, key), nil
}

// Whether a value holds text with a reference to a variable, ${NAME}, which the settings read as the variable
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

// plain converts a setting value to the form a protocol value takes: a length of time in seconds, a list of text as a list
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

// emit delivers an event to every extension in the profile that subscribes to it, each in its own goroutine, and returns how many it
// went to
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
					log.Warn().Str("extension", guest.extension.Name).Str("event", event).Err(err).Msg("An extension failed on an event")
				}
			})
		}
	}
	return count
}

// read returns the file at the path for an extension and refuses a file larger than fileMax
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
		return nil, fmt.Errorf("%s is larger than the %d MB limit for extension reads.", target, fileMax>>20)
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

// Folders a path may begin with by name
func (g *Guest) roots(cfg *config.Config) map[string]string {
	return map[string]string{"$ICEBATH_HOME": cfg.ProfileDir(g.profile), "$EXTENSION_DIR": g.extension.Dir,
		"$EXTENSION_DATA": g.extension.DataDir(cfg)}
}

// resolve returns the absolute path for a path in a grant or a request, with its folder name and ~ expanded and its links followed
func resolve(p string, roots map[string]string) (string, error) {
	p = strings.TrimSpace(p)
	for prefix, dir := range roots {
		if p == prefix || strings.HasPrefix(p, prefix+"/") {
			p = dir + strings.TrimPrefix(p, prefix)
		}
	}
	p = fsx.ExpandHome(p)
	if !filepath.IsAbs(p) {
		return "", fmt.Errorf("The path %q must be absolute, or start with ~, $ICEBATH_HOME, $EXTENSION_DIR or $EXTENSION_DATA.", p)
	}
	return fsx.Resolved(p), nil
}

// granted returns the path in a request when the grants cover it and the profile's tools guard allows it. Beside what the manifest
// grants, the extension may read its own folder and may read and write its data folder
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
	if !covered {
		kind := "read"
		if write {
			kind = "write"
		}
		return "", wire.Denied("%s's manifest does not grant %s access to %s.", g.extension.Name, kind, p)
	}
	refusal := g.host.tools.Unreadable(cfg, target)
	if write {
		refusal = g.host.tools.Unwritable(cfg, target)
	}
	if refusal != "" {
		return "", wire.Denied("%s", refusal)
	}
	return target, nil
}

// reaches reports whether the grants cover the host, by its name or a *.suffix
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

// fetch makes one HTTP request for an extension through the client that never reaches this machine, its network or a cloud's metadata.
// Every redirect is checked against the hosts its manifest grants, and httpx.Redirect keeps a credential the extension set with the
// origin it set it for
func (g *Guest) fetch(ctx context.Context, cfg *config.Config, request *protocolv1.Fetch) (*protocolv1.Response, error) {
	net := g.extension.Manifest.Grants.Net
	allowed := func(u *url.URL) error {
		if u.Scheme != "http" && u.Scheme != "https" {
			return wire.Denied("Extensions make http and https requests, not %s.", u.Scheme)
		}
		if !reaches(net, u.Hostname()) {
			return wire.Denied("%s's manifest does not grant access to %s.", g.extension.Name, u.Hostname())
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
		// httpx.Redirect runs before the web client's check, so the extension gets the redirect itself when a hop off the origin would
		// send the body again, and never the error the web client gives for that hop
		if err := httpx.Redirect(next, via); err != nil {
			return err
		}
		return safe(next, via)
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, httpMaxBody+1))
	if err != nil {
		return nil, err
	}
	if len(data) > httpMaxBody {
		return nil, fmt.Errorf("The response from %s is larger than 64 MB.", target.Host)
	}
	headers := map[string]string{}
	for name, values := range resp.Header {
		headers[name] = strings.Join(values, ", ")
	}
	return &protocolv1.Response{Status: int32(resp.StatusCode), Headers: headers, Body: data}, nil
}
