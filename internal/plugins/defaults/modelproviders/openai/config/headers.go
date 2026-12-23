package config

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"maps"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/provider"
)

// AuthClaim is the JWT claim key containing ChatGPT account metadata.
const AuthClaim = "https://api.openai.com/auth"

// AccountHeader is the HTTP header carrying the ChatGPT account ID for Codex backend requests.
const AccountHeader = "ChatGPT-Account-ID"

// payload decodes JWT claims from the second dot-separated segment, normalizing standard/URL base64 and stripping invalid characters.
// Returns an empty map if the payload is missing or not a JSON object.
func payload(token string) map[string]any {
	parts := strings.Split(strings.TrimSpace(token), ".")
	if len(parts) < 2 {
		return map[string]any{}
	}
	part := strings.Map(func(r rune) rune {
		switch {
		case r == '+':
			return '-'
		case r == '/':
			return '_'
		case r == '-' || r == '_' || 'a' <= r && r <= 'z' || 'A' <= r && r <= 'Z' || '0' <= r && r <= '9':
			return r
		}
		return -1
	}, parts[1])
	raw, err := base64.RawURLEncoding.DecodeString(part)
	if err != nil {
		return map[string]any{}
	}
	var claims map[string]any
	if json.Unmarshal(bytes.TrimPrefix(raw, []byte("\xef\xbb\xbf")), &claims) != nil || claims == nil {
		return map[string]any{}
	}
	return claims
}

// AccountHeaders extracts ChatGPT account ID and data residency headers from token claims.
func AccountHeaders(token string) map[string]string {
	headers := map[string]string{}
	auth, _ := payload(token)[AuthClaim].(map[string]any)
	if id, _ := auth["chatgpt_account_id"].(string); id != "" {
		headers[AccountHeader] = id
	}
	residency, _ := auth["chatgpt_data_residency"].(string)
	if residency == "" {
		residency, _ = auth["chatgpt_compute_residency"].(string)
	}
	if residency = strings.TrimSpace(residency); residency != "" {
		headers["x-openai-internal-codex-residency"] = residency
	}
	return headers
}

// CodexHeaders returns the identity headers for a request to the Codex backend.
func CodexHeaders(token, base string) map[string]string {
	h := map[string]string{"User-Agent": "codex_cli_rs/0.0.0 (Icebath Agent)", "originator": "codex_cli_rs"}
	if IsCodexBackend(base) {
		h = map[string]string{"User-Agent": provider.UserAgent("IcebathAgent"), "originator": "icebath-agent"}
	}
	maps.Copy(h, AccountHeaders(token))
	return h
}
