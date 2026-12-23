package api

import (
	"context"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	apiconfig "github.com/lotekrelay/icebath/v2/internal/api/config"
	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/gateway"
	skillsconfig "github.com/lotekrelay/icebath/v2/internal/skills/config"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	toolsconfig "github.com/lotekrelay/icebath/v2/internal/tools/config"
	providerv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/provider/v1"
)

// catalog mocks the provider listing service for API tests.
type catalog struct {
	refreshed bool
}

func (c *catalog) List(context.Context, *providerv1.ListRequest) (*providerv1.ListResponse, error) {
	return &providerv1.ListResponse{Providers: []*providerv1.Provider{
		{Name: "acme", Spec: "openai", DisplayName: "Acme", Ready: true, Known: true, BaseUrl: "https://acme.example/v1", DefaultModel: "a1",
			State: "Connected", KeyEnv: []string{"ACME_API_KEY"}},
		{Name: "other", Spec: "anthropic", DisplayName: "Other", Known: true, Why: "API key required. Add it in /providers.", State: "Needs a key"},
		{Name: "shy", DisplayName: "Shy", Ready: true, Hidden: true},
	}}, nil
}

func (c *catalog) Models(_ context.Context, request *providerv1.ModelsRequest) (*providerv1.ModelsResponse, error) {
	if request.GetProvider() != "acme" {
		return nil, errors.New("only acme lists models")
	}
	c.refreshed = request.GetRefresh()
	takes := true
	return &providerv1.ModelsResponse{Models: []string{"a1", "a2"}, Details: []*providerv1.Model{
		{Id: "a1", Note: "default", Context: 200000, MaxOutput: 8000, InputPrice: "3", OutputPrice: "15", Efforts: []string{"low", "high"}, Reasoning: &takes},
		{Id: "a2"},
	}}, nil
}

// toolbox registers sample tools for /v1/toolsets tests.
type toolbox struct{}

func (toolbox) Tools() []tools.Def {
	schema := map[string]any{"description": "for the model"}
	run := func(context.Context, *tools.Call) string { return "" }
	return []tools.Def{
		{Name: "write_file", Toolset: "file", Title: "Write", About: "Write a project file", Group: "Files", Schema: schema, Handler: run},
		{Name: "read_file", Toolset: "file", Title: "Read", About: "Read a project file", Schema: schema, Handler: run},
		{Name: "web_search", Toolset: "web", About: "Search the web", Schema: schema, Handler: run, Check: func(*tools.Env) bool { return false },
			Lacks: func(*tools.Env) string { return "Requires a configured web search service" }},
		{Name: "elsewhere", Toolset: "private", Profile: "another", Schema: schema, Handler: run},
	}
}

// lobby mocks gateway platform listings and connections.
type lobby struct {
	apps     []gateway.Platform
	statuses []gateway.Status
	conns    map[string]gateway.Connection
}

func (l *lobby) Platforms(*config.Config) []gateway.Platform { return l.apps }
func (l *lobby) Statuses(string) []gateway.Status            { return l.statuses }
func (l *lobby) Connection(_, name string) (gateway.Connection, error) {
	if conn, ok := l.conns[name]; ok {
		return conn, nil
	}
	return nil, errors.New(name + " is not connected.")
}

// quiet is a gateway connection that does not implement HTTP webhooks.
type quiet struct{}

func (quiet) Send(context.Context, gateway.Chat, gateway.Outgoing) (gateway.Sent, error) {
	return gateway.Sent{}, nil
}
func (quiet) Close() error { return nil }

// hooked records incoming HTTP webhook requests.
type hooked struct {
	quiet
	took []string
}

func (h *hooked) Posted(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("X-Signature") != "signed" {
		http.Error(w, "Invalid signature.", http.StatusForbidden)
		return
	}
	body, _ := io.ReadAll(r.Body)
	h.took = append(h.took, r.Method+" "+r.URL.RequestURI()+" "+string(body))
	io.WriteString(w, "taken")
}

