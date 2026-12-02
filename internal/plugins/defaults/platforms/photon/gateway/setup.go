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

// What icebath signs in to Photon as, and what it asks leave for
const (
	clientID = "photon-cli"
	scope    = "openid profile email"
	location = "United States"
)

// How long Photon is asked whether the person's first text reached the line, and how often
const (
	optInWait  = 5 * time.Minute
	optInEvery = 5 * time.Second
)

// A phone number with its country code
var phone = regexp.MustCompile(`^\+[1-9]\d{6,14}$`)

// A project made for the profile, as it is kept in the profile's folder
type project struct {
	// The id Photon's messaging service knows the project by, its secret, and the id its dashboard knows it by
	ID        string `json:"project_id"`
	Secret    string `json:"project_secret"`
	Dashboard string `json:"dashboard_project_id"`
	// The number of the line people text, once Photon gave one
	Line string `json:"line,omitempty"`
}

// What Photon was told of the person's own number, as it is kept in the profile's folder: the number, the line Photon gave it to text,
// and the number that was let in to write to the agent
type enrolment struct {
	Phone    string `json:"phone_number"`
	Line     string `json:"line,omitempty"`
	Admitted string `json:"admitted,omitempty"`
}

// File the project made for the profile is kept in
func (b *bridge) projectFile() string {
	return filepath.Join(b.link.Folder(), "project.json")
}

// File what Photon was told of the person's own number is kept in
func (b *bridge) enrolmentFile() string {
	return filepath.Join(b.link.Folder(), "number.json")
}

// The project that was made for the profile before
func (b *bridge) kept() project {
	var held project
	if raw, err := os.ReadFile(b.projectFile()); err == nil {
		json.Unmarshal(raw, &held)
	}
	return held
}

// What Photon was told of the person's own number before
func (b *bridge) enrolled() enrolment {
	var held enrolment
	if raw, err := os.ReadFile(b.enrolmentFile()); err == nil {
		json.Unmarshal(raw, &held)
	}
	return held
}

// Keeps what Photon was told of the person's own number
func (b *bridge) remember(held enrolment) {
	data, _ := json.MarshalIndent(held, "", "  ")
	if err := fsx.Write(b.enrolmentFile(), data, 0o600); err != nil {
		b.link.Log().Warn().Err(err).Msg("What Photon was told of your number could not be kept")
	}
}

// Address of Photon's dashboard
func (b *bridge) dashboard() string {
	return strings.TrimRight(strs.Filled(b.link.Config.GetString(photonconfig.DashboardHost), photonconfig.DefaultDashboardHost), "/")
}

// Address of Photon's messaging service
func (b *bridge) spectrum() string {
	return strings.TrimRight(strs.Filled(b.link.Config.GetString(photonconfig.SpectrumHost), photonconfig.DefaultSpectrumHost), "/")
}

// What Photon hands out for signing in on another screen
type deviceCode struct {
	Device   string `json:"device_code"`
	User     string `json:"user_code"`
	Address  string `json:"verification_uri"`
	Complete string `json:"verification_uri_complete"`
	Expires  int    `json:"expires_in"`
	Interval int    `json:"interval"`
}

// Asks Photon for a code to sign in with and tells the person where to enter it
func (b *bridge) signIn(ctx context.Context) (deviceCode, error) {
	var code deviceCode
	asking, cancel := context.WithTimeout(ctx, callLimit)
	defer cancel()
	asked := map[string]string{"client_id": clientID, "scope": scope}
	if err := wire.JSON(asking, b.link.Client(0), http.MethodPost, b.dashboard()+"/api/auth/device/code", nil, asked, &code); err != nil {
		return code, errors.New("Photon could not be asked for a code to sign in with. " + strs.Full(err.Error()))
	}
	if code.Device == "" || code.User == "" || code.Address == "" {
		return code, errors.New("Photon gave no code to sign in with. Try again in a while.")
	}
	b.link.Tell("To set up iMessage, sign in to Photon: open " + strs.Filled(code.Complete, code.Address) + " and enter the code " +
		code.User + ".")
	return code, nil
}

// The token a sign-in answered with, wherever Photon put it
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

