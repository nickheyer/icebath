package doctor

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/doctor"
	accessconfig "github.com/lotekrelay/icebath/v2/internal/gateway/access/config"
	gatewayconfig "github.com/lotekrelay/icebath/v2/internal/gateway/config"
	cloudconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/platforms/whatsappcloud/config"
	"github.com/lotekrelay/icebath/v2/pkg/httpx"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// checkLimit bounds each Graph API or webhook request a check makes.
const checkLimit = 15 * time.Second

// Register adds the WhatsApp Business guided setup checks: credential shapes, the verify token and allowlist, the Graph API token and
// phone number lookup, and the local webhook verification handshake. Each finding says the next step, and repairs fill in what can be
// generated.
func Register(registry *doctor.Registry) {
	registry.Register(doctor.Checks{
		{Name: "whatsapp_cloud.setup", Title: "WhatsApp Business setup", Area: doctor.AreaChats, Order: 60, Reach: doctor.Local, Run: setup},
		{Name: "whatsapp_cloud.graph", Title: "WhatsApp Business number", Area: doctor.AreaChats, Order: 61, Reach: doctor.Online, Run: graph},
		{Name: "whatsapp_cloud.webhook", Title: "WhatsApp Business webhook", Area: doctor.AreaChats, Order: 62, Reach: doctor.Online,
			Run: webhook},
	})
}

// wanted reports whether WhatsApp Business is enabled or partly configured, so its checks have something to say.
func wanted(cfg *config.Config) bool {
	return cfg.GetBool(gatewayconfig.Enabled(cloudconfig.Name)) || strings.TrimSpace(cfg.GetString(cloudconfig.AccessToken)) != "" ||
		strings.TrimSpace(cfg.GetString(cloudconfig.PhoneNumberID)) != ""
}

// digitsOnly reports whether s is a non-empty run of ASCII digits.
func digitsOnly(s string) bool {
	return s != "" && strings.IndexFunc(s, func(r rune) bool { return r < '0' || r > '9' }) < 0
}

// numberProblem explains what is wrong with a phone number ID, or returns "" when it looks right. The most common mistake is pasting
// the phone number itself, which Graph rejects as an unknown object.
func numberProblem(id string) string {
	switch {
	case id == "":
		return "Number ID is not set. Copy the Phone number ID shown below the From number on your Meta app's WhatsApp API Setup page."
	case !digitsOnly(id):
		return "Number ID must be numeric, with no plus sign, spaces or dashes."
	case len(id) >= 10 && len(id) <= 12:
		return "Number ID looks like a phone number. It needs Meta's Phone number ID instead, a 15 to 17 digit number shown below " +
			"the From number on the WhatsApp API Setup page."
	case len(id) < 13:
		return "Number ID looks too short. Meta's Phone number ID has 13 to 18 digits."
	case len(id) > 20:
		return "Number ID looks too long. Meta's Phone number ID has 13 to 18 digits."
	}
	return ""
}

// foreignTokens maps prefixes of keys that are often pasted by mistake to what they are.
var foreignTokens = []struct{ prefix, what string }{
	{"sk-", "an OpenAI key"}, {"xoxb-", "a Slack token"}, {"xoxp-", "a Slack token"}, {"ghp_", "a GitHub token"}, {"gho_", "a GitHub token"},
}

// tokenProblem explains what is wrong with an access token, or returns "" when it looks like a Meta token.
func tokenProblem(token string) string {
	switch {
	case token == "":
		return "Access token is not set. Generate one on your Meta app's WhatsApp API Setup page, or create a permanent System User " +
			"token in Business Settings with whatsapp_business_messaging and whatsapp_business_management permissions."
	case !strings.HasPrefix(token, "EAA"):
		for _, foreign := range foreignTokens {
			if strings.HasPrefix(token, foreign.prefix) {
				return "Access token is " + foreign.what + ", not a Meta WhatsApp access token. Meta tokens start with EAA."
			}
		}
		return "Access token does not look like a Meta token, which starts with EAA. Copy it from Generate access token on the API " +
			"Setup page, or from a System User token in Business Settings."
	case len(token) < 100:
		return fmt.Sprintf("Access token looks too short (%d characters, Meta tokens have 100 or more). Copy the whole token again.",
			len(token))
	}
	return ""
}

