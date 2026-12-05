package edgetts

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/speech/listing"
	"github.com/nickheyer/icebath/v2/pkg/httpx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// VoicesEndpoint is the URL for the Edge browser's read-aloud voice list.
const VoicesEndpoint = "https://speech.platform.bing.com/consumer/speech/synthesize/readaloud/voices/list"

// Voice is one read-aloud voice from Edge's voice list.
type Voice struct {
	// Name is the voice's full service spelling, which a synthesis request uses.
	Name         string
	ShortName    string
	FriendlyName string
	Locale       string
	Gender       string
	// Status is GA, Preview or Deprecated.
	Status         string
	SuggestedCodec string
	VoiceTag       VoiceTag
}

// VoiceTag is what the list says a voice suits and sounds like.
type VoiceTag struct {
	ContentCategories  []string
	VoicePersonalities []string
}

// Voices returns the voices Edge offers now, read through the environment's proxy and certificate authorities. When the service refuses
// the request because the clock drifted, the request is sent again once with the service's clock.
func (c *Client) Voices(ctx context.Context, env httpx.Env) ([]Voice, error) {
	for attempt := 0; ; attempt++ {
		voices, response, err := c.voices(ctx, env)
		if response == nil || response.StatusCode != http.StatusForbidden || attempt > 0 || c.correctClock(response) != nil {
			return voices, err
		}
	}
}

// voices reads the voice list once, and returns the reply when the service answered.
func (c *Client) voices(ctx context.Context, env httpx.Env) ([]Voice, *http.Response, error) {
	query := url.Values{}
	query.Set("trustedclienttoken", trustedClientToken)
	query.Set("Sec-MS-GEC", secMSGEC(c.now()))
	query.Set("Sec-MS-GEC-Version", tokenVersion)
	bounded, cancel := context.WithTimeout(ctx, connectTimeout)
	defer cancel()
	request, err := http.NewRequestWithContext(bounded, http.MethodGet, VoicesEndpoint+"?"+query.Encode(), nil)
	if err != nil {
		return nil, nil, err
	}
	request.Header.Set("User-Agent", userAgent)
	request.Header.Set("Accept", "*/*")
	request.Header.Set("Accept-Language", "en-US,en;q=0.9")
	request.Header.Set("Cookie", "muid="+strings.ToUpper(strs.Random(16))+";")
	response, err := httpx.Client(env, connectTimeout).Do(request)
	if err != nil {
		return nil, nil, fmt.Errorf("Edge's voice list could not be read: %w", err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return nil, response, fmt.Errorf("Edge answered the list of its voices with HTTP %d", response.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(response.Body, 8<<20))
	if err != nil {
		return nil, response, err
	}
	var voices []Voice
	if err := json.Unmarshal(body, &voices); err != nil {
		return nil, response, listing.Unexpected("Edge", VoicesEndpoint, string(body))
	}
	for _, voice := range voices {
		if voice.ShortName == "" || voice.Name == "" {
			var reply any
			json.Unmarshal(body, &reply)
			return nil, response, listing.Unexpected("Edge", VoicesEndpoint, reply)
		}
	}
	return voices, response, nil
}
