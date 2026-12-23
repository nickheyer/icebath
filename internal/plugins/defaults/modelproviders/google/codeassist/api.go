package codeassist

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/credentials"
	"github.com/lotekrelay/icebath/v2/pkg/httpx"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Timeout for a single Code Assist setup or quota API request.
const callWait = 30 * time.Second

// assistVersion matches a Code Assist API version segment such as v1internal or v1alpha, compiled on first use.
var assistVersion = sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(`(?i)^v\d+(?:alpha|beta|internal)?\d*$`) })

// Base normalizes a Code Assist base URL, using Google's Code Assist host when address is empty and appending /v1internal when the
// address names no API version.
func Base(address string) string {
	trimmed := strings.TrimRight(strings.TrimSpace(address), "/")
	if trimmed == "" {
		trimmed = "https://cloudcode-pa.googleapis.com"
	}
	if assistVersion().MatchString(trimmed[strings.LastIndex(trimmed, "/")+1:]) {
		return trimmed
	}
	return trimmed + "/v1internal"
}

// API configures requests to Google's Code Assist API for a specific client program.
type API struct {
	// Provider spec name and external program name used in user-facing messages.
	Spec, Program string
	// Base API URL including version, such as https://cloudcode-pa.googleapis.com/v1internal.
	Base string
	// Fixed HTTP headers included on every request.
	Headers map[string]string
	// Dynamic header resolver evaluated before applying fixed headers.
	RequestHeaders RequestHeaders
	// Client metadata sent in setup request payloads.
	Metadata map[string]any
	// Optional mode parameter sent to loadCodeAssist.
	LoadMode string
	// Polling interval and max attempts for long-running onboarding operations (0 means unlimited).
	PollEvery time.Duration
	Polls     int
	// Plain uses HTTP/1.1 with only explicit, Authorization, and Content-Type headers.
	Plain bool
}

// Refusal represents an error response from Google's Code Assist API.
type Refusal struct {
	Status  int
	Message string
	Reason  string
	// Verification or appeal URL extracted from error details.
	Link string
}

func (r *Refusal) Error() string {
	text := fmt.Sprintf("Google Code Assist API returned HTTP %d", r.Status)
	if r.Message != "" {
		text += ": " + strs.Sentence(r.Message)
	} else {
		text += "."
	}
	return text
}

// call invokes a Code Assist RPC method via POST, or polls an operation path via GET when method starts with "/".
func (a API) call(ctx context.Context, env httpx.Env, token, method string, body any) (map[string]any, error) {
	header := requestHeaders(ctx, env, a.RequestHeaders, a.Headers)
	header["Authorization"] = "Bearer " + token
	base := Base(a.Base)
	var reply *credentials.Reply
	var err error
	if strings.HasPrefix(method, "/") {
		reply, err = send(ctx, env, a.Plain, callWait, http.MethodGet, base+method, nil, header)
	} else {
		encoded, marshalErr := json.Marshal(body)
		if marshalErr != nil {
			return nil, marshalErr
		}
		header["Content-Type"] = "application/json"
		reply, err = send(ctx, env, a.Plain, callWait, http.MethodPost, base+":"+method, encoded, header)
	}
	if err != nil {
		return nil, err
	}
	payload, decodeErr := reply.JSON()
	if reply.Status != http.StatusOK {
		return nil, refusalOf(reply.Status, payload, reply.Text())
	}
	if decodeErr != nil {
		return nil, fmt.Errorf("failed to decode Google Code Assist API response: %w", decodeErr)
	}
	// Google RPC errors can be returned inside an HTTP 200 body.
	if object, ok := payload["error"].(map[string]any); ok && len(object) > 0 {
		return nil, refusalOf(http.StatusOK, payload, reply.Text())
	}
	return payload, nil
}