// hexOnly reports whether s is a non-empty string of hexadecimal digits in lowercase or uppercase.
func hexOnly(s string) bool {
	return s != "" && strings.IndexFunc(s, func(r rune) bool {
		return (r < '0' || r > '9') && (r < 'a' || r > 'f') && (r < 'A' || r > 'F')
	}) < 0
}

// secretProblem explains what is wrong with an app secret, or returns "" when it looks right.
func secretProblem(secret string) string {
	switch {
	case secret == "":
		return "App secret is not set, so incoming webhooks are refused because their signatures cannot be verified. Copy App " +
			"secret from App settings > Basic on your Meta app."
	case !hexOnly(secret):
		return "App secret should contain only the digits 0 to 9 and the letters a to f. Copy App secret from App settings > Basic, " +
			"not another token."
	case len(secret) != 32:
		return fmt.Sprintf("App secret should be exactly 32 hexadecimal characters (it has %d).", len(secret))
	}
	return ""
}

// businessProblem explains what is wrong with a WhatsApp Business account ID, or returns "" when it is unset or looks right.
func businessProblem(id string) string {
	switch {
	case id == "":
		return ""
	case !digitsOnly(id):
		return "Business account ID must be numeric."
	case len(id) < 10 || len(id) > 25:
		return "Business account ID looks wrong. Meta's WhatsApp Business Account ID has 10 to 25 digits."
	}
	return ""
}

// appProblem explains what is wrong with a Meta app ID, or returns "" when it is unset or looks right.
func appProblem(id string) string {
	switch {
	case id == "":
		return ""
	case !digitsOnly(id):
		return "App ID must be numeric."
	case len(id) < 13 || len(id) > 20:
		return "App ID looks wrong. Meta app IDs have about 15 or 16 digits."
	}
	return ""
}

// normalized strips spaces, dashes and plus signs from allowlist phone numbers, keeping other entries as written.
func normalized(entries []string) ([]string, bool) {
	out, changed := make([]string, 0, len(entries)), false
	strip := strings.NewReplacer(" ", "", "-", "", "+", "", "\t", "")
	for _, entry := range entries {
		clean := strip.Replace(strings.TrimSpace(entry))
		if clean == "" {
			changed = true
			continue
		}
		changed = changed || clean != entry
		out = append(out, clean)
	}
	return out, changed
}

