package web

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/textproto"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/mcp"
	firecrawlconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/webbackends/firecrawl/config"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	"github.com/lotekrelay/icebath/v2/internal/web"
	"github.com/lotekrelay/icebath/v2/pkg/httpx"
)

// parseTimeout is the maximum duration for a Firecrawl Parse PDF request.
const parseTimeout = 300 * time.Second

// unquotable sanitizes characters disallowed in multipart filename headers, built on first use.
var unquotable = sync.OnceValue(func() *strings.Replacer { return strings.NewReplacer(`"`, "_", "\r", "_", "\n", "_") })

// parse extracts Markdown from a PDF via Firecrawl Parse, ending with a trailing newline.
func parse(ctx context.Context, cfg *config.Config, data []byte, filename string) (string, error) {
	body, contentType, err := form(data, filename)
	if err != nil {
		return "", errors.New("Firecrawl Parse: " + err.Error())
	}
	// Use the configured display URL in errors to avoid expanding ${VAR} secrets.
	base, shown := web.Address(cfg, firecrawlconfig.APIURL, cloud)
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, base+"/v2/parse", bytes.NewReader(body))
	if err != nil {
		return "", errors.New("Firecrawl Parse: " + httpx.Said(err, base, shown).Error())
	}
	request.Header.Set("Content-Type", contentType)
	request.Header.Set("User-Agent", provider.UserAgent("icebath"))
	secret := key(cfg)
	if secret != "" {
		request.Header.Set("Authorization", "Bearer "+secret)
	}
	// Keep credentials and file data on the Firecrawl origin across redirects while validating other hops.
	sender := web.Configured(cfg, httpx.Transport(cfg.Getenv))
	sender.Timeout = parseTimeout
	response, err := sender.Do(request)
	if err != nil {
		return "", errors.New("Firecrawl Parse: " + httpx.Said(err, base, shown).Error())
	}
	defer response.Body.Close()
	raw, err := io.ReadAll(response.Body)
	if err != nil {
		return "", errors.New("Firecrawl Parse: " + httpx.Said(err, base, shown).Error())
	}
	var reply struct {
		Success bool     `json:"success"`
		Error   web.Text `json:"error"`
		Data    struct {
			Markdown any `json:"markdown"`
		} `json:"data"`
	}
	// Ignore non-JSON or invalid UTF-8 bodies and fall back to the HTTP status code.
	if utf8.Valid(raw) {
		_ = json.Unmarshal(bytes.TrimPrefix(raw, []byte("\uFEFF")), &reply)
	}
	if response.StatusCode != http.StatusOK || !reply.Success {
		// Sanitize error text to a single masked line before returning it.
		detail := cmp.Or(mcp.BodyHead(reply.Error.String()), fmt.Sprintf("HTTP %d", response.StatusCode))
		return "", errors.New(refusal(response.StatusCode, detail, secret != ""))
	}
	markdown, _ := reply.Data.Markdown.(string)
	if markdown == "" {
		return "", errors.New("Firecrawl Parse did not return any Markdown")
	}
	if !strings.HasSuffix(markdown, "\n") {
		markdown += "\n"
	}
	return markdown, nil
}

// form builds the multipart request body and Content-Type header for Firecrawl Parse.
func form(data []byte, filename string) ([]byte, string, error) {
	options, err := json.Marshal(map[string]any{
		"parsers": []map[string]string{{"type": "pdf", "mode": "auto"}},
		"origin":  "icebath@" + provider.Version(),
	})
	if err != nil {
		return nil, "", err
	}
	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	parts := []struct {
		header  textproto.MIMEHeader
		content []byte
	}{
		{textproto.MIMEHeader{"Content-Disposition": {`form-data; name="options"`}}, options},
		{textproto.MIMEHeader{
			"Content-Disposition": {`form-data; name="file"; filename="` + unquotable().Replace(filename) + `"`},
			"Content-Type":        {"application/pdf"},
		}, data},
	}
	for _, part := range parts {
		w, err := writer.CreatePart(part.header)
		if err != nil {
			return nil, "", err
		}
		if _, err := w.Write(part.content); err != nil {
			return nil, "", err
		}
	}
	if err := writer.Close(); err != nil {
		return nil, "", err
	}
	return body.Bytes(), writer.FormDataContentType(), nil
}

// refusal formats a Firecrawl Parse error message based on HTTP status, detail, and key presence.
func refusal(status int, detail string, keyed bool) string {
	switch {
	case status == http.StatusUnauthorized:
		return "Firecrawl Parse rejected the API key: " + detail
	case status == http.StatusPaymentRequired:
		return "Firecrawl Parse is out of credits: " + detail
	case status == http.StatusTooManyRequests && keyed:
		return "Firecrawl Parse rate limit reached: " + detail
	case status == http.StatusTooManyRequests:
		return "Firecrawl Parse keyless limit reached, set " + firecrawlconfig.APIKeyEnv + ": " + detail
	}
	return "Firecrawl Parse: " + detail
}
