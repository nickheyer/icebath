package debug

import (
	"context"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/nickheyer/icebath/v2/internal/debug"
	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Address of the API pastes are made through
const api = "https://dpaste.com/api/v2/"

// Fewest and most days dpaste.com keeps a paste for
const (
	fewestDays = 1
	mostDays   = 365
)

func Register(registry *debug.Registry) {
	registry.Register(debug.Service{Name: "dpaste", Title: "dpaste.com", Site: "https://dpaste.com", Expiry: expiry, Upload: upload, Owns: owns})
}

// How long dpaste.com keeps a paste asked to stay for the time given: whole days, rounded up, between the fewest and the most it takes
func expiry(keep time.Duration) time.Duration {
	return time.Duration(days(keep)) * 24 * time.Hour
}

func days(keep time.Duration) int {
	return min(max(int(math.Ceil(keep.Hours()/24)), fewestDays), mostDays)
}

// Uploads the text as a paste of plain text, kept as many whole days as the time given rounds up to, and gives its address
func upload(ctx context.Context, client *http.Client, text string, keep time.Duration) (string, error) {
	form := url.Values{"content": {text}, "syntax": {"text"}, "expiry_days": {strconv.Itoa(days(keep))}}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, api, strings.NewReader(form.Encode()))
	if err != nil {
		return "", err
	}
	request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	request.Header.Set("User-Agent", provider.UserAgent("icebath"))
	response, err := client.Do(request)
	if err != nil {
		return "", err
	}
	defer response.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(response.Body, 4096))
	if response.StatusCode != http.StatusCreated && response.StatusCode != http.StatusOK {
		return "", fmt.Errorf("it answered %s: %s", response.Status, strs.Clip(strs.Line(string(body)), 200))
	}
	address := strings.TrimSpace(response.Header.Get("Location"))
	if !owns(address) {
		address = strings.TrimSpace(string(body))
	}
	if !owns(address) {
		return "", fmt.Errorf("it gave no address of a paste but %q", strs.Clip(address, 80))
	}
	return address, nil
}

// Whether the address is of a paste of dpaste.com
func owns(address string) bool {
	for _, prefix := range []string{"https://dpaste.com/", "http://dpaste.com/"} {
		if id, ok := strings.CutPrefix(strings.TrimSpace(address), prefix); ok && strings.Trim(id, "/") != "" {
			return true
		}
	}
	return false
}