// setup checks the shape of every credential before any request is made, the verify token, and the allowlist.
func setup(_ context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	if !wanted(cfg) {
		return nil, nil
	}
	var out []doctor.Finding
	field := func(key, problem string) {
		if problem != "" {
			out = append(out, doctor.Finding{Status: doctor.Fail, Key: key, Text: "WhatsApp Business setting needs attention", Fix: problem})
		}
	}
	field("number", numberProblem(strings.TrimSpace(cfg.GetString(cloudconfig.PhoneNumberID))))
	field("token", tokenProblem(strings.TrimSpace(cfg.GetString(cloudconfig.AccessToken))))
	field("secret", secretProblem(strings.TrimSpace(cfg.GetString(cloudconfig.AppSecret))))
	field("business", businessProblem(strings.TrimSpace(cfg.GetString(cloudconfig.BusinessID))))
	field("app", appProblem(strings.TrimSpace(cfg.GetString(cloudconfig.AppID))))
	if strings.TrimSpace(cfg.GetString(cloudconfig.VerifyToken)) == "" {
		out = append(out, doctor.Finding{Status: doctor.Fail, Key: "verify", Text: "Webhook verification token is not set",
			Fix: "Meta needs a verification token to confirm your webhook. Run the repair to generate one, then paste it as Verify " +
				"token in your Meta app's WhatsApp Configuration.",
			Repair: func(context.Context) (string, error) {
				token, err := randomToken()
				if err != nil {
					return "", err
				}
				if err := cfg.Set(cloudconfig.VerifyToken, token); err != nil {
					return "", err
				}
				return "Generated a verification token. Paste it as Verify token in your Meta app's WhatsApp Configuration: " + token, nil
			}})
	}
	allowKey := accessconfig.Of(cloudconfig.Key, accessconfig.AllowFrom)
	everyoneKey := accessconfig.Of(cloudconfig.Key, accessconfig.AllowEveryone)
	allowed := cfg.GetStringSlice(allowKey)
	switch clean, changed := normalized(allowed); {
	case len(allowed) == 0 && !cfg.GetBool(everyoneKey) && !cfg.GetBool(accessconfig.AllowAll):
		out = append(out, doctor.Finding{Status: doctor.Warn, Key: "allowlist", Text: "No one is allowed to message WhatsApp Business",
			Fix: "Every incoming message is refused until you list phone numbers, with country code and no plus sign, under Allowed " +
				"users in /settings whatsapp business. Allowing everyone is only safe with Meta's recipient list in development mode."})
	case changed:
		out = append(out, doctor.Finding{Status: doctor.Warn, Key: "allowlist-format", Text: "Allowed WhatsApp numbers contain extra characters",
			Fix: "Allowed users must be digits with the country code and no plus sign, spaces or dashes. Run the repair to clean them.",
			Repair: func(context.Context) (string, error) {
				if err := cfg.Set(allowKey, clean); err != nil {
					return "", err
				}
				return "Cleaned the allowed WhatsApp numbers: " + strings.Join(clean, ", ") + ".", nil
			}})
	}
	if len(out) == 0 {
		out = append(out, doctor.Finding{Status: doctor.Good, Text: "WhatsApp Business settings look complete"})
	}
	return out, nil
}

// randomToken returns 32 random bytes as URL-safe base64 text.
func randomToken() (string, error) {
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(raw), nil
}

// graphBase returns the versioned Graph API base URL.
func graphBase(cfg *config.Config) string {
	return strings.TrimRight(cfg.GetString(cloudconfig.BaseURL), "/") + "/" + strings.TrimSpace(cfg.GetString(cloudconfig.APIVersion))
}

// graphGet calls the Graph API with the access token and decodes the answer into out, returning Meta's error text on failure.
func graphGet(ctx context.Context, cfg *config.Config, path string, out any) (int, string, error) {
	ctx, cancel := context.WithTimeout(ctx, checkLimit)
	defer cancel()
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, graphBase(cfg)+path, nil)
	if err != nil {
		return 0, "", err
	}
	request.Header.Set("Authorization", "Bearer "+strings.TrimSpace(cfg.GetString(cloudconfig.AccessToken)))
	response, err := httpx.Client(cfg.Getenv, checkLimit).Do(request)
	if err != nil {
		return 0, "", fmt.Errorf("Graph API could not be reached: %s", httpx.Unaddressed(err).Error())
	}
	defer response.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(response.Body, 1<<20))
	if response.StatusCode >= 300 {
		var failed struct {
			Error struct {
				Message string `json:"message"`
				Code    int    `json:"code"`
			} `json:"error"`
		}
		json.Unmarshal(body, &failed)
		return failed.Error.Code, strs.Filled(strs.Line(failed.Error.Message), http.StatusText(response.StatusCode)), nil
	}
	return 0, "", json.Unmarshal(body, out)
}