// refusalOf parses a Google RPC error payload into a Refusal.
func refusalOf(status int, payload map[string]any, text string) *Refusal {
	object, _ := payload["error"].(map[string]any)
	refusal := &Refusal{Status: status, Message: strs.Filled(credentials.Text(object["message"]), strs.Head(text, 400))}
	if code, ok := object["code"].(float64); ok && status == http.StatusOK {
		refusal.Status = int(code)
	}
	list, _ := object["details"].([]any)
	for _, raw := range list {
		detail, _ := raw.(map[string]any)
		kind := credentials.Text(detail["@type"])
		switch {
		case strings.HasSuffix(kind, "google.rpc.ErrorInfo"):
			refusal.Reason = cmp.Or(refusal.Reason, credentials.Text(detail["reason"]))
			metadata, _ := detail["metadata"].(map[string]any)
			for _, key := range []string{"validation_link", "validation_url", "appeal_url"} {
				refusal.Link = cmp.Or(refusal.Link, credentials.Text(metadata[key]))
			}
		case strings.HasSuffix(kind, "google.rpc.Help"):
			links, _ := detail["links"].([]any)
			for _, l := range links {
				link, _ := l.(map[string]any)
				refusal.Link = cmp.Or(refusal.Link, credentials.Text(link["url"]))
			}
		}
	}
	return refusal
}

// Tier describes a Code Assist service tier returned by loadCodeAssist.
type Tier struct {
	ID, Name    string
	Default     bool
	UserProject bool
	// Available AI credits keyed by credit type.
	Credits map[string]string
	// Ineligibility reason and verification URL when the account cannot join this tier.
	ReasonCode, Reason, ValidationURL string
}

// Load contains the parsed response from loadCodeAssist.
type Load struct {
	Current, Paid *Tier
	Allowed       []Tier
	Ineligible    []Tier
	// Assigned Code Assist project ID, or empty if none.
	Project string
	// Validation error if the requested project cannot be used.
	ProjectError string
	// Alternate API endpoint returned for subsequent setup calls.
	Endpoint string
}

// tierOf parses a tier object from loadCodeAssist.
func tierOf(raw any) (Tier, bool) {
	object, ok := raw.(map[string]any)
	if !ok || len(object) == 0 {
		return Tier{}, false
	}
	tier := Tier{ID: credentials.Text(object["id"]), Name: credentials.Text(object["name"]), ReasonCode: credentials.Text(object["reasonCode"]),
		Reason: credentials.Text(object["reasonMessage"]), ValidationURL: credentials.Text(object["validationUrl"])}
	tier.ID = cmp.Or(tier.ID, credentials.Text(object["tierId"]))
	tier.Name = cmp.Or(tier.Name, credentials.Text(object["tierName"]))
	tier.Default, _ = object["isDefault"].(bool)
	tier.UserProject, _ = object["userDefinedCloudaicompanionProject"].(bool)
	credits, _ := object["availableCredits"].([]any)
	for _, raw := range credits {
		credit, _ := raw.(map[string]any)
		kind := credentials.Text(credit["creditType"])
		if kind == "" {
			continue
		}
		if tier.Credits == nil {
			tier.Credits = map[string]string{}
		}
		tier.Credits[kind] = fmt.Sprint(credit["creditAmount"])
	}
	return tier, true
}

// projectOf extracts a project ID from known payload fields and strips any "projects/" prefix.
func projectOf(payload map[string]any) string {
	for _, key := range []string{"cloudaicompanionProject", "cloudaicompanion_project", "projectId", "project"} {
		var id string
		switch value := payload[key].(type) {
		case string:
			id = value
		case map[string]any:
			id = credentials.Text(value["id"])
		}
		if id = strings.TrimPrefix(strings.TrimSpace(id), "projects/"); id != "" {
			return id
		}
	}
	return ""
}