func TestWhatAProfileOffers(t *testing.T) {
	a, cfg, _, at := answering(t)
	a.Register(&answerer{})
	// Verify toolsets listing includes enabled and configuration status per toolset.
	a.tools.Register(toolbox{})
	if err := cfg.Set(toolsconfig.Disabled, []string{"write_file"}); err != nil {
		t.Fatal(err)
	}
	status, _, listed := call(t, http.MethodGet, at+"/v1/toolsets", nil, nil)
	sets, _ := listed["data"].([]any)
	if status != http.StatusOK || listed["object"] != "list" || len(sets) != 2 {
		t.Fatalf("toolsets returned %d %v", status, listed)
	}
	files, web := sets[0].(map[string]any), sets[1].(map[string]any)
	if files["name"] != "file" || files["label"] != "Files" || files["enabled"] != true || files["configured"] != true ||
		strings.Join(texts(files["tools"]), ",") != "read_file,write_file" || files["description"] != "Read a project file. Write a project file" {
		t.Errorf("file toolset = %v", files)
	}
	if detail := files["details"].([]any)[1].(map[string]any); detail["name"] != "write_file" || detail["enabled"] != false || detail["title"] != "Write" {
		t.Errorf("disabled tool detail = %v", detail)
	}
	if web["name"] != "web" || web["enabled"] != true || web["configured"] != false ||
		web["details"].([]any)[0].(map[string]any)["lacks"] != "Requires a configured web search service." {
		t.Errorf("unconfigured toolset = %v", web)
	}
	// Verify skills listing includes categories and enabled status.
	for name, text := range map[string]string{"research/papers": "---\nname: papers\ndescription: Find and read papers.\n---\nSearch first.\n",
		"notes": "---\nname: notes\ndescription: Keep notes.\n---\nWrite it down.\n"} {
		dir := filepath.Join(cfg.ProfileDir("default"), "skills", filepath.FromSlash(name))
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "SKILL.md"), []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := cfg.Set(skillsconfig.Disabled, []string{"notes"}); err != nil {
		t.Fatal(err)
	}
	status, _, listed = call(t, http.MethodGet, at+"/v1/skills", nil, nil)
	told := map[string]map[string]any{}
	for _, skill := range listed["data"].([]any) {
		told[skill.(map[string]any)["name"].(string)] = skill.(map[string]any)
	}
	if status != http.StatusOK || len(told) != 2 || told["papers"]["description"] != "Find and read papers." || told["papers"]["category"] != "research" ||
		told["papers"]["enabled"] != true || told["notes"]["enabled"] != false || told["notes"]["category"] != nil {
		t.Errorf("skills returned %d %v", status, listed)
	}
	// Verify model options listing before and after registering a provider catalog.
	if status, _, told := call(t, http.MethodGet, at+"/api/model/options", nil, nil); status != http.StatusInternalServerError ||
		told["error"].(map[string]any)["code"] != "model_options_failed" {
		t.Errorf("model options without catalog returned %d %v", status, told)
	}
	providers := &catalog{}
	a.Listing(providers)
	status, _, options := call(t, http.MethodGet, at+"/api/model/options?refresh=1", nil, nil)
	rows, _ := options["providers"].([]any)
	if status != http.StatusOK || options["object"] != "icebath.model_options" || options["provider"] != "acme" || options["model"] != "a1" || len(rows) != 2 ||
		!providers.refreshed {
		t.Fatalf("model options returned %d %v", status, options)
	}
	acme, other := rows[0].(map[string]any), rows[1].(map[string]any)
	if acme["slug"] != "acme" || acme["is_current"] != true || acme["authenticated"] != true || acme["total_models"] != float64(2) ||
		strings.Join(texts(acme["models"]), ",") != "a1,a2" || acme["warning"] != nil ||
		acme["capabilities"].(map[string]any)["a1"].(map[string]any)["context"] != float64(200000) ||
		acme["capabilities"].(map[string]any)["a1"].(map[string]any)["reasoning"] != true ||
		acme["pricing"].(map[string]any)["a1"].(map[string]any)["output"] != "15" || acme["notes"].(map[string]any)["a1"] != "default" {
		t.Errorf("ready provider = %v", acme)
	}
	if _, priced := acme["pricing"].(map[string]any)["a2"]; priced {
		t.Errorf("unpriced model a2 has pricing: %v", acme["pricing"])
	}
	if other["slug"] != "other" || other["authenticated"] != false || other["warning"] != "API key required. Add it in /providers." ||
		other["total_models"] != float64(0) || other["source"] != "unconfigured" {
		t.Errorf("unconfigured provider = %v", other)
	}
	if _, _, ready := call(t, http.MethodGet, at+"/api/model/options?include_unconfigured=false", nil, nil); len(ready["providers"].([]any)) != 1 {
		t.Errorf("filtered ready providers = %v", ready)
	}
	// Enabling DirectModels includes provider/model entries in /v1/models.
	listing := func() string {
		_, _, listed := call(t, http.MethodGet, at+"/v1/models", nil, nil)
		var ids []string
		for _, model := range listed["data"].([]any) {
			ids = append(ids, model.(map[string]any)["id"].(string))
		}
		return strings.Join(ids, ",")
	}
	if ids := listing(); ids != "icebath-agent" {
		t.Errorf("models with direct disabled = %q", ids)
	}
	if err := cfg.Set(apiconfig.DirectModels, true); err != nil {
		t.Fatal(err)
	}
	if ids := listing(); ids != "icebath-agent,acme/a1,acme/a2" {
		t.Errorf("models with direct enabled = %q", ids)
	}
	// Verify all expected endpoints appear in capabilities.
	_, _, can := call(t, http.MethodGet, at+"/v1/capabilities", nil, nil)
	for _, name := range []string{"skills", "toolsets", "model_options", "health_detailed", "platform_events_post", "runs", "run_events", "sessions"} {
		if _, ok := can["endpoints"].(map[string]any)[name]; !ok {
			t.Errorf("capabilities missing endpoint %s: %v", name, can["endpoints"])
		}
	}
}

// texts converts a JSON []any slice of strings into []string.
func texts(list any) []string {
	var out []string
	for _, one := range list.([]any) {
		out = append(out, one.(string))
	}
	return out
}

