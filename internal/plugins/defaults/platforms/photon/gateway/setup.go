package gateway

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
	"unicode"

	accessconfig "github.com/nickheyer/icebath/v2/internal/gateway/access/config"
	gatewayconfig "github.com/nickheyer/icebath/v2/internal/gateway/config"
	"github.com/nickheyer/icebath/v2/internal/gateway/wire"
	photonconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/platforms/photon/config"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// OAuth device flow client ID, scope, and default project location.
const (
	clientID = "photon-cli"
	scope    = "openid profile email"
	location = "United States"
)

// Polling duration and interval for checking user opt-in status.
const (
	optInWait  = 5 * time.Minute
	optInEvery = 5 * time.Second
)

// E.164 phone number pattern.
var phone = regexp.MustCompile(`^\+[1-9]\d{6,14}$`)

// project stores persisted Photon project and line configuration.
type project struct {
	// Spectrum project ID, secret, and dashboard project ID.
	ID        string `json:"project_id"`
	Secret    string `json:"project_secret"`
	Dashboard string `json:"dashboard_project_id"`
	// Assigned Photon iMessage line number.
	Line string `json:"line,omitempty"`
}

// enrolment tracks the user's enrolled phone number, assigned line, and admission state.
type enrolment struct {
	Phone    string `json:"phone_number"`
	Line     string `json:"line,omitempty"`
	Admitted string `json:"admitted,omitempty"`
}

// projectFile returns the path to persisted project.json.
func (b *bridge) projectFile() string {
	return filepath.Join(b.link.Folder(), "project.json")
}

// enrolmentFile returns the path to persisted number.json.
func (b *bridge) enrolmentFile() string {
	return filepath.Join(b.link.Folder(), "number.json")
}

// kept loads previously saved project credentials.
func (b *bridge) kept() project {
	var held project
	if raw, err := os.ReadFile(b.projectFile()); err == nil {
		json.Unmarshal(raw, &held)
	}
	return held
}

// enrolled loads previously saved enrolment state.
func (b *bridge) enrolled() enrolment {
	var held enrolment
	if raw, err := os.ReadFile(b.enrolmentFile()); err == nil {
		json.Unmarshal(raw, &held)
	}
	return held
}

// remember persists enrolment state to number.json.
func (b *bridge) remember(held enrolment) {
	data, _ := json.MarshalIndent(held, "", "  ")
	if err := fsx.Write(b.enrolmentFile(), data, 0o600); err != nil {
		b.link.Log().Warn().Err(err).Msg("Failed to save Photon number registration")
	}
}

// dashboard returns the trimmed Photon dashboard base URL.
func (b *bridge) dashboard() string {
	return strings.TrimRight(b.link.Config.GetString(photonconfig.DashboardHost), "/")
}

// spectrum returns the trimmed Photon Spectrum base URL.
func (b *bridge) spectrum() string {
	return strings.TrimRight(b.link.Config.GetString(photonconfig.SpectrumHost), "/")
}

// deviceCode stores the OAuth device-code response from Photon.
type deviceCode struct {
	Device   string `json:"device_code"`
	User     string `json:"user_code"`
	Address  string `json:"verification_uri"`
	Complete string `json:"verification_uri_complete"`
	Expires  int    `json:"expires_in"`
	Interval int    `json:"interval"`
}

// signIn requests a Photon device sign-in code and prompts the user.
func (b *bridge) signIn(ctx context.Context) (deviceCode, error) {
	var code deviceCode
	asking, cancel := context.WithTimeout(ctx, callLimit)
	defer cancel()
	asked := map[string]string{"client_id": clientID, "scope": scope}
	if err := wire.JSON(asking, b.link.Client(0), http.MethodPost, b.dashboard()+"/api/auth/device/code", nil, asked, &code); err != nil {
		return code, errors.New("Failed to request Photon sign-in code: " + strs.Full(err.Error()))
	}
	if code.Device == "" || code.User == "" || code.Address == "" {
		return code, errors.New("Photon returned an incomplete sign-in code. Try again later.")
	}
	b.link.Tell("To set up iMessage, sign in to Photon: open " + strs.Filled(code.Complete, code.Address) + " and enter the code " +
		code.User + ".")
	return code, nil
}

