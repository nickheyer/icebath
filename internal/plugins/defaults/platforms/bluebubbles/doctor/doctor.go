package doctor

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/doctor"
	accessconfig "github.com/lotekrelay/icebath/v2/internal/gateway/access/config"
	gatewayconfig "github.com/lotekrelay/icebath/v2/internal/gateway/config"
	bluebubblesconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/platforms/bluebubbles/config"
	"github.com/lotekrelay/icebath/v2/pkg/httpx"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// checkLimit bounds each request to the BlueBubbles server.
const checkLimit = 15 * time.Second

// Register adds the iMessage guided setup checks: the server address and password, the Private API helper, the allowlist, the home
// channel, and the webhook the server posts to.
func Register(registry *doctor.Registry) {
	registry.Register(doctor.Checks{
		{Name: "bluebubbles.setup", Title: "iMessage setup", Area: doctor.AreaChats, Order: 50, Reach: doctor.Local, Run: setup},
		{Name: "bluebubbles.server", Title: "iMessage server", Area: doctor.AreaChats, Order: 51, Reach: doctor.Online, Run: server},
	})
}

// wanted reports whether iMessage is enabled or partly configured.
func wanted(cfg *config.Config) bool {
	return cfg.GetBool(gatewayconfig.Enabled(bluebubblesconfig.Name)) || strings.TrimSpace(cfg.GetString(bluebubblesconfig.ServerURL)) != ""
}

// setup checks the settings a first configuration needs.
func setup(_ context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	if !wanted(cfg) {
		return nil, nil
	}
	var out []doctor.Finding
	if strings.TrimSpace(cfg.GetString(bluebubblesconfig.ServerURL)) == "" {
		out = append(out, doctor.Finding{Status: doctor.Fail, Key: "server", Text: "iMessage server address is not set",
			Fix: "Install BlueBubbles Server 1.0 or later on a Mac from https://bluebubbles.app, then copy the Server URL from its Settings " +
				"> API page into Server under /settings imessage."})
	}
	if strings.TrimSpace(cfg.GetString(bluebubblesconfig.Password)) == "" {
		out = append(out, doctor.Finding{Status: doctor.Fail, Key: "password", Text: "iMessage server password is not set",
			Fix: "Copy the password from BlueBubbles Server > Settings > API into Password under /settings imessage."})
	}
	allowed := cfg.GetStringSlice(accessconfig.Of(bluebubblesconfig.Key, accessconfig.AllowFrom))
	if len(allowed) == 0 && !cfg.GetBool(accessconfig.Of(bluebubblesconfig.Key, accessconfig.AllowEveryone)) &&
		!cfg.GetBool(accessconfig.AllowAll) {
		out = append(out, doctor.Finding{Status: doctor.Warn, Key: "allowlist", Text: "No one is allowed to message the iMessage bot",
			Fix: "List iMessage addresses, an email such as user@icloud.com or a phone number such as +15551234567, under Allowed users in " +
				"/settings imessage."})
	}
	if strings.TrimSpace(cfg.GetString(gatewayconfig.Home(bluebubblesconfig.Name))) == "" {
		out = append(out, doctor.Finding{Status: doctor.Note, Key: "home", Text: "iMessage has no home channel",
			Fix: "Scheduled jobs and notifications need a home channel. Send /sethome in your iMessage chat with the bot to set it."})
	}
	if strings.TrimSpace(cfg.GetString(bluebubblesconfig.WebhookListen)) == "" && strings.TrimSpace(cfg.GetString(bluebubblesconfig.WebhookURL)) == "" {
		out = append(out, doctor.Finding{Status: doctor.Warn, Key: "webhook", Text: "iMessage has no webhook address",
			Fix: "Set Webhook listener in /settings imessage, or enable Webhooks so the shared webhook listener receives iMessage events."})
	}
	if len(out) == 0 {
		out = append(out, doctor.Finding{Status: doctor.Good, Text: "iMessage settings look complete"})
	}
	return out, nil
}