func TestHowThisIcebathStands(t *testing.T) {
	a, _, _, at := answering(t)
	since := time.Date(2026, 3, 1, 9, 0, 0, 0, time.UTC)
	a.apps = &lobby{statuses: []gateway.Status{
		{Platform: gateway.Platform{Name: "telegram", Title: "Telegram"}, Wanted: true, Here: true, State: gateway.Connected, Since: since,
			Identity: gateway.Person{ID: "7", Name: "helper"}},
		{Platform: gateway.Platform{Name: "slack", Title: "Slack"}, Wanted: true, Here: true, State: gateway.Failed, Problem: "The token was refused",
			Next: since.Add(time.Minute)},
		{Platform: gateway.Platform{Name: "line", Title: "LINE"}},
	}}
	status, _, told := call(t, http.MethodGet, at+"/health/detailed", nil, nil)
	apps, _ := told["platforms"].(map[string]any)
	if status != http.StatusOK || told["status"] != "degraded" || told["platform"] != product || told["profile"] != "default" || len(apps) != 3 ||
		told["pid"] != float64(os.Getpid()) || told["active_agents"] != float64(0) {
		t.Fatalf("detailed health returned %d %v", status, told)
	}
	if telegram := apps["telegram"].(map[string]any); telegram["state"] != "connected" || telegram["updated_at"] != "2026-03-01T09:00:00Z" ||
		telegram["identity"].(map[string]any)["name"] != "helper" {
		t.Errorf("connected platform = %v", telegram)
	}
	if slack := apps["slack"].(map[string]any); slack["state"] != "failed" || slack["error_message"] != "The token was refused" ||
		slack["retry_at"] != "2026-03-01T09:01:00Z" {
		t.Errorf("failed platform = %v", slack)
	}
	if problems := told["readiness"].(map[string]any)["problems"].([]any); len(problems) != 1 ||
		problems[0] != "Slack is not connected: The token was refused." {
		t.Errorf("readiness problems = %v", problems)
	}
	if served := apps[Source].(map[string]any)["metrics"].(map[string]any); served["max_runs"] != float64(10) || served["active_runs"] != float64(0) ||
		served["enabled"] != true {
		t.Errorf("API metrics = %v", served)
	}
	// Clear failing platforms and verify status returns ok.
	a.apps = &lobby{}
	if _, _, told := call(t, http.MethodGet, at+"/health/detailed", nil, nil); told["status"] != "ok" {
		t.Errorf("expected ok health with no problems, got %v", told)
	}
}

func TestPostsOfChatApps(t *testing.T) {
	a, _, _, at := answering(t)
	taking := &hooked{}
	a.apps = &lobby{apps: []gateway.Platform{{Name: "google_chat", Title: "Google Chat"}, {Name: "discord", Title: "Discord"}, {Name: "line", Title: "LINE"}},
		conns: map[string]gateway.Connection{"google_chat": taking, "discord": quiet{}}}
	post := func(method, path, body string, signed bool) (int, string) {
		t.Helper()
		request, _ := http.NewRequest(method, at+path, strings.NewReader(body))
		if signed {
			request.Header.Set("X-Signature", "signed")
		}
		response, err := http.DefaultClient.Do(request)
		if err != nil {
			t.Fatal(err)
		}
		defer response.Body.Close()
		said, _ := io.ReadAll(response.Body)
		return response.StatusCode, string(said)
	}
	// Webhook posts match normalized platform names across default and /p/{profile} routes.
	if status, said := post(http.MethodPost, "/api/platforms/googlechat/events?x=1", `{"type":"MESSAGE"}`, true); status != http.StatusOK || said != "taken" {
		t.Fatalf("webhook post returned %d %q", status, said)
	}
	post(http.MethodGet, "/api/platforms/google_chat/events/files/abc/chart.png", "", true)
	post(http.MethodPost, "/p/default/api/platforms/Google-Chat/events", "again", true)
	want := []string{`POST /api/platforms/googlechat/events?x=1 {"type":"MESSAGE"}`, "GET /api/platforms/google_chat/events/files/abc/chart.png ",
		"POST /p/default/api/platforms/Google-Chat/events again"}
	if strings.Join(taking.took, " | ") != strings.Join(want, " | ") {
		t.Errorf("recorded webhook calls = %q", taking.took)
	}
	// Connection validates webhook signatures and unsupported/disconnected/unknown platforms return expected error codes.
	if status, said := post(http.MethodPost, "/api/platforms/googlechat/events", "{}", false); status != http.StatusForbidden || !strings.Contains(said, "signature") {
		t.Errorf("unsigned webhook returned %d %q", status, said)
	}
	for path, code := range map[string]string{"/api/platforms/discord/events": "platform_http_events_unsupported", "/api/platforms/line/events": "platform_unavailable",
		"/api/platforms/nothing/events": "invalid_platform"} {
		status, _, told := call(t, http.MethodPost, at+path, map[string]any{}, nil)
		if status/100 == 2 || told["error"].(map[string]any)["code"] != code {
			t.Errorf("%s returned %d %v, want code %s", path, status, told, code)
		}
	}
}
