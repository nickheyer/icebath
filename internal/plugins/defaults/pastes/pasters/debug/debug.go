package debug

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/nickheyer/icebath/v2/internal/debug"
	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Address pastes are made at and kept under
const base = "https://paste.rs/"

func Register(registry *debug.Registry) {
	registry.Register(debug.Service{Name: "pasters", Title: "paste.rs", Site: "https://paste.rs", Upload: upload, Delete: remove, Owns: owns})
}

// Uploads the text as a paste of its own, which paste.rs keeps until it is deleted, and gives its address. A text too long for it, which
// it keeps only the start of, is refused and the part it kept deleted, so the next service takes the whole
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
		return "", errors.New("it keeps only the start of a text this long")
	default:
		return "", fmt.Errorf("it answered %s: %s", response.Status, strs.Clip(strs.Line(string(body)), 200))
	}
	if !owns(address) {
		return "", fmt.Errorf("it gave no address of a paste but %q", strs.Clip(address, 80))
	}
	return address, nil
}

// Deletes the paste at the address; one already gone counts as deleted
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
	return fmt.Errorf("it answered %s", response.Status)
}

// Whether the address is of a paste of paste.rs
func owns(address string) bool {
	for _, prefix := range []string{"https://paste.rs/", "http://paste.rs/"} {
		if id, ok := strings.CutPrefix(strings.TrimSpace(address), prefix); ok && strings.Trim(id, "/") != "" {
			return true
		}
	}
	return false
}
