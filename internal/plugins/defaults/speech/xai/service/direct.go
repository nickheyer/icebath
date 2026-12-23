package service

import (
	"context"
	"strings"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/speech/xai/config"
	"github.com/lotekrelay/icebath/v2/internal/speech"
	"github.com/lotekrelay/icebath/v2/internal/web"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// wireHearing is a multipart POST of the recording to {base}/stt with a bearer key.
const wireHearing = "xai-stt"

// direct resolves xAI speech to text for a client calling the service itself. Only an API key goes to the client: a Grok sign-in token is
// refreshed on the server and would leave the client failing at its first expiry.
func direct(_ context.Context, job *speech.Job) speech.Route {
	apiKey := job.Getenv(config.KeyEnv)
	if apiKey == "" {
		return speech.Relay("xAI is signed in on the server, or has no API key.")
	}
	bearer := web.Bearer{Key: apiKey, BaseURL: strings.TrimRight(strs.Filled(job.Getenv("XAI_BASE_URL"), config.DefaultBase), "/")}
	route := speech.Route{Direct: true, Wire: wireHearing, BaseURL: address(job, bearer), Key: apiKey, Model: job.Text(config.STTModel, ""),
		Language: job.Text(config.STTLanguage, ""), Timeout: 120 * time.Second, Extra: map[string]string{}}
	if job.Config.GetBool(config.Format) {
		route.Extra["format"] = "true"
	}
	if job.Config.GetBool(config.Diarize) {
		route.Extra["diarize"] = "true"
	}
	return route
}

// credential returns xAI bearer credentials, preferring the API key when preferKey is true and refreshing a sign-in token outside status
// surveys.
func credential(job *speech.Job, preferKey bool) (web.Bearer, bool) {
	ctx, accounts := job.Accounts()
	if accounts.Reading {
		return web.ViewBorrowed(accounts.Providers, accounts.Credentials, job.Config, config.Lender, preferKey)
	}
	return web.Borrow(ctx, accounts.Providers, accounts.Credentials, job.Config, config.Lender, preferKey)
}

// renew refreshes the profile's Grok sign-in credentials after an authentication failure.
func renew(ctx context.Context, job *speech.Job) error {
	_, accounts := job.Accounts()
	return web.RenewBorrowed(ctx, accounts.Providers, accounts.Credentials, job.Config, config.Lender)
}