// LoadCodeAssist fetches the account's Code Assist tiers and project status.
func (a API) LoadCodeAssist(ctx context.Context, env httpx.Env, token, project string) (Load, error) {
	metadata := map[string]any{}
	for key, value := range a.Metadata {
		metadata[key] = value
	}
	body := map[string]any{"metadata": metadata}
	if project != "" {
		body["cloudaicompanionProject"] = project
		if _, says := a.Metadata["pluginType"]; says {
			metadata["duetProject"] = project
		}
	}
	if a.LoadMode != "" {
		body["mode"] = a.LoadMode
	}
	payload, err := a.call(ctx, env, token, "loadCodeAssist", body)
	if err != nil {
		return Load{}, err
	}
	var load Load
	if tier, ok := tierOf(payload["currentTier"]); ok {
		load.Current = &tier
	}
	if tier, ok := tierOf(payload["paidTier"]); ok {
		load.Paid = &tier
	}
	for _, key := range []string{"allowedTiers", "ineligibleTiers"} {
		list, _ := payload[key].([]any)
		for _, raw := range list {
			if tier, ok := tierOf(raw); ok {
				if key == "allowedTiers" {
					load.Allowed = append(load.Allowed, tier)
				} else {
					load.Ineligible = append(load.Ineligible, tier)
				}
			}
		}
	}
	load.Project = projectOf(payload)
	switch problem := payload["projectValidationError"].(type) {
	case string:
		load.ProjectError = strings.TrimSpace(problem)
	case map[string]any:
		load.ProjectError = strs.Filled(credentials.Text(problem["message"]), credentials.Text(problem["reason"]))
	}
	load.Endpoint = strs.Filled(credentials.Text(payload["endpointUrl"]), credentials.Text(payload["endpoint_url"]))
	return load, nil
}

// Onboard provisions the account in the given tier and optional project, polling until completion.
func (a API) Onboard(ctx context.Context, env httpx.Env, token, tier, project string) (string, error) {
	metadata := map[string]any{}
	for key, value := range a.Metadata {
		metadata[key] = value
	}
	body := map[string]any{"tierId": tier, "metadata": metadata}
	if project != "" {
		body["cloudaicompanionProject"] = project
		if _, says := a.Metadata["pluginType"]; says {
			metadata["duetProject"] = project
		}
	}
	operation, err := a.call(ctx, env, token, "onboardUser", body)
	if err != nil {
		return "", err
	}
	every := cmp.Or(a.PollEvery, 5*time.Second)
	for polls := 0; ; polls++ {
		if done, _ := operation["done"].(bool); done {
			response, _ := operation["response"].(map[string]any)
			return projectOf(response), nil
		}
		name := credentials.Text(operation["name"])
		if name == "" {
			// Synchronous response without an operation name.
			return projectOf(operation), nil
		}
		if a.Polls > 0 && polls >= a.Polls {
			return "", fmt.Errorf("timed out waiting for Google Code Assist setup to complete; try again shortly")
		}
		if err := credentials.Sleep(ctx, every); err != nil {
			return "", err
		}
		if operation, err = a.call(ctx, env, token, "/"+strings.TrimPrefix(name, "/"), nil); err != nil {
			return "", err
		}
	}
}

// Bucket represents a single model quota bucket returned by retrieveUserQuota.
type Bucket struct {
	Model string
	// Remaining fraction (0 to 1) and optional raw remaining amount.
	Remaining float64
	Amount    string
	Resets    time.Time
	// Unit counted by this bucket, such as REQUESTS.
	Counts string
}

// Quota retrieves per-model usage buckets for the account's project.
func (a API) Quota(ctx context.Context, env httpx.Env, token, project string) ([]Bucket, error) {
	payload, err := a.call(ctx, env, token, "retrieveUserQuota", map[string]any{"project": project})
	if err != nil {
		return nil, err
	}
	list, _ := payload["buckets"].([]any)
	var buckets []Bucket
	for _, raw := range list {
		object, _ := raw.(map[string]any)
		fraction, stated := object["remainingFraction"].(float64)
		model := credentials.Text(object["modelId"])
		if !stated || model == "" {
			continue
		}
		bucket := Bucket{Model: model, Remaining: min(max(fraction, 0), 1), Counts: credentials.Text(object["tokenType"])}
		if amount, ok := object["remainingAmount"]; ok && amount != nil {
			bucket.Amount = fmt.Sprint(amount)
		}
		if at, err := time.Parse(time.RFC3339, credentials.Text(object["resetTime"])); err == nil {
			bucket.Resets = at
		}
		buckets = append(buckets, bucket)
	}
	return buckets, nil
}

// AvailableModels calls fetchAvailableModels for the given project.
func (a API) AvailableModels(ctx context.Context, env httpx.Env, token, project string) (map[string]any, error) {
	body := map[string]any{}
	if project != "" {
		body["project"] = project
	}
	return a.call(ctx, env, token, "fetchAvailableModels", body)
}