// envelope is the BlueBubbles API response wrapper.
type envelope struct {
	Status  int             `json:"status"`
	Message string          `json:"message"`
	Data    json.RawMessage `json:"data"`
}

// get calls the BlueBubbles API with the password and decodes its data field into out.
func get(ctx context.Context, cfg *config.Config, path string, out any) (int, error) {
	base := strings.TrimRight(strings.TrimSpace(cfg.GetString(bluebubblesconfig.ServerURL)), "/")
	if !strings.HasPrefix(strings.ToLower(base), "http://") && !strings.HasPrefix(strings.ToLower(base), "https://") {
		base = "http://" + base
	}
	ctx, cancel := context.WithTimeout(ctx, checkLimit)
	defer cancel()
	address := base + path + "?" + url.Values{"password": {cfg.GetString(bluebubblesconfig.Password)}}.Encode()
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, address, nil)
	if err != nil {
		return 0, fmt.Errorf("the server address is invalid: %s", httpx.Unaddressed(err).Error())
	}
	response, err := httpx.Client(cfg.Getenv, checkLimit).Do(request)
	if err != nil {
		return 0, fmt.Errorf("the server could not be reached: %s", httpx.Unaddressed(err).Error())
	}
	defer response.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(response.Body, 1<<20))
	var got envelope
	json.Unmarshal(body, &got)
	if response.StatusCode >= 300 {
		return response.StatusCode, fmt.Errorf("the server answered HTTP %d: %s", response.StatusCode,
			strs.Filled(strs.Line(got.Message), http.StatusText(response.StatusCode)))
	}
	if out != nil && len(got.Data) > 0 {
		return response.StatusCode, json.Unmarshal(got.Data, out)
	}
	return response.StatusCode, nil
}

// server checks that the BlueBubbles server answers with this password, whether the Private API helper is connected, and whether the
// server has a webhook registered.
func server(ctx context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	if !wanted(cfg) || strings.TrimSpace(cfg.GetString(bluebubblesconfig.ServerURL)) == "" ||
		strings.TrimSpace(cfg.GetString(bluebubblesconfig.Password)) == "" {
		return nil, nil
	}
	var info struct {
		Version string `json:"server_version"`
		OS      string `json:"os_version"`
		Private bool   `json:"private_api"`
		Helper  *bool  `json:"helper_connected"`
	}
	status, err := get(ctx, cfg, "/api/v1/server/info", &info)
	switch {
	case status == http.StatusUnauthorized:
		return []doctor.Finding{{Status: doctor.Fail, Text: "The iMessage server rejected the password",
			Fix: "Re-enter the password from BlueBubbles Server > Settings > API under /settings imessage."}}, nil
	case err != nil:
		return []doctor.Finding{{Status: doctor.Fail, Text: "The iMessage server did not answer", Detail: strs.Line(err.Error()),
			Fix: "Check that BlueBubbles Server is running on the Mac and that Server in /settings imessage is reachable from here."}}, nil
	}
	shown := strings.TrimSpace("BlueBubbles " + info.Version)
	if info.OS != "" {
		shown += ", macOS " + info.OS
	}
	out := []doctor.Finding{{Status: doctor.Good, Text: "The iMessage server answers with this password", Detail: shown}}
	if !info.Private || info.Helper != nil && !*info.Helper {
		out = append(out, doctor.Finding{Status: doctor.Note, Key: "private", Text: "The BlueBubbles Private API helper is not connected",
			Fix: "Typing indicators, read receipts, tapbacks, edits and unsends need the Private API helper. Basic messaging works without " +
				"it. Install it from https://docs.bluebubbles.app/helper-bundle/installation."})
	}
	var hooks []struct {
		URL string `json:"url"`
	}
	if _, err := get(ctx, cfg, "/api/v1/webhook", &hooks); err == nil && len(hooks) == 0 {
		out = append(out, doctor.Finding{Status: doctor.Note, Key: "webhook", Text: "The iMessage server has no webhook registered yet",
			Fix: "Start the chat apps with iMessage enabled. The app registers its webhook with the server when it connects."})
	}
	return out, nil
}