// graph validates the access token by looking up the phone number ID, and checks that the number belongs to the configured WhatsApp
// Business account.
func graph(ctx context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	if !wanted(cfg) {
		return nil, nil
	}
	id, token := strings.TrimSpace(cfg.GetString(cloudconfig.PhoneNumberID)), strings.TrimSpace(cfg.GetString(cloudconfig.AccessToken))
	if numberProblem(id) != "" || token == "" {
		return []doctor.Finding{{Status: doctor.Note, Text: "WhatsApp Business number lookup skipped",
			Fix: "Set a valid Number ID and Access token in /settings whatsapp business first."}}, nil
	}
	var found struct {
		Display  string `json:"display_phone_number"`
		Name     string `json:"verified_name"`
		Quality  string `json:"quality_rating"`
		Verified string `json:"code_verification_status"`
	}
	code, refused, err := graphGet(ctx, cfg, "/"+url.PathEscape(id)+"?fields=display_phone_number,verified_name,quality_rating,"+
		"code_verification_status", &found)
	switch {
	case err != nil:
		return []doctor.Finding{{Status: doctor.Warn, Text: "WhatsApp Business number could not be checked", Fix: strs.Full(err.Error()) +
			" Check the network and Address in /settings whatsapp business."}}, nil
	case code == 190:
		return []doctor.Finding{{Status: doctor.Fail, Text: "Meta rejected the WhatsApp Business access token", Detail: refused,
			Fix: "The token is invalid or expired (temporary tokens last 24 hours). Generate a new one, or use a permanent System User " +
				"token, and set Access token in /settings whatsapp business."}}, nil
	case code == 100:
		return []doctor.Finding{{Status: doctor.Fail, Text: "Meta could not find the WhatsApp Business number ID", Detail: refused,
			Fix: "Copy the Phone number ID shown below the From number on the API Setup page into Number ID. It is not the phone " +
				"number itself, and the token must have access to it."}}, nil
	case refused != "":
		return []doctor.Finding{{Status: doctor.Fail, Text: "Meta refused the WhatsApp Business number lookup", Detail: refused,
			Fix: "Check that the access token has whatsapp_business_messaging and whatsapp_business_management permissions."}}, nil
	}
	shown := strings.TrimSpace(found.Display)
	if name := strings.TrimSpace(found.Name); name != "" {
		shown += " (" + name + ")"
	}
	out := []doctor.Finding{{Status: doctor.Good, Text: "Access token reaches the WhatsApp Business number", Detail: shown}}
	if strings.EqualFold(found.Quality, "RED") {
		out = append(out, doctor.Finding{Status: doctor.Warn, Key: "quality", Text: "Meta rates this WhatsApp number's quality low",
			Fix: "Meta may limit messaging from numbers with a low quality rating. Review it in WhatsApp Manager."})
	}
	if business := strings.TrimSpace(cfg.GetString(cloudconfig.BusinessID)); business != "" && businessProblem(business) == "" {
		var numbers struct {
			Data []struct {
				ID string `json:"id"`
			} `json:"data"`
		}
		if _, refused, err := graphGet(ctx, cfg, "/"+url.PathEscape(business)+"/phone_numbers?fields=id", &numbers); err == nil {
			owned := false
			for _, each := range numbers.Data {
				owned = owned || each.ID == id
			}
			switch {
			case refused != "":
				out = append(out, doctor.Finding{Status: doctor.Warn, Key: "business", Text: "WhatsApp Business account could not be read",
					Detail: refused, Fix: "Check Business account ID in /settings whatsapp business, and that the token can manage it."})
			case !owned:
				out = append(out, doctor.Finding{Status: doctor.Fail, Key: "business",
					Text: "The WhatsApp number does not belong to the configured business account",
					Fix:  "Incoming webhooks must come from the configured business account. Correct Business account ID or Number ID."})
			}
		}
	}
	return out, nil
}

