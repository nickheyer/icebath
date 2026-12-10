package server

import (
	"bytes"
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"path/filepath"
	"strings"
	"time"
	"unicode"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/internal/tools/redact"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/logx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

const (
	// Request dumps the logs folder of a profile keeps, the newest
	dumpsKept = 200
	// Longest a session id runs in the name of a request dump, in characters
	dumpSessionChars = 96
)

// dumpRequest writes one attempt of a model request to the logs folder of the session's profile: when, the session, why, the address,
// headers and body the attempt went out with, and what the provider answered when it failed. The address and headers of a provider.Sent
// carry no credential, the header the route's key goes in shows the key masked, and every secret of the whole dump is masked before it is
// written. It returns the path written, empty when nothing could be
func (a *Agent) dumpRequest(r *run, route provider.Route, sent provider.Sent, reason string, failure error) string {
	settings := a.settings(r)
	profile, session, now := settings.Profile(), r.sessionID(), time.Now()
	header := map[string]any{}
	for name, values := range sent.Header {
		header[http.CanonicalHeaderKey(name)] = strings.Join(values, ", ")
	}
	if route.Sign == nil && (strings.TrimSpace(route.APIKey) != "" || route.Token != nil) {
		for name, value := range route.KeyForm().Headers(redact.Ends(strings.TrimSpace(route.APIKey))) {
			if name = http.CanonicalHeaderKey(name); header[name] == nil {
				header[name] = value
			}
		}
	}
	var body any
	if len(sent.Body) > 0 {
		decoder := json.NewDecoder(bytes.NewReader(sent.Body))
		decoder.UseNumber()
		if decoder.Decode(&body) != nil {
			body = string(sent.Body)
		}
	}
	payload := map[string]any{"timestamp": now.Format("2006-01-02T15:04:05.000000"), "session_id": session, "reason": reason,
		"request": map[string]any{"method": http.MethodPost, "url": route.Address.Put(cmp.Or(sent.URL, route.BaseURL)), "headers": header,
			"body": body}}
	if failure != nil {
		payload["error"] = dumpedFailure(failure)
	}
	var data bytes.Buffer
	encoder := json.NewEncoder(&data)
	encoder.SetEscapeHTML(false)
	encoder.SetIndent("", "  ")
	if err := encoder.Encode(redact.Structured(profile, payload)); err != nil {
		log.Warn().Str("session", session).Err(err).Msg("Could not write the request debug dump")
		return ""
	}
	dir := filepath.Join(settings.ProfileDir(profile), "logs")
	path := filepath.Join(dir, fmt.Sprintf("request_dump_%s_%s_%06d.json", dumpName(session), now.Format("20060102_150405"),
		now.Nanosecond()/int(time.Microsecond)))
	if err := fsx.Write(path, data.Bytes(), 0o600); err != nil {
		log.Warn().Str("session", session).Err(err).Msg("Could not write the request debug dump")
		return ""
	}
	logx.Prune(dir, "request_dump_*.json", dumpsKept)
	log.Info().Str("session", session).Str("reason", reason).Msgf("Request debug dump written to: %s", path)
	return path
}

// What a request dump says of the failure it was written for: its type and words, and for a provider's refusal the status, code, reason
// and error object the provider gave
func dumpedFailure(failure error) map[string]any {
	info := map[string]any{"type": fmt.Sprintf("%T", failure), "message": failure.Error()}
	var refused *provider.APIError
	if !errors.As(failure, &refused) {
		return info
	}
	if kind := cmp.Or(refused.Type, string(refused.Kind)); kind != "" {
		info["type"] = kind
	}
	if refused.StatusCode > 0 {
		info["status_code"] = refused.StatusCode
	}
	for key, value := range map[string]string{"code": refused.Code, "reason": string(refused.Reason), "provider": refused.Provider,
		"model": refused.Model, "upstream": refused.Upstream, "transport": refused.Transport} {
		if value != "" {
			info[key] = value
		}
	}
	if refused.Body != nil {
		info["body"] = refused.Body
	}
	return info
}

// The session id as the name of a request dump holds it: every character but a letter, a digit, _ and - made _, the ends of _ and . cut,
// at most dumpSessionChars long, and a hash of the id after it when it changed, so two ids never share a name and none reaches out of the
// folder
func dumpName(session string) string {
	raw := strings.TrimSpace(session)
	name := strings.Map(func(c rune) rune {
		if c == '_' || c == '-' || unicode.IsLetter(c) || unicode.IsNumber(c) {
			return c
		}
		return '_'
	}, raw)
	name = cmp.Or(strs.Head(strings.Trim(name, "._"), dumpSessionChars), "session")
	if raw != "" && name == raw {
		return name
	}
	sum := sha256.Sum256([]byte(raw))
	return name + "_" + hex.EncodeToString(sum[:6])
}