// granted extracts candidate auth tokens from the device-token response body and headers.
func granted(body []byte, header http.Header) []string {
	var told struct {
		Access  string `json:"access_token"`
		Camel   string `json:"accessToken"`
		Session struct {
			Access string `json:"access_token"`
		} `json:"session"`
		Data struct {
			Access string `json:"access_token"`
			Camel  string `json:"accessToken"`
		} `json:"data"`
	}
	json.Unmarshal(body, &told)
	var out []string
	candidates := []string{told.Access, told.Camel, told.Session.Access, told.Data.Access, told.Data.Camel, header.Get("set-auth-token")}
	for _, token := range candidates {
		token = strings.TrimSpace(token)
		if rest, bearer := strings.CutPrefix(strings.ToLower(token), "bearer "); bearer {
			token = strings.TrimSpace(token[len(token)-len(rest):])
		}
		if token != "" && !strs.Set(out...)[token] {
			out = append(out, token)
		}
	}
	return out
}

// token polls Photon until the user completes device-code sign-in and returns a valid dashboard token.
func (b *bridge) token(ctx context.Context, code deviceCode) (string, error) {
	wait := time.Duration(max(code.Interval, 1)) * time.Second
	if code.Interval == 0 {
		wait = 5 * time.Second
	}
	life := time.Duration(code.Expires) * time.Second
	if life <= 0 {
		life = 30 * time.Minute
	}
	client := b.link.Client(0)
	grant, _ := json.Marshal(map[string]string{"grant_type": "urn:ietf:params:oauth:grant-type:device_code", "device_code": code.Device,
		"client_id": clientID})
	for deadline := time.Now().Add(life); time.Now().Before(deadline); {
		if !wire.Sleep(ctx, wait) {
			return "", ctx.Err()
		}
		asking, cancel := context.WithTimeout(ctx, callLimit)
		request, err := http.NewRequestWithContext(asking, http.MethodPost, b.dashboard()+"/api/auth/device/token", bytes.NewReader(grant))
		if err != nil {
			cancel()
			return "", err
		}
		request.Header.Set("Content-Type", "application/json")
		response, err := client.Do(request)
		if err != nil {
			cancel()
			b.link.Log().Warn().Err(err).Msg("Failed polling Photon sign-in status")
			continue
		}
		raw, _ := io.ReadAll(io.LimitReader(response.Body, 1<<20))
		response.Body.Close()
		cancel()
		switch response.StatusCode {
		case http.StatusOK:
			// Accept the first candidate token verified by the dashboard.
			for _, candidate := range granted(raw, response.Header) {
				if b.valid(ctx, candidate) == nil {
					return candidate, nil
				}
			}
			return "", errors.New("Photon sign-in succeeded without a valid dashboard token. Retry to get a new code.")
		case http.StatusTooManyRequests:
			wait += 10 * time.Second
		case http.StatusBadRequest:
			var told struct {
				Error   string `json:"error"`
				Message string `json:"message"`
			}
			json.Unmarshal(raw, &told)
			switch why := strs.Filled(told.Error, told.Message); why {
			case "authorization_pending":
			case "slow_down":
				wait += 5 * time.Second
			case "expired_token":
				return "", errors.New("Photon sign-in code expired. Retry to get a new code.")
			case "access_denied":
				return "", errors.New("Photon sign-in was denied. Retry to get a new code.")
			default:
				return "", errors.New("Photon rejected sign-in: " + strs.Full(strs.Filled(why, string(raw))))
			}
		default:
			b.link.Log().Warn().Int("status", response.StatusCode).Str("answer", strs.Clip(string(raw), 200)).
				Msg("Unexpected response polling Photon sign-in")
		}
	}
	return "", errors.New("Photon sign-in timed out. Retry to get a new code.")
}