// webhook performs Meta's verification handshake against the local webhook listener, the same request Meta sends when you save the
// callback URL, and gives the remaining steps in Meta's dashboard.
func webhook(ctx context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	if !wanted(cfg) {
		return nil, nil
	}
	verify := strings.TrimSpace(cfg.GetString(cloudconfig.VerifyToken))
	path := strs.Filled(strings.TrimSpace(cfg.GetString(cloudconfig.WebhookPath)), cloudconfig.DefaultPath)
	if !strings.HasPrefix(path, "/") {
		path = "/" + path
	}
	steps := "In your Meta app open WhatsApp > Configuration > Edit webhook, set Callback URL to your public HTTPS address followed by " +
		path + ", set Verify token to the one in /settings whatsapp business, choose Verify and save, then subscribe to the messages " +
		"field. Add your phone under API Setup > To > Manage phone number list while the app is in development."
	if business := strings.TrimSpace(cfg.GetString(cloudconfig.BusinessID)); business != "" {
		steps += " Set the display name and picture at https://business.facebook.com/wa/manage/phone-numbers/?waba_id=" + url.QueryEscape(business) + "."
	}
	listen := strings.TrimSpace(cfg.GetString(cloudconfig.WebhookListen))
	switch {
	case verify == "":
		return []doctor.Finding{{Status: doctor.Note, Text: "WhatsApp Business webhook handshake skipped",
			Fix: "Set Verify token in /settings whatsapp business. " + steps}}, nil
	case listen == "":
		return []doctor.Finding{{Status: doctor.Note, Text: "WhatsApp Business webhook is served on the shared webhook listener",
			Fix: "The callback URL is the shared webhook listener's public address followed by /p/" + url.PathEscape(cfg.Profile()) + path + ". " + steps}}, nil
	}
	host, port, err := net.SplitHostPort(listen)
	if err != nil {
		return []doctor.Finding{{Status: doctor.Fail, Text: "WhatsApp Business webhook listener address is invalid", Detail: listen,
			Fix: "Set Webhook listener to a host and port such as 127.0.0.1:8090 in /settings whatsapp business."}}, nil
	}
	if ip := net.ParseIP(host); host == "" || ip != nil && ip.IsUnspecified() {
		host = "127.0.0.1"
	}
	challenge, err := randomToken()
	if err != nil {
		return nil, err
	}
	address := "http://" + net.JoinHostPort(host, port) + path + "?" + url.Values{"hub.mode": {"subscribe"}, "hub.verify_token": {verify},
		"hub.challenge": {challenge}}.Encode()
	asking, cancel := context.WithTimeout(ctx, checkLimit)
	defer cancel()
	request, err := http.NewRequestWithContext(asking, http.MethodGet, address, nil)
	if err != nil {
		return nil, err
	}
	// The listener runs on this machine or its network, so the handshake never goes through a configured proxy.
	response, err := httpx.Client(httpx.Unproxied(cfg.Getenv), checkLimit).Do(request)
	if err != nil {
		return []doctor.Finding{{Status: doctor.Warn, Text: "WhatsApp Business webhook listener is not answering",
			Detail: net.JoinHostPort(host, port), Fix: "Enable WhatsApp Business and start the chat apps, then run this check again. " + steps}}, nil
	}
	defer response.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(response.Body, 4096))
	if response.StatusCode != http.StatusOK || strings.TrimSpace(string(body)) != challenge {
		return []doctor.Finding{{Status: doctor.Fail, Text: "WhatsApp Business webhook verification failed",
			Detail: fmt.Sprintf("HTTP %d", response.StatusCode),
			Fix:    "The listener did not echo Meta's challenge. Check that Webhook path and Verify token match what the running chat app uses."}}, nil
	}
	return []doctor.Finding{{Status: doctor.Good, Text: "WhatsApp Business webhook answers Meta's verification", Detail: path},
		{Status: doctor.Note, Key: "meta", Text: "Finish the webhook in Meta's dashboard", Fix: steps}}, nil
}