// Waits until the person signed in and gives the token Photon's dashboard takes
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
			b.link.Log().Warn().Err(err).Msg("Photon could not be asked whether you signed in")
			continue
		}
		raw, _ := io.ReadAll(io.LimitReader(response.Body, 1<<20))
		response.Body.Close()
		cancel()
		switch response.StatusCode {
		case http.StatusOK:
			// The token comes in the answer or in a header of it, and the first one the dashboard takes is the one
			for _, candidate := range granted(raw, response.Header) {
				if b.valid(ctx, candidate) == nil {
					return candidate, nil
				}
			}
			return "", errors.New("Photon signed you in and gave no token its dashboard takes. A new code comes with the next try.")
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
				return "", errors.New("The code to sign in to Photon ran out. A new one comes with the next try.")
			case "access_denied":
				return "", errors.New("The sign-in to Photon was turned down. A new code comes with the next try.")
			default:
				return "", errors.New("Photon would not sign you in. " + strs.Full(strs.Filled(why, strs.Clip(string(raw), 200))))
			}
		default:
			b.link.Log().Warn().Int("status", response.StatusCode).Str("answer", strs.Clip(string(raw), 200)).
				Msg("Photon gave an answer it does not tell of to the question whether you signed in")
		}
	}
	return "", errors.New("Nobody signed in to Photon in time. A new code comes with the next try.")
}

// Calls Photon's dashboard as the person who signed in
func (b *bridge) asDashboard(ctx context.Context, token, method, path string, body, out any) error {
	asking, cancel := context.WithTimeout(ctx, callLimit)
	defer cancel()
	return wire.JSON(asking, b.link.Client(0), method, b.dashboard()+path, http.Header{"Authorization": {"Bearer " + token}}, body, out)
}

// Whether the dashboard takes the token: it names a person, and that person's projects can be listed
func (b *bridge) valid(ctx context.Context, token string) error {
	var session struct {
		User map[string]any `json:"user"`
	}
	if err := b.asDashboard(ctx, token, http.MethodGet, "/api/auth/get-session", nil, &session); err != nil {
		return err
	}
	if len(session.User) == 0 {
		return errors.New("The dashboard knows nobody by the token.")
	}
	return b.asDashboard(ctx, token, http.MethodGet, "/api/projects/", nil, nil)
}

// A list as Photon answers one: bare, or under a name such as data, projects, lines or users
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

// What Photon made, or the reason it gave for making nothing: the thing under one of the names given, else the whole answer
func made(raw json.RawMessage, names ...string) (map[string]any, error) {
	var whole map[string]any
	if err := json.Unmarshal(raw, &whole); err != nil {
		return nil, errors.New("Photon answered with something other than what it made.")
	}
	if failed := word(whole["error"]); failed != "" {
		return nil, errors.New(strs.Full(failed))
	}
	if succeed, ok := whole["succeed"].(bool); ok && !succeed {
		return nil, errors.New(strs.Full(strs.Filled(word(whole["message"]), "Photon gave no reason")))
	}
	for _, name := range names {
		if inner, ok := whole[name].(map[string]any); ok {
			return inner, nil
		}
	}
	return whole, nil
}

// Text a value of an answer of Photon's holds, trimmed, empty for one that is no text
func word(value any) string {
	said, _ := value.(string)
	return strings.TrimSpace(said)
}

// Finishes the sign-in: once the person signed in, the profile's project is found by its name or made, given a new secret and an
// iMessage line, and kept in the profile's folder
func (b *bridge) setUp(ctx context.Context, code deviceCode) error {
	token, err := b.token(ctx, code)
	if err != nil {
		return err
	}
	name := strs.Filled(strings.TrimSpace(b.link.Config.GetString(photonconfig.ProjectName)), photonconfig.DefaultProjectName)
	var raw json.RawMessage
	if err := b.asDashboard(ctx, token, http.MethodGet, "/api/projects", nil, &raw); err != nil {
		return errors.New("Photon would not list your projects. " + strs.Full(err.Error()))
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
			return errors.New("Photon would not make a project. " + strs.Full(err.Error()))
		}
		if found, err = made(raw, "data"); err != nil {
			return errors.New("Photon would not make a project. " + err.Error())
		}
	}
	held := project{Dashboard: word(found["id"]), ID: strs.Filled(word(found["spectrumProjectId"]), word(found["id"]))}
	if held.Dashboard == "" {
		return errors.New("Photon made a project and did not say which. Try again, or set the project and its secret yourself.")
	}
	var secret struct {
		Secret string `json:"projectSecret"`
		Data   struct {
			Secret string `json:"projectSecret"`
		} `json:"data"`
	}
	err = b.asDashboard(ctx, token, http.MethodPost, "/api/projects/"+held.Dashboard+"/regenerate-secret", map[string]any{}, &secret)
	if err != nil {
		return errors.New("Photon would not give the project a secret. " + strs.Full(err.Error()))
	}
	if held.Secret = strs.Filled(secret.Secret, secret.Data.Secret); held.Secret == "" {
		return errors.New("Photon gave the project no secret. Try again, or set the project and its secret yourself.")
	}
	// The line people text: the project's iMessage line, added when it has none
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
			b.link.Log().Warn().Err(err).Msg("Photon gave the project no iMessage line, so add one in its dashboard")
		}
		held.Line = line()
	}
	if held.Line == "pending" {
		held.Line = ""
	}
	data, _ := json.MarshalIndent(held, "", "  ")
	if err := fsx.Write(b.projectFile(), data, 0o600); err != nil {
		return errors.New("The Photon project could not be kept in the profile's folder. " + strs.Full(err.Error()))
	}
	b.mu.Lock()
	b.project, b.secret, b.line = held.ID, held.Secret, strs.Filled(held.Line, b.line)
	b.mu.Unlock()
	b.link.Tell("")
	b.link.Log().Info().Str("project", held.Dashboard).Str("line", held.Line).Msg("The Photon project is set up")
	return nil
}