// asDashboard sends an authenticated request to the Photon dashboard API.
func (b *bridge) asDashboard(ctx context.Context, token, method, path string, body, out any) error {
	asking, cancel := context.WithTimeout(ctx, callLimit)
	defer cancel()
	return wire.JSON(asking, b.link.Client(0), method, b.dashboard()+path, http.Header{"Authorization": {"Bearer " + token}}, body, out)
}

// valid verifies the token has an active user session and project access.
func (b *bridge) valid(ctx context.Context, token string) error {
	var session struct {
		User map[string]any `json:"user"`
	}
	if err := b.asDashboard(ctx, token, http.MethodGet, "/api/auth/get-session", nil, &session); err != nil {
		return err
	}
	if len(session.User) == 0 {
		return errors.New("Photon dashboard session did not include a user for this token.")
	}
	return b.asDashboard(ctx, token, http.MethodGet, "/api/projects/", nil, nil)
}

// listed extracts an array of objects from a bare or wrapped Photon API response.
func listed(raw json.RawMessage) []map[string]any {
	var bare []map[string]any
	if json.Unmarshal(raw, &bare) == nil {
		return bare
	}
	var wrapped map[string]json.RawMessage
	if json.Unmarshal(raw, &wrapped) != nil {
		return nil
	}
	for _, name := range []string{"data", "projects", "lines", "users", "items", "results"} {
		if held, ok := wrapped[name]; ok {
			if found := listed(held); found != nil {
				return found
			}
		}
	}
	return nil
}

// made extracts a created object or error from a Photon API response.
func made(raw json.RawMessage, names ...string) (map[string]any, error) {
	var whole map[string]any
	if err := json.Unmarshal(raw, &whole); err != nil {
		return nil, errors.New("Unexpected response format from Photon.")
	}
	if failed := word(whole["error"]); failed != "" {
		return nil, errors.New(strs.Full(failed))
	}
	if succeed, ok := whole["succeed"].(bool); ok && !succeed {
		return nil, errors.New(strs.Full(strs.Filled(word(whole["message"]), "No reason given by Photon")))
	}
	for _, name := range names {
		if inner, ok := whole[name].(map[string]any); ok {
			return inner, nil
		}
	}
	return whole, nil
}

// word returns a trimmed string value, or empty if not a string.
func word(value any) string {
	said, _ := value.(string)
	return strings.TrimSpace(said)
}

