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

	"github.com/lotekrelay/icebath/v2/internal/debug"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// api is the dpaste.com v2 API endpoint.
const api = "https://dpaste.com/api/v2/"

// Minimum and maximum paste retention days supported by dpaste.com.
const (
	fewestDays = 1
	mostDays   = 365
)

func Register(registry *debug.Registry) {
	registry.Register(debug.Service{Name: "dpaste", Title: "dpaste.com", Site: "https://dpaste.com", Expiry: expiry, Upload: upload, Owns: owns})
}

// expiry returns keep rounded up to whole days, clamped to [fewestDays, mostDays].
func expiry(keep time.Duration) time.Duration {
	return time.Duration(days(keep)) * 24 * time.Hour
}

func days(keep time.Duration) int {
	return min(max(int(math.Ceil(keep.Hours()/24)), fewestDays), mostDays)
}

// upload posts text as a plain-text paste with rounded-up day retention and returns its URL.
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
		return "", fmt.Errorf("dpaste returned %s: %s", response.Status, strs.Line(string(body)))
	}
	address := strings.TrimSpace(response.Header.Get("Location"))
	if !owns(address) {
		address = strings.TrimSpace(string(body))
	}
	if !owns(address) {
		return "", fmt.Errorf("dpaste returned %q instead of a paste URL", address)
	}
	return address, nil
}

// owns reports whether address is a dpaste.com paste URL.
func owns(address string) bool {
	for _, prefix := range []string{"https://dpaste.com/", "http://dpaste.com/"} {
		if id, ok := strings.CutPrefix(strings.TrimSpace(address), prefix); ok && strings.Trim(id, "/") != "" {
			return true
		}
	}
	return false
}
