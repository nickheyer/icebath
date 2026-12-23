package debug

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/debug"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// base is the paste.rs upload and paste base URL.
const base = "https://paste.rs/"

func Register(registry *debug.Registry) {
	registry.Register(debug.Service{Name: "pasters", Title: "paste.rs", Site: "https://paste.rs", Upload: upload, Delete: remove, Owns: owns})
}

// upload posts text to paste.rs and returns its URL. Truncated responses (206 Partial Content) are deleted and rejected so the next
// service handles the full text.
func upload(ctx context.Context, client *http.Client, text string, _ time.Duration) (string, error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, base, strings.NewReader(text))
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
	body, _ := io.ReadAll(io.LimitReader(response.Body, 4096))
	address := strings.TrimSpace(string(body))
	switch response.StatusCode {
	case http.StatusCreated, http.StatusOK:
	case http.StatusPartialContent:
		if owns(address) {
			remove(context.WithoutCancel(ctx), client, address)
		}
		return "", errors.New("paste.rs truncated the paste because the content exceeds its size limit")
	default:
		return "", fmt.Errorf("paste.rs returned %s: %s", response.Status, strs.Line(string(body)))
	}
	if !owns(address) {
		return "", fmt.Errorf("paste.rs returned %q instead of a paste URL", address)
	}
	return address, nil
}

// remove deletes the paste at address, treating 404 Not Found as success.
func remove(ctx context.Context, client *http.Client, address string) error {
	id := strings.TrimPrefix(strings.TrimPrefix(strings.TrimRight(address, "/"), "https://paste.rs/"), "http://paste.rs/")
	request, err := http.NewRequestWithContext(ctx, http.MethodDelete, base+id, nil)
	if err != nil {
		return err
	}
	request.Header.Set("User-Agent", provider.UserAgent("icebath"))
	response, err := client.Do(request)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	io.Copy(io.Discard, io.LimitReader(response.Body, 4096))
	if response.StatusCode < 300 || response.StatusCode == http.StatusNotFound {
		return nil
	}
	return fmt.Errorf("paste.rs returned %s", response.Status)
}

// owns reports whether address is a paste.rs paste URL.
func owns(address string) bool {
	for _, prefix := range []string{"https://paste.rs/", "http://paste.rs/"} {
		if id, ok := strings.CutPrefix(strings.TrimSpace(address), prefix); ok && strings.Trim(id, "/") != "" {
			return true
		}
	}
	return false
}
