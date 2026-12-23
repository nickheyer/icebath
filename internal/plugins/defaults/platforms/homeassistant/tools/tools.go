package tools

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/spf13/cast"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/gateway/wire"
	homeconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/platforms/homeassistant/config"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	"github.com/lotekrelay/icebath/v2/pkg/httpx"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Toolset name for Home Assistant tools.
const toolset = "homeassistant"

// Cache TTLs, request timeout, and response size cap for Home Assistant registries.
const (
	registryKept   = 5 * time.Minute
	registryFailed = time.Minute
	registryLimit  = 20 * time.Second
	registryMost   = 64 << 20
)

// Validation patterns for entity IDs and service/domain names.
var (
	entityID    = lazyRegexp(`^[a-z_][a-z0-9_]*\.[a-z0-9_]+$`)
	serviceName = lazyRegexp(`^[a-z][a-z0-9_]*$`)
)

// lazyRegexp returns an accessor that compiles expr on first use and returns the same regexp on every call.
func lazyRegexp(expr string) func() *regexp.Regexp {
	return sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(expr) })
}

// Domains blocked because their services execute host commands or scripts.
var blocked = []string{"command_line", "hassio", "pyscript", "python_script", "rest_command", "shell_command"}

// Service target keys that bypass entity_id filtering and are rejected when entity restrictions are active.
var indirect = []string{"area_id", "device_id", "floor_id", "label_id"}

// Domains that operate without an entity target, and generic script services.
var (
	entityless = []string{"notify", "persistent_notification"}
	scripting  = []string{"turn_on", "turn_off", "toggle", "reload"}
)

// Hint returned when entity access controls reject a service call.
const listsHint = "Call ha_call_service with explicit entity_id values permitted by Allowed entities and Hidden entities, or " +
	"ask the user to update those settings."

type registrant struct {
	mu sync.Mutex
	// Cached area and device registries keyed by Home Assistant base URL.
	registries map[string]*layout
}

// Cached entity-to-area and entity-to-device mappings.
type layout struct {
	read, failed time.Time
	area, device map[string]string
}

// Register adds the Home Assistant tools to registry.
func Register(registry *tools.Registry) {
	registry.Register(&registrant{registries: map[string]*layout{}})
}

// Resolved Home Assistant client settings; shown preserves unexpanded env references for error messages.
type home struct {
	base, token, shown string
	allow, deny        []string
	most               int
	env                httpx.Env
}

// based validates and normalizes the Home Assistant base URL.
func based(address string) (string, error) {
	base := strings.TrimRight(strings.TrimSpace(address), "/")
	if !strings.HasPrefix(base, "http://") && !strings.HasPrefix(base, "https://") {
		return "", fmt.Errorf("Home Assistant address %s is missing an http:// or https:// scheme. Set Address in /settings home "+
			"assistant to a full URL, such as https://ha.example.com or http://homeassistant.local:8123.", base)
	}
	return base, nil
}

// settled resolves Home Assistant settings from cfg.
func settled(cfg *config.Config) (home, error) {
	used := strings.TrimRight(strings.TrimSpace(cfg.GetString(homeconfig.URL)), "/")
	shown := strings.TrimRight(strings.TrimSpace(cast.ToString(cfg.Written(homeconfig.URL))), "/")
	base, err := based(cfg.GetString(homeconfig.URL))
	if err != nil {
		return home{}, httpx.Said(err, used, shown)
	}
	h := home{base: base, shown: shown, token: strings.TrimSpace(cfg.GetString(homeconfig.Token)),
		most: cfg.GetInt(homeconfig.MaxEntities), env: cfg.Getenv}
	for _, pattern := range cfg.GetStringSlice(homeconfig.AllowEntities) {
		if pattern = strings.TrimSpace(pattern); pattern != "" {
			h.allow = append(h.allow, pattern)
		}
	}
	for _, pattern := range cfg.GetStringSlice(homeconfig.DenyEntities) {
		if pattern = strings.TrimSpace(pattern); pattern != "" {
			h.deny = append(h.deny, pattern)
		}
	}
	return h, nil
}

