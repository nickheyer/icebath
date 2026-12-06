package codeassist

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/nickheyer/icebath/v2/internal/credentials"
	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/pkg/httpx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Longest one call of the Code Assist API that sets an account up or reads its limits takes
const callWait = 30 * time.Second

// Google's Code Assist API as one program calls it
type API struct {
	// Kind of provider it serves, by the name of its spec, and the program whose calls these are, as messages name it
	Spec, Program string
	// Address of the API with its version, such as https://cloudcode-pa.googleapis.com/v1internal
	Base string
	// Headers each call carries besides its bearer and content type, such as the program's user agent
	Headers map[string]string
	// Headers resolved for each call, before the fixed headers above
	RequestHeaders RequestHeaders
	// What the program says of itself in the metadata of a setup call
	Metadata map[string]any
	// Mode the setup asks of loadCodeAssist, empty for none
	LoadMode string
	// How often an onboarding still under way is asked after, and how many times; 0 times for no limit
	PollEvery time.Duration
	Polls     int
	// Calls as the program's own client does, over HTTP/1.1 alone with only its content type, its bearer and its headers
	Plain bool
}

// Error of a call of the API: its status and what Google said, with the reason and links its details give
type Refusal struct {
	Status  int
	Message string
	Reason  string
	// Link of a verification Google asks for, of an appeal of a suspension
	Link string
}

func (r *Refusal) Error() string {
	text := fmt.Sprintf("Google's Code Assist API answered with HTTP status %d", r.Status)
	if r.Message != "" {
		text += ": " + strs.Sentence(r.Message)
	} else {
		text += "."
	}
	return text
}

// call posts a body to a method of the API, or gets an operation when method names one by its path, and reads its answer
func (a API) call(ctx context.Context, env httpx.Env, token, method string, body any) (map[string]any, error) {
	header := requestHeaders(ctx, env, a.RequestHeaders, a.Headers)
	header["Authorization"] = "Bearer " + token
	base := provider.AssistBase(a.Base)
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
		return nil, fmt.Errorf("Google's Code Assist API gave an answer that can't be read: %w", decodeErr)
	}
	// An RPC error can come back inside a 200
	if object, ok := payload["error"].(map[string]any); ok && len(object) > 0 {
		return nil, refusalOf(http.StatusOK, payload, reply.Text())
	}
	return payload, nil
}

// refusalOf reads a Google error object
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

// One tier of Code Assist an account is in, may join or can't join
type Tier struct {
	ID, Name    string
	Default     bool
	UserProject bool
	// AI credits the tier holds, by credit type
	Credits map[string]string
	// Why the account can't join it and where to fix that, for a tier it can't join
	ReasonCode, Reason, ValidationURL string
}

// What loadCodeAssist says of an account
type Load struct {
	Current, Paid *Tier
	Allowed       []Tier
	Ineligible    []Tier
	// Project the account's Code Assist is in, empty for none yet
	Project string
	// Why the project asked for can't be used, empty when nothing is wrong with it
	ProjectError string
	// Address the API asks the account's setup calls to go to, empty for the one called
	Endpoint string
}

// tierOf reads a tier of loadCodeAssist's answer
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

// projectOf reads a project as Code Assist gives one: an id, or an object with one, under any of its names, without a projects/ prefix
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

// LoadCodeAssist asks what the account's Code Assist is: its tiers and its project, for the project given when it names one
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

// Onboard puts the account in the tier, in the project given when it names one, waiting for Google's operation to finish, and gives the
// project Code Assist then has for it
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
			// An answer that is no operation is the onboarding's own
			return projectOf(operation), nil
		}
		if a.Polls > 0 && polls >= a.Polls {
			return "", fmt.Errorf("Google did not finish setting up Code Assist for the account in time. Try again in a moment.")
		}
		if err := credentials.Sleep(ctx, every); err != nil {
			return "", err
		}
		if operation, err = a.call(ctx, env, token, "/"+strings.TrimPrefix(name, "/"), nil); err != nil {
			return "", err
		}
	}
}

// One quota of an account: how much of it is left and when it resets, for a model or for all of them
type Bucket struct {
	Model string
	// Share of the quota left, 0 to 1, and the amount left when Google says it
	Remaining float64
	Amount    string
	Resets    time.Time
	// What the quota counts, such as REQUESTS
	Counts string
}

// Quota reads the account's quotas in the project as retrieveUserQuota gives them, one for each model it limits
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

// AvailableModels reads the models the account may use in the project as fetchAvailableModels gives them, with their limits and quotas
func (a API) AvailableModels(ctx context.Context, env httpx.Env, token, project string) (map[string]any, error) {
	body := map[string]any{}
	if project != "" {
		body["project"] = project
	}
	return a.call(ctx, env, token, "fetchAvailableModels", body)
}
