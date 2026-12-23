package debug

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	debugconfig "github.com/lotekrelay/icebath/v2/internal/debug/config"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// ownName is the service name of the paste server set in debug.address.
const ownName = "own"

// answerMost bounds the reply of a paste server read for the link it returns.
const answerMost = 4 << 10

// checkAddress accepts an empty paste server address or an absolute http or https link with a host.
func checkAddress(_ *config.Config, _ string, value any) error {
	text, _ := value.(string)
	if text = strings.TrimSpace(text); text == "" {
		return nil
	}
	if _, ok := origin(text); !ok {
		return errors.New("Give the paste server as a full link that starts with https:// or http://, such as https://paste.example.com/.")
	}
	return nil
}

// origin returns the scheme and host of a paste server address with a closing slash, and whether the address is an absolute http or
// https link.
func origin(address string) (string, bool) {
	site, err := url.Parse(strings.TrimSpace(address))
	if err != nil || site.Host == "" || site.Scheme != "https" && site.Scheme != "http" {
		return "", false
	}
	return site.Scheme + "://" + site.Host + "/", true
}

// own returns the paste server the person set in debug.address, which speaks the plain protocol paste.rs uses: a text POST answered by
// the paste link, and a DELETE of that link. It returns false when no usable address is set.
func (d *Debug) own() (Service, bool) {
	address := strings.TrimSpace(d.config.GetString(debugconfig.Address))
	root, ok := origin(address)
	if !ok {
		return Service{}, false
	}
	host := strings.TrimSuffix(strings.TrimPrefix(strings.TrimPrefix(root, "https://"), "http://"), "/")
	owns := func(link string) bool {
		rest, found := strings.CutPrefix(strings.TrimSpace(link), root)
		return found && strings.Trim(rest, "/") != ""
	}
	upload := func(ctx context.Context, client *http.Client, text string, _ time.Duration) (string, error) {
		request, err := http.NewRequestWithContext(ctx, http.MethodPost, address, strings.NewReader(text))
		if err != nil {
			return "", err
		}
		request.Header.Set("Content-Type", "text/plain; charset=utf-8")
		request.Header.Set("User-Agent", provider.UserAgent("icebath"))
		response, err := client.Do(request)
		if err != nil {
			return "", err
		}
		defer response.Body.Close()
		body, _ := io.ReadAll(io.LimitReader(response.Body, answerMost))
		link := strings.TrimSpace(string(body))
		if response.StatusCode < 200 || response.StatusCode >= 300 {
			return "", fmt.Errorf("%s returned %s: %s", host, response.Status, strs.Line(link))
		}
		if !owns(link) {
			return "", fmt.Errorf("%s answered %q instead of a link to the paste", host, strs.Line(link))
		}
		return link, nil
	}
	remove := func(ctx context.Context, client *http.Client, link string) error {
		request, err := http.NewRequestWithContext(ctx, http.MethodDelete, strings.TrimSpace(link), nil)
		if err != nil {
			return err
		}
		request.Header.Set("User-Agent", provider.UserAgent("icebath"))
		response, err := client.Do(request)
		if err != nil {
			return err
		}
		defer response.Body.Close()
		io.Copy(io.Discard, io.LimitReader(response.Body, answerMost))
		if response.StatusCode < 300 || response.StatusCode == http.StatusNotFound {
			return nil
		}
		return fmt.Errorf("%s returned %s", host, response.Status)
	}
	return Service{Name: ownName, Title: host, Site: address, Upload: upload, Delete: remove, Owns: owns}, true
}