// setUp completes Photon onboarding by finding or creating the project, regenerating its secret, provisioning an iMessage line,
// and saving project.json.
func (b *bridge) setUp(ctx context.Context, code deviceCode) error {
	token, err := b.token(ctx, code)
	if err != nil {
		return err
	}
	name := strings.TrimSpace(b.link.Config.GetString(photonconfig.ProjectName))
	var raw json.RawMessage
	if err := b.asDashboard(ctx, token, http.MethodGet, "/api/projects", nil, &raw); err != nil {
		return errors.New("Failed to list Photon projects: " + strs.Full(err.Error()))
	}
	var found map[string]any
	for _, one := range listed(raw) {
		if strings.EqualFold(word(one["name"]), name) {
			found = one
			break
		}
	}
	if found == nil {
		asked := map[string]any{"name": name, "location": location, "template": false, "observability": false}
		if err := b.asDashboard(ctx, token, http.MethodPost, "/api/projects", asked, &raw); err != nil {
			return errors.New("Failed to create Photon project: " + strs.Full(err.Error()))
		}
		if found, err = made(raw, "data"); err != nil {
			return errors.New("Failed to create Photon project: " + err.Error())
		}
	}
	held := project{Dashboard: word(found["id"]), ID: strs.Filled(word(found["spectrumProjectId"]), word(found["id"]))}
	if held.Dashboard == "" {
		return errors.New("Photon created a project without an ID. Try again, or configure Project and Project secret manually.")
	}
	var secret struct {
		Secret string `json:"projectSecret"`
		Data   struct {
			Secret string `json:"projectSecret"`
		} `json:"data"`
	}
	err = b.asDashboard(ctx, token, http.MethodPost, "/api/projects/"+held.Dashboard+"/regenerate-secret", map[string]any{}, &secret)
	if err != nil {
		return errors.New("Failed to generate Photon project secret: " + strs.Full(err.Error()))
	}
	if held.Secret = strs.Filled(secret.Secret, secret.Data.Secret); held.Secret == "" {
		return errors.New("Photon returned an empty project secret. Try again, or configure Project and Project secret manually.")
	}
	// Look up or provision the project's iMessage line.
	line := func() string {
		if b.asDashboard(ctx, token, http.MethodGet, "/api/projects/"+held.Dashboard+"/lines", nil, &raw) != nil {
			return ""
		}
		for _, one := range listed(raw) {
			if strings.EqualFold(word(one["platform"]), "imessage") {
				return strs.Filled(word(one["phoneNumber"]), word(one["number"]), word(one["address"]), "pending")
			}
		}
		return ""
	}
	if held.Line = line(); held.Line == "" {
		added := map[string]string{"platform": "imessage"}
		if err := b.asDashboard(ctx, token, http.MethodPost, "/api/projects/"+held.Dashboard+"/lines", added, nil); err != nil {
			b.link.Log().Warn().Err(err).Msg("Failed to add iMessage line to Photon project. Add a line in the Photon dashboard.")
		}
		held.Line = line()
	}
	if held.Line == "pending" {
		held.Line = ""
	}
	data, _ := json.MarshalIndent(held, "", "  ")
	if err := fsx.Write(b.projectFile(), data, 0o600); err != nil {
		return errors.New("Failed to save Photon project.json: " + strs.Full(err.Error()))
	}
	b.mu.Lock()
	b.project, b.secret, b.line = held.ID, held.Secret, strs.Filled(held.Line, b.line)
	b.mu.Unlock()
	b.link.Tell("")
	b.link.Log().Info().Str("project", held.Dashboard).Str("line", held.Line).Msg("Photon project configured")
	return nil
}

// digits normalizes a phone number to + and digits.
func digits(number string) string {
	return strings.Map(func(r rune) rune {
		if r == '+' || unicode.IsDigit(r) {
			return r
		}
		return -1
	}, number)
}

// optedIn reports whether the Spectrum user entry has opted in.
func optedIn(user map[string]any) bool {
	meta, _ := user["meta"].(map[string]any)
	in, _ := meta["opt_in"].(bool)
	return in
}

// routable returns the matching user entry for number, preferring an opted-in entry.
func routable(users []map[string]any, number string) map[string]any {
	var found map[string]any
	for _, user := range users {
		if digits(word(user["phoneNumber"])) != digits(number) {
			continue
		}
		if optedIn(user) {
			return user
		}
		if found == nil {
			found = user
		}
	}
	return found
}

// admit adds the configured phone number to allow_from and home chat defaults once per number when unset.
func (b *bridge) admit() {
	cfg := b.link.Config
	number := strings.TrimSpace(cfg.GetString(photonconfig.Phone))
	held := b.enrolled()
	if !phone.MatchString(number) || held.Admitted == number {
		return
	}
	allowed := accessconfig.Of(photonconfig.Key, accessconfig.AllowFrom)
	if len(cfg.GetStringSlice(allowed)) == 0 && !cfg.GetBool(accessconfig.Of(photonconfig.Key, accessconfig.AllowEveryone)) {
		if err := cfg.Set(allowed, []string{number}); err != nil {
			b.link.Log().Warn().Err(err).Msg("Failed to add phone number to Photon allow_from")
			return
		}
		b.link.Log().Info().Str("number", b.link.Hashed(number)).Msg("Allowed phone number on Photon iMessage")
	}
	if home := gatewayconfig.Home(photonconfig.Name); strings.TrimSpace(cfg.GetString(home)) == "" {
		if err := cfg.Set(home, number); err != nil {
			b.link.Log().Warn().Err(err).Msg("Failed to set default Photon home chat")
			return
		}
		b.link.Log().Info().Str("number", b.link.Hashed(number)).Msg("Set default Photon home chat")
	}
	held.Admitted = number
	b.remember(held)
}