// shell converts a glob pattern (*, ?, [...]) into an anchored regular expression.
func shell(pattern string) *regexp.Regexp {
	var out strings.Builder
	out.WriteString("^(?s)")
	runes := []rune(pattern)
	for i := 0; i < len(runes); i++ {
		switch r := runes[i]; r {
		case '*':
			out.WriteString(".*")
		case '?':
			out.WriteString(".")
		case '[':
			end := i + 1
			if end < len(runes) && (runes[end] == '!' || runes[end] == ']') {
				end++
			}
			for end < len(runes) && runes[end] != ']' {
				end++
			}
			if end >= len(runes) {
				out.WriteString(`\[`)
				continue
			}
			set := string(runes[i+1 : end])
			if rest, negated := strings.CutPrefix(set, "!"); negated {
				set = "^" + rest
			}
			out.WriteString("[" + strings.ReplaceAll(set, `\`, `\\`) + "]")
			i = end
		default:
			out.WriteString(regexp.QuoteMeta(string(r)))
		}
	}
	out.WriteString("$")
	compiled, err := regexp.Compile(out.String())
	if err != nil {
		return regexp.MustCompile("^" + regexp.QuoteMeta(pattern) + "$")
	}
	return compiled
}

// matches reports whether id matches any pattern directly, as a glob, or as a prefix ending in *, ., or _.
func matches(id string, patterns []string) bool {
	for _, pattern := range patterns {
		if pattern == "" {
			continue
		}
		if id == pattern || shell(pattern).MatchString(id) {
			return true
		}
		if strings.ContainsRune("*._", []rune(pattern)[len([]rune(pattern))-1]) {
			base := strings.TrimRight(pattern, "*._")
			if base != "" && strings.HasPrefix(id, base) && (len(id) == len(base) || strings.ContainsRune("._", rune(id[len(base)]))) {
				return true
			}
		}
	}
	return false
}

// hidden returns the restriction reason if id is blocked by allow/deny rules, or "" if permitted.
func (h home) hidden(id string) string {
	switch {
	case len(h.deny) > 0 && matches(id, h.deny):
		return "excluded by the Hidden entities setting"
	case !matches(id, h.allow):
		return "not in the Allowed entities setting"
	}
	return ""
}

// HTTP error returned by the Home Assistant REST API.
type refused struct {
	status  int
	message string
}

func (r *refused) Error() string { return fmt.Sprintf("HTTP %d: %s", r.status, r.message) }

// call sends an authenticated REST request to Home Assistant and decodes JSON into out.
func (h home) call(ctx context.Context, method, path string, limit time.Duration, payload, out any) error {
	var body io.Reader
	if payload != nil {
		data, err := json.Marshal(payload)
		if err != nil {
			return err
		}
		body = bytes.NewReader(data)
	}
	calling, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	request, err := http.NewRequestWithContext(calling, method, h.base+path, body)
	if err != nil {
		return httpx.Said(err, h.base, h.shown)
	}
	request.Header.Set("Authorization", "Bearer "+h.token)
	request.Header.Set("Content-Type", "application/json")
	response, err := httpx.Client(h.env, limit).Do(request)
	if err != nil {
		return httpx.Said(err, h.base, h.shown)
	}
	defer response.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(response.Body, registryMost))
	if err != nil {
		return err
	}
	if response.StatusCode >= 400 {
		return &refused{status: response.StatusCode, message: strs.Filled(strings.TrimSpace(string(raw)), http.StatusText(response.StatusCode))}
	}
	if out == nil || len(bytes.TrimSpace(raw)) == 0 {
		return nil
	}
	return json.Unmarshal(raw, out)
}

// ids extracts entity IDs from a string, slice, or scalar value.
func ids(value any) map[string]bool {
	out := map[string]bool{}
	var parts []string
	switch given := value.(type) {
	case nil:
		return out
	case string:
		parts = strings.FieldsFunc(given, func(r rune) bool { return r == ',' || unicode.IsSpace(r) })
	case []any:
		for _, each := range given {
			parts = append(parts, strings.TrimSpace(fmt.Sprint(each)))
		}
	default:
		parts = []string{strings.TrimSpace(fmt.Sprint(value))}
	}
	for _, part := range parts {
		if part != "" {
			out[part] = true
		}
	}
	return out
}

// blank reports whether a service parameter value is empty.
func blank(value any) bool {
	switch given := value.(type) {
	case nil:
		return true
	case string:
		return given == ""
	case []any:
		return len(given) == 0
	case map[string]any:
		return len(given) == 0
	}
	return false
}

// targets recursively collects entity IDs and indirect target keys from a service call payload.
func targets(payload map[string]any, entities, others map[string]bool) {
	for key, value := range payload {
		if blank(value) {
			continue
		}
		nested, isObject := value.(map[string]any)
		switch {
		case slices.Contains(indirect, key):
			others[key] = true
		case key == "entity_id" || key == "entities" || key == "snapshot_entities" || strings.HasSuffix(key, "_entity_id") ||
			strings.HasSuffix(key, "_entity_ids"):
			named := value
			if isObject {
				keys := make([]any, 0, len(nested))
				for name := range nested {
					keys = append(keys, name)
				}
				named = keys
			}
			for id := range ids(named) {
				entities[strings.ToLower(id)] = true
			}
		case isObject:
			targets(nested, entities, others)
		}
	}
}

// oversteps returns a policy error if a service call bypasses or violates entity allow/deny settings.
func (h home) oversteps(domain, service string, payload map[string]any) string {
	// A wildcard allowlist with an empty denylist permits all entities.
	if slices.Contains(h.allow, "*") && len(h.deny) == 0 {
		return ""
	}
	called := domain + "." + service
	entities, others := map[string]bool{}, map[string]bool{}
	targets(payload, entities, others)
	if len(others) > 0 {
		names := make([]string, 0, len(others))
		for name := range others {
			names = append(names, name)
		}
		slices.Sort(names)
		return fmt.Sprintf("%s targets by %s, which cannot be checked against Allowed entities and Hidden entities. %s", called,
			strings.Join(names, ", "), listsHint)
	}
	if entities["all"] {
		return fmt.Sprintf("%s with entity_id 'all' would affect every entity, which Allowed entities and Hidden entities do not "+
			"permit. %s", called, listsHint)
	}
	delete(entities, "none")
	if len(entities) == 0 {
		switch {
		case slices.Contains(entityless, domain):
			return ""
		case domain == "script" && !slices.Contains(scripting, service):
			// Calling script.<name> directly targets that script entity.
			entities = map[string]bool{"script." + service: true}
		default:
			return fmt.Sprintf("%s has no entity target and could affect every %s entity while Allowed entities or Hidden entities "+
				"are configured. %s", called, domain, listsHint)
		}
	}
	named := make([]string, 0, len(entities))
	for id := range entities {
		named = append(named, id)
	}
	slices.Sort(named)
	for _, id := range named {
		for _, pattern := range h.deny {
			if matches(id, []string{pattern}) {
				return fmt.Sprintf("%s is excluded by Hidden entities (pattern %s); %s refused. %s", id, pattern, called, listsHint)
			}
		}
		if !matches(id, h.allow) {
			return fmt.Sprintf("%s is not in Allowed entities; %s refused. %s", id, called, listsHint)
		}
	}
	return ""
}

// Home Assistant entity state record.
type entity struct {
	ID         string         `json:"entity_id"`
	State      any            `json:"state"`
	Attributes map[string]any `json:"attributes"`
	Changed    any            `json:"last_changed"`
	Updated    any            `json:"last_updated"`
}

// name returns the entity's friendly_name attribute.
func (e entity) name() string {
	name, _ := e.Attributes["friendly_name"].(string)
	return name
}

// pull fetches area, device, and entity registries over the WebSocket API; admitted is false if auth fails.
func (h home) pull(ctx context.Context) (area, device map[string]string, admitted bool, err error) {
	socket := "ws" + strings.TrimPrefix(h.base, "http") + "/api/websocket"
	conn, err := wire.Dial(ctx, h.env, socket, nil)
	if err != nil {
		// Preserve unexpanded env placeholders in error messages.
		if h.shown != "" && h.shown != h.base {
			return nil, nil, false, fmt.Errorf("Unable to reach Home Assistant WebSocket at %s: %w", h.shown+"/api/websocket",
				httpx.Unaddressed(err))
		}
		return nil, nil, false, err
	}
	defer conn.Close()
	conn.SetReadLimit(registryMost)
	if deadline, ok := ctx.Deadline(); ok {
		conn.SetReadDeadline(deadline)
		conn.SetWriteDeadline(deadline)
	}
	var greeting, answer struct {
		Type    string `json:"type"`
		Message string `json:"message"`
	}
	if err := conn.ReadJSON(&greeting); err != nil {
		return nil, nil, false, err
	}
	if err := conn.WriteJSON(map[string]string{"type": "auth", "access_token": h.token}); err != nil {
		return nil, nil, false, err
	}
	if err := conn.ReadJSON(&answer); err != nil {
		return nil, nil, false, err
	}
	if answer.Type != "auth_ok" {
		return nil, nil, false, nil
	}
	fetch := func(id int, kind string, out any) error {
		if err := conn.WriteJSON(map[string]any{"id": id, "type": kind}); err != nil {
			return err
		}
		for {
			var got struct {
				ID      int             `json:"id"`
				Type    string          `json:"type"`
				Success *bool           `json:"success"`
				Error   json.RawMessage `json:"error"`
				Result  json.RawMessage `json:"result"`
			}
			if err := conn.ReadJSON(&got); err != nil {
				return err
			}
			if got.ID != id || got.Type != "result" {
				continue
			}
			if got.Success != nil && !*got.Success {
				return fmt.Errorf("%s refused: %s", kind, got.Error)
			}
			if len(got.Result) == 0 || string(got.Result) == "null" {
				return nil
			}
			return json.Unmarshal(got.Result, out)
		}
	}
	var areas []struct {
		ID   string `json:"area_id"`
		Name string `json:"name"`
	}
	var devices []struct {
		ID     string `json:"id"`
		Area   string `json:"area_id"`
		Name   string `json:"name"`
		Chosen string `json:"name_by_user"`
	}
	var entities []struct {
		ID     string `json:"entity_id"`
		Area   string `json:"area_id"`
		Device string `json:"device_id"`
	}
	if err := fetch(1, "config/area_registry/list", &areas); err != nil {
		return nil, nil, true, err
	}
	if err := fetch(2, "config/device_registry/list", &devices); err != nil {
		return nil, nil, true, err
	}
	if err := fetch(3, "config/entity_registry/list", &entities); err != nil {
		return nil, nil, true, err
	}
	rooms := map[string]string{}
	for _, one := range areas {
		rooms[one.ID] = one.Name
	}
	area, device = map[string]string{}, map[string]string{}
	for _, one := range entities {
		// Inherit the device's area if the entity has no direct area assignment.
		room, called := one.Area, ""
		for _, each := range devices {
			if each.ID == one.Device && one.Device != "" {
				room, called = strs.Filled(room, each.Area), strs.Filled(each.Chosen, each.Name)
				break
			}
		}
		if name, known := rooms[room]; known && room != "" {
			area[one.ID] = name
		}
		if called != "" {
			device[one.ID] = called
		}
	}
	return area, device, true, nil
}

// rooms returns cached area and device maps, refreshing from the WebSocket API when asked is true and the cache is stale.
func (r *registrant) rooms(ctx context.Context, h home, asked bool) (area, device map[string]string) {
	r.mu.Lock()
	known := r.registries[h.base]
	r.mu.Unlock()
	if known != nil && !known.read.IsZero() && time.Since(known.read) < registryKept {
		return known.area, known.device
	}
	if !asked || known != nil && time.Since(known.failed) < registryFailed {
		return nil, nil
	}
	reading, cancel := context.WithTimeout(ctx, registryLimit)
	area, device, admitted, err := h.pull(reading)
	cancel()
	fresh := &layout{read: time.Now(), area: area, device: device}
	if err != nil || !admitted {
		// Fall back to friendly_name/area attribute matching until the registry fetch succeeds.
		fresh = &layout{failed: time.Now()}
	}
	r.mu.Lock()
	r.registries[h.base] = fresh
	r.mu.Unlock()
	return fresh.area, fresh.device
}

// list queries entity states and applies visibility, filter, and truncation settings.
func (r *registrant) list(ctx context.Context, h home, domain, room, name string, named any, most int) (map[string]any, error) {
	var states []entity
	if err := h.call(ctx, http.MethodGet, "/api/states", 15*time.Second, nil, &states); err != nil {
		return nil, err
	}
	area, device := r.rooms(ctx, h, room != "")
	wanted := ids(named)
	var listed []entity
	for _, one := range states {
		if h.hidden(one.ID) != "" {
			continue
		}
		if len(wanted) > 0 {
			if wanted[one.ID] {
				listed = append(listed, one)
			}
			continue
		}
		if domain != "" && !strings.HasPrefix(one.ID, domain+".") {
			continue
		}
		if room != "" {
			lower := strings.ToLower(room)
			if registered, known := area[one.ID]; known {
				if !strings.Contains(strings.ToLower(registered), lower) {
					continue
				}
			} else {
				inArea, _ := one.Attributes["area"].(string)
				if !strings.Contains(strings.ToLower(one.name()), lower) && !strings.Contains(strings.ToLower(inArea), lower) {
					continue
				}
			}
		}
		if lower := strings.ToLower(name); name != "" && !strings.Contains(strings.ToLower(one.name()), lower) &&
			!strings.Contains(strings.ToLower(one.ID), lower) {
			continue
		}
		listed = append(listed, one)
	}
	if most <= 0 {
		most = h.most
	}
	// Apply the result limit and attach a truncation note for the model when exceeded.
	total := len(listed)
	cut := most > 0 && total > most
	if cut {
		listed = listed[:most]
	}
	entities := make([]any, 0, len(listed))
	for _, one := range listed {
		item := map[string]any{"entity_id": one.ID, "state": one.State, "friendly_name": one.name()}
		if in, known := area[one.ID]; known {
			item["area"] = in
		}
		if of, known := device[one.ID]; known {
			item["device"] = of
		}
		entities = append(entities, item)
	}
	out := map[string]any{"count": len(entities), "entities": entities}
	if cut {
		out["truncated"] = true
		out["truncated_note"] = fmt.Sprintf("Showing first %d of %d matching entities. Refine with domain/area/name filters or an explicit "+
			"entity_ids list, or pass a larger max.", most, total)
	}
	return out, nil
}

// state fetches the full state and attributes for a single entity.
func (h home) state(ctx context.Context, id string) (map[string]any, error) {
	var one entity
	if err := h.call(ctx, http.MethodGet, "/api/states/"+url.PathEscape(id), 10*time.Second, nil, &one); err != nil {
		return nil, err
	}
	attributes := one.Attributes
	if attributes == nil {
		attributes = map[string]any{}
	}
	return map[string]any{"entity_id": one.ID, "state": one.State, "attributes": attributes, "last_changed": one.Changed,
		"last_updated": one.Updated}, nil
}

// act invokes a Home Assistant service and verifies why no entities changed when affected_entities is empty.
func (h home) act(ctx context.Context, domain, service, id string, data map[string]any) (map[string]any, error) {
	payload := map[string]any{}
	for key, value := range data {
		payload[key] = value
	}
	if id != "" {
		payload["entity_id"] = id
	}
	path := "/api/services/" + domain + "/" + service
	var raw json.RawMessage
	if err := h.call(ctx, http.MethodPost, path, 15*time.Second, payload, &raw); err != nil {
		// Retry with ?return_response when the service requires a response payload.
		if !strings.Contains(err.Error(), "requires responses") {
			return nil, err
		}
		if err := h.call(ctx, http.MethodPost, path+"?return_response", 15*time.Second, payload, &raw); err != nil {
			return nil, err
		}
	}
	var changed []entity
	var answered any
	var wrapped struct {
		Changed  []entity `json:"changed_states"`
		Response any      `json:"service_response"`
	}
	if json.Unmarshal(raw, &changed) != nil && json.Unmarshal(raw, &wrapped) == nil {
		changed, answered = wrapped.Changed, wrapped.Response
	}
	affected := make([]any, 0, len(changed))
	for _, one := range changed {
		affected = append(affected, map[string]any{"entity_id": one.ID, "state": one.State})
	}
	called := domain + "." + service
	out := map[string]any{"success": true, "service": called, "affected_entities": affected}
	if answered != nil {
		out["service_response"] = answered
	}
	if id == "" || len(affected) > 0 || answered != nil {
		return out, nil
	}
	out["success"], out["error"] = false, fmt.Sprintf("%s did not affect any entities for %s", called, id)
	var now entity
	if err := h.call(ctx, http.MethodGet, "/api/states/"+url.PathEscape(id), 10*time.Second, nil, &now); err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		switch failed, answeredSo := errors.AsType[*refused](err); {
		case answeredSo && failed.status == http.StatusNotFound:
			out["error"] = fmt.Sprintf("%s did not affect any entities: %s does not exist in Home Assistant. Check the exact entity_id with "+
				"ha_list_entities.", called, id)
		case answeredSo:
			out["error"] = fmt.Sprintf("%s (could not verify %s: HTTP %d)", out["error"], id, failed.status)
		default:
			out["error"] = fmt.Sprintf("%s (could not verify %s: %s)", out["error"], id, err)
		}
		return out, nil
	}
	if actual, _, _ := strings.Cut(now.ID, "."); actual != domain && domain != "homeassistant" {
		out["error"] = fmt.Sprintf("%s did not affect any entities: %s exists but is in the '%s' domain, not '%s'. Service calls only affect "+
			"entities in the same domain. Call %s.%s instead.", called, id, actual, domain, actual, service)
		return out, nil
	}
	delete(out, "error")
	out["success"], out["note"] = true, fmt.Sprintf("%s was already in state '%v', nothing to change.", id, now.State)
	return out, nil
}

// services lists available Home Assistant services, optionally filtered by domain.
func (h home) services(ctx context.Context, domain string) (map[string]any, error) {
	var all []struct {
		Domain   string `json:"domain"`
		Services map[string]struct {
			Description string `json:"description"`
			Fields      map[string]struct {
				Description string `json:"description"`
			} `json:"fields"`
		} `json:"services"`
	}
	if err := h.call(ctx, http.MethodGet, "/api/services", 15*time.Second, nil, &all); err != nil {
		return nil, err
	}
	domains := []any{}
	for _, one := range all {
		if domain != "" && one.Domain != domain {
			continue
		}
		services := map[string]any{}
		for name, service := range one.Services {
			entry := map[string]any{"description": service.Description}
			if len(service.Fields) > 0 {
				fields := map[string]any{}
				for field, about := range service.Fields {
					fields[field] = about.Description
				}
				entry["fields"] = fields
			}
			services[name] = entry
		}
		domains = append(domains, map[string]any{"domain": one.Domain, "services": services})
	}
	return map[string]any{"count": len(domains), "domains": domains}, nil
}

// homeReturns is the shape of a Home Assistant tool result: what Home Assistant answered under result.
func homeReturns() map[string]any {
	return tools.Returned("", []string{"result"}, map[string]any{
		"result": map[string]any{"description": "Home Assistant's answer: entities and their states, services, or what a service call did, " +
			"as it sent it."},
	})
}

// failed formats a JSON error response for the model.
func failed(format string, args ...any) string {
	return tools.JSON(map[string]any{"error": fmt.Sprintf(format, args...)})
}

// result formats a tool result or error as JSON for the model.
func result(value any, err error, failing string) string {
	if err != nil {
		return failed("%s: %s", failing, err)
	}
	return tools.JSON(map[string]any{"result": value})
}

// text extracts a trimmed string argument from call.
func text(call *tools.Call, name string) string {
	value, _ := call.Args[name].(string)
	return strings.TrimSpace(value)
}

// entities handles the ha_list_entities tool.
func (r *registrant) entities(ctx context.Context, call *tools.Call) string {
	h, err := settled(call.Env.Config)
	if err != nil {
		return failed("Failed to list entities: %s", err)
	}
	most := 0
	switch given := call.Args["max"].(type) {
	case float64:
		most = int(given)
	case string:
		number, err := strconv.Atoi(strings.TrimSpace(given))
		if err != nil {
			return failed("Invalid max value: %s (expected a positive integer)", given)
		}
		most = number
	}
	listed, err := r.list(ctx, h, text(call, "domain"), text(call, "area"), text(call, "name"), call.Args["entity_ids"], most)
	return result(listed, err, "Failed to list entities")
}

// state handles the ha_get_state tool.
func (r *registrant) state(ctx context.Context, call *tools.Call) string {
	id, _ := call.Args["entity_id"].(string)
	switch {
	case id == "":
		return failed("Missing required parameter: entity_id")
	case !entityID().MatchString(id):
		return failed("Invalid entity_id format: %s", id)
	}
	h, err := settled(call.Env.Config)
	if err != nil {
		return failed("Failed to get state for %s: %s", id, err)
	}
	if why := h.hidden(id); why != "" {
		return failed("%s is blocked by settings (%s). Use ha_list_entities with a filter to find another entity, or "+
			"ask the user to update those settings.", id, why)
	}
	found, err := h.state(ctx, id)
	return result(found, err, "Failed to get state for "+id)
}

// services handles the ha_list_services tool.
func (r *registrant) services(ctx context.Context, call *tools.Call) string {
	h, err := settled(call.Env.Config)
	if err != nil {
		return failed("Failed to list services: %s", err)
	}
	listed, err := h.services(ctx, text(call, "domain"))
	return result(listed, err, "Failed to list services")
}

// service handles the ha_call_service tool.
func (r *registrant) service(ctx context.Context, call *tools.Call) string {
	domain, _ := call.Args["domain"].(string)
	service, _ := call.Args["service"].(string)
	switch {
	case domain == "" || service == "":
		return failed("Missing required parameters: domain and service")
	case !serviceName().MatchString(domain):
		return failed("Invalid domain format: %q", domain)
	case !serviceName().MatchString(service):
		return failed("Invalid service format: %q", service)
	case slices.Contains(blocked, domain):
		return failed("Service domain '%s' is blocked for security. Blocked domains: %s", domain, strings.Join(blocked, ", "))
	}
	id, _ := call.Args["entity_id"].(string)
	if id != "" && !entityID().MatchString(id) {
		return failed("Invalid entity_id format: %s", id)
	}
	// Accept data as either a JSON object or a JSON-encoded string.
	var data map[string]any
	switch given := call.Args["data"].(type) {
	case nil:
	case string:
		if strings.TrimSpace(given) != "" {
			var parsed any
			if err := json.Unmarshal([]byte(given), &parsed); err != nil {
				return failed("Invalid JSON string in 'data' parameter: %s", err)
			}
			object, ok := parsed.(map[string]any)
			if !ok && parsed != nil {
				return failed("Invalid data parameter: expected a JSON object")
			}
			data = object
		}
	case map[string]any:
		data = given
	default:
		return failed("Invalid data parameter: expected a JSON object")
	}
	h, err := settled(call.Env.Config)
	if err != nil {
		return failed("Failed to call %s.%s: %s", domain, service, err)
	}
	payload := map[string]any{}
	for key, value := range data {
		payload[key] = value
	}
	if id != "" {
		payload["entity_id"] = id
	}
	if why := h.oversteps(domain, service, payload); why != "" {
		return failed("Refused by the settings: %s", why)
	}
	done, err := h.act(ctx, domain, service, id, data)
	return result(done, err, fmt.Sprintf("Failed to call %s.%s", domain, service))
}

func (r *registrant) Tools() []tools.Def {
	offered := func(env *tools.Env) bool {
		return env != nil && env.Config != nil && strings.TrimSpace(env.Config.GetString(homeconfig.Token)) != ""
	}
	def := func(name, title, about, icon, subject string, effect tools.Effect, schema map[string]any, handler tools.Handler) tools.Def {
		return tools.Def{Name: name, Toolset: toolset, Title: title, About: about, Group: "Home Assistant", Icon: icon, Subject: subject,
			Schema: schema, Handler: handler, Returns: homeReturns(), Check: offered, Effect: effect, Unfocused: true,
			Parallel: effect == tools.ReadOnly, Lacks: func(*tools.Env) string { return "Requires a Home Assistant access token." }}
	}
	return []tools.Def{
		def("ha_list_entities", "Home entities", "List Home Assistant entities and their states", tools.IconFind, "area", tools.ReadOnly,
			tools.Schema("List Home Assistant entities. On a large install a bare call can return thousands of entities, so use the filters "+
				"(domain, area, name, entity_ids) to keep the response small and targeted. Each entity includes its area and device when "+
				"known (always after an area query).\nFor a request about a room (\"the kitchen lights\"), filter by `area`, not `name`: a "+
				"device belongs to a room by its Home Assistant area, and its name often does not mention the room. Take everything the "+
				"area filter returns as part of that room, and judge what an entity is by the domain prefix of its entity_id (every "+
				"light.* is a light), not by its name.\nThe settings may cap the entity count per call. When that cap or a 'max' "+
				"parameter limits a result, the response is marked 'truncated' with a note on how to narrow the query or get more.", []string{},
				map[string]any{
					"domain": tools.Property("string", "Entity domain to filter by (e.g. 'light', 'switch', 'climate', 'sensor', "+
						"'binary_sensor', 'cover', 'fan', 'media_player'). The cheapest filter. Combine with area or name for a targeted "+
						"query. Omit to list all entities."),
					"area": tools.Property("string", "Area/room name to filter by (e.g. 'living room', 'kitchen'). Use this, not name, for "+
						"any request about a room. Resolved against the Home Assistant area registry, so an entity is matched even when its "+
						"name does not mention the room. Falls back to matching friendly names when the registry is unreachable. Omit to "+
						"list all."),
					"name": tools.Property("string", "Substring to match against entity friendly names and entity_ids (e.g. 'thermostat', "+
						"'temperature'). Useful when you don't know the domain. Not for rooms: use area, because names rarely mention the "+
						"room."),
					"entity_ids": map[string]any{"type": "array", "items": map[string]any{"type": "string"},
						"description": "Exact list of entity_ids to fetch (e.g. ['climate.office', 'sensor.office_temp']). Returns just these " +
							"entities, ignoring the domain/area/name filters."},
					"max": tools.Property("integer", "Maximum number of entities to return for this call. Overrides the settings cap "+
						"for this one call. Set higher if you genuinely need a larger batch and the query is already well filtered."),
				}), r.entities),
		def("ha_get_state", "Entity state", "Get the full state and attributes of an entity", tools.IconRead, "entity_id", tools.ReadOnly,
			tools.Schema("Get the detailed state of a single Home Assistant entity, including all attributes (brightness, color, "+
				"temperature setpoint, sensor readings, etc.).", []string{"entity_id"}, map[string]any{
				"entity_id": tools.Property("string", "The entity ID to query (e.g. 'light.living_room', 'climate.thermostat', "+
					"'sensor.temperature')."),
			}), r.state),
		def("ha_list_services", "Home services", "List available Home Assistant services", tools.IconFind, "domain", tools.ReadOnly,
			tools.Schema("List available Home Assistant services (actions) for device control. Shows what actions can be performed on each "+
				"device type and what parameters they accept. Use this to discover how to control devices found via ha_list_entities.",
				[]string{}, map[string]any{
					"domain": tools.Property("string", "Filter by domain (e.g. 'light', 'climate', 'switch'). Omit to list services for all "+
						"domains."),
				}), r.services),
		def("ha_call_service", "Home action", "Call a Home Assistant service to control a device", tools.IconServer, "service", tools.Mutates,
			tools.Schema("Call a Home Assistant service to control a device. Use ha_list_services to discover available services and their "+
				"parameters for each domain. Never guess an entity_id: call ha_list_entities first (optionally with a domain filter) and "+
				"use the exact ids it returns. The service domain MUST match the entity's own domain: a light.* entity needs "+
				"light.turn_on, a switch.* entity needs switch.turn_on, an input_boolean.* toggle needs input_boolean.turn_on. Calling "+
				"the wrong domain affects nothing. The error field explains exactly what went wrong (missing entity, wrong domain, or "+
				"already in that state). Follow its suggestion and retry. If the settings restrict entities, target explicit "+
				"entity_ids: calls on restricted entities, or by area/device/label or with no target, are refused.",
				[]string{"domain", "service"}, map[string]any{
					"domain": tools.Property("string", "Service domain (e.g. 'light', 'switch', 'climate', 'cover', 'media_player', 'fan', "+
						"'scene', 'script')."),
					"service": tools.Property("string", "Service name (e.g. 'turn_on', 'turn_off', 'toggle', 'set_temperature', "+
						"'set_hvac_mode', 'open_cover', 'close_cover', 'set_volume_level')."),
					"entity_id": tools.Property("string", "Target entity ID (e.g. 'light.living_room'). Some services (like scene.turn_on) "+
						"may not need this."),
					"data": tools.Property("string", "Additional service data as a JSON string. Examples: "+
						`{"brightness": 255, "color_name": "blue"} for lights, {"temperature": 22, "hvac_mode": "heat"} for climate, `+
						`{"volume_level": 0.5} for media players.`),
				}), r.service),
	}
}