// A phone number as Photon compares them: its plus sign and its digits alone
func digits(number string) string {
	return strings.Map(func(r rune) rune {
		if r == '+' || unicode.IsDigit(r) {
			return r
		}
		return -1
	}, number)
}

// Whether the person texted the line from the number of the row, after which Photon passes on what they write
func optedIn(user map[string]any) bool {
	meta, _ := user["meta"].(map[string]any)
	in, _ := meta["opt_in"].(bool)
	return in
}

// The row of Photon's users that decides how the number is reached, one that texted the line winning over the rest; nil when Photon has
// none for it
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

// Lets the person's own number write to the agent and makes it the chat results go to, once for each number and only where the profile
// lets nobody in on iMessage and names no such chat yet, as a person who names their number to Photon means to text the agent from it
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
			b.link.Log().Warn().Err(err).Msg("Your number could not be let in to write to the agent")
			return
		}
		b.link.Log().Info().Str("number", number).Msg("Your number may write to the agent over iMessage")
	}
	if home := gatewayconfig.Home(photonconfig.Name); strings.TrimSpace(cfg.GetString(home)) == "" {
		if err := cfg.Set(home, number); err != nil {
			b.link.Log().Warn().Err(err).Msg("Your number could not be made the chat results go to")
			return
		}
		b.link.Log().Info().Str("number", number).Msg("Results that go to iMessage go to your number")
	}
	held.Admitted = number
	b.remember(held)
}

// Calls Photon's messaging service about the project's users, as the project
func (b *bridge) users(ctx context.Context, method string, body, out any) error {
	asking, cancel := context.WithTimeout(ctx, callLimit)
	defer cancel()
	header := http.Header{"Authorization": {"Basic " + base64.StdEncoding.EncodeToString([]byte(b.project+":"+b.secret))}}
	return wire.JSON(asking, b.link.Client(0), method, b.spectrum()+"/projects/"+b.project+"/users/", header, body, out)
}

// The row of Photon's users that decides how the number is reached, nil when Photon has none for it
func (b *bridge) user(ctx context.Context, number string) (map[string]any, error) {
	var raw json.RawMessage
	if err := b.users(ctx, http.MethodGet, nil, &raw); err != nil {
		return nil, err
	}
	return routable(listed(raw), number), nil
}

// Names the number to the project as a person who texts the line Photon gives it, with what the settings say of them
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

// Names the person's own number to the project, so Photon lets it text the agent, and tells the person which line to text first until
// Photon says they did
func (b *bridge) enrol(ctx context.Context) {
	number := strings.TrimSpace(b.link.Config.GetString(photonconfig.Phone))
	if number == "" {
		return
	}
	if !phone.MatchString(number) {
		b.link.Log().Warn().Msg("Your number is not written with its country code, such as +15551234567, so Photon was not told of it")
		return
	}
	user, err := b.user(ctx, number)
	if err == nil && user == nil {
		user, err = b.register(ctx, number)
	}
	if err != nil {
		if ctx.Err() == nil {
			b.link.Log().Warn().Err(err).Msg("Photon would not let your number text the agent")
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
		b.link.Tell("To reach your agent over iMessage, text the line Photon gives your number once from " + number +
			". Photon's dashboard shows it.")
	} else {
		b.link.Tell("To reach your agent over iMessage, text " + held.Line + " once from " + number + ". Any words will do.")
	}
	// Photon is asked a while whether the text arrived, and the person is no longer told to send it once it did or a message arrived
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
			b.link.Log().Debug().Err(err).Msg("Photon could not be asked whether your number texted the line")
			continue
		}
		if optedIn(user) {
			b.mu.Lock()
			b.invited = false
			b.mu.Unlock()
			b.link.Tell("")
			b.link.Log().Info().Str("number", number).Msg("Photon passes on what your number texts the agent from now on")
			return
		}
	}
}