// users calls the Spectrum project users API using Basic auth.
func (b *bridge) users(ctx context.Context, method string, body, out any) error {
	asking, cancel := context.WithTimeout(ctx, callLimit)
	defer cancel()
	header := http.Header{"Authorization": {"Basic " + base64.StdEncoding.EncodeToString([]byte(b.project+":"+b.secret))}}
	return wire.JSON(asking, b.link.Client(0), method, b.spectrum()+"/projects/"+b.project+"/users/", header, body, out)
}

// user looks up the Spectrum user record for number.
func (b *bridge) user(ctx context.Context, number string) (map[string]any, error) {
	var raw json.RawMessage
	if err := b.users(ctx, http.MethodGet, nil, &raw); err != nil {
		return nil, err
	}
	return routable(listed(raw), number), nil
}

// register creates a shared Spectrum user entry for number.
func (b *bridge) register(ctx context.Context, number string) (map[string]any, error) {
	cfg := b.link.Config
	body := map[string]string{"type": "shared", "phoneNumber": number}
	fields := map[string]string{"firstName": photonconfig.FirstName, "lastName": photonconfig.LastName, "email": photonconfig.Email}
	for field, key := range fields {
		if value := strings.TrimSpace(cfg.GetString(key)); value != "" {
			body[field] = value
		}
	}
	var raw json.RawMessage
	if err := b.users(ctx, http.MethodPost, body, &raw); err != nil {
		return nil, err
	}
	return made(raw, "user", "data")
}

// enrol registers the configured phone number with Spectrum and prompts the user to text the assigned line until opted in.
func (b *bridge) enrol(ctx context.Context) {
	number := strings.TrimSpace(b.link.Config.GetString(photonconfig.Phone))
	if number == "" {
		return
	}
	if !phone.MatchString(number) {
		b.link.Log().Warn().Msg("Configured phone number must be E.164 with country code (e.g. +15551234567), skipping Photon registration")
		return
	}
	user, err := b.user(ctx, number)
	if err == nil && user == nil {
		user, err = b.register(ctx, number)
	}
	if err != nil {
		if ctx.Err() == nil {
			b.link.Log().Warn().Err(err).Msg("Failed to register phone number with Photon")
		}
		return
	}
	held := b.enrolled()
	b.mu.Lock()
	held.Phone, held.Line = number, strs.Filled(word(user["assignedPhoneNumber"]), held.Line, b.line)
	b.line = held.Line
	b.mu.Unlock()
	b.remember(held)
	if optedIn(user) {
		return
	}
	b.mu.Lock()
	b.invited = true
	b.mu.Unlock()
	if held.Line == "" {
		b.link.Tell("To use iMessage, text the assigned Photon line once from " + number + " (shown in the Photon dashboard).")
	} else {
		b.link.Tell("To use iMessage, text " + held.Line + " once from " + number + " to opt in.")
	}
	// Poll until the user opts in or sends a message.
	for deadline := time.Now().Add(optInWait); time.Now().Before(deadline); {
		if !wire.Sleep(ctx, optInEvery) {
			return
		}
		b.mu.Lock()
		invited := b.invited
		b.mu.Unlock()
		if !invited {
			return
		}
		user, err := b.user(ctx, number)
		if err != nil {
			b.link.Log().Debug().Err(err).Msg("Failed polling Photon opt-in status")
			continue
		}
		if optedIn(user) {
			b.mu.Lock()
			b.invited = false
			b.mu.Unlock()
			b.link.Tell("")
			b.link.Log().Info().Str("number", b.link.Hashed(number)).Msg("Photon opt-in confirmed")
			return
		}
	}
}
