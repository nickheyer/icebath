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
	"time"
	"unicode/utf8"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/mcp"
	firecrawlconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/webbackends/firecrawl/config"
	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/internal/web"
	"github.com/nickheyer/icebath/v2/pkg/httpx"
)

// parseTimeout is the time limit for Firecrawl Parse to read a file.
const parseTimeout = 300 * time.Second

// unquotable replaces the characters that a form part header's file name can't contain.
var unquotable = strings.NewReplacer(`"`, "_", "\r", "_", "\n", "_")

// parse returns the Markdown that Firecrawl Parse reads from a complete PDF, scanned pages included, ending in a newline.
func parse(ctx context.Context, cfg *config.Config, data []byte, filename string) (string, error) {
	body, contentType, err := form(data, filename)
	if err != nil {
		return "", errors.New("Firecrawl Parse: " + err.Error())
	}
	// A failure names the address as the settings write it, so no failure shows the value of a ${NAME} in it (httpx.Said)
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
	// The client of every call to Firecrawl: the key and the file stay on Firecrawl's origin across redirects, and a hop to another origin
	// passes the checks for private addresses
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
	// A reply that is not a JSON object, or not valid UTF-8, does not add anything to its status
	if utf8.Valid(raw) {
		_ = json.Unmarshal(bytes.TrimPrefix(raw, []byte("\uFEFF")), &reply)
	}
	if response.StatusCode != http.StatusOK || !reply.Success {
		// Firecrawl's own words reach the model and the user, so they go on one line, cut to 300 characters and with every credential and
		// hidden character masked, like a failed answer to the client's calls (mcp.BodyHead)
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

// Multipart body of the parse options and the file, and its content type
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
			"Content-Disposition": {`form-data; name="file"; filename="` + unquotable.Replace(filename) + `"`},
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

// Why Firecrawl Parse refused the file, from its status, what it said and whether a key was sent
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
