package codeassist

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/nickheyer/icebath/v2/pkg/httpx"
)

// Tiers of Code Assist that Google names in every client
const (
	FreeTier     = "free-tier"
	LegacyTier   = "legacy-tier"
	StandardTier = "standard-tier"
)

// How a program sets an account up
type Rules struct {
	// Onboards the free tier without a project, as Gemini CLI does, since Google refuses one there
	FreeWithoutProject bool
	// Projects Google gives that stand for none
	Placeholders []string
	// Tier an account joins when Google offers it none first: the legacy tier, in which the user names the project, for an empty one
	Fallback string
}

// What the setup of an account found: the project its requests are made for, its tier, and the plan it is on as Google names it
type Account struct {
	Project string
	Tier    string
	// Name of the account's tier, and of the paid plan it is on, such as Google AI Ultra
	TierName, Plan string
	// AI credits the plan holds, by credit type
	Credits map[string]string
}

// Failure of a setup that only the user can fix, in words that say how
type SetupError struct {
	Message string
	// Link where the user fixes it, such as a page that verifies the account
	Link string
	Err  error
}

func (e *SetupError) Error() string { return e.Message }

func (e *SetupError) Unwrap() error { return e.Err }

// Setup finds the account's Code Assist project and tier, onboarding it when it has none yet, as the program does: in the project the
// user asked for when they asked for one
func (a API) Setup(ctx context.Context, env httpx.Env, token, wanted string, rules Rules) (Account, error) {
	wanted = strings.TrimSpace(wanted)
	if wanted != "" && strings.Trim(wanted, "0123456789") == "" {
		return Account{}, &SetupError{Message: fmt.Sprintf("The Google Cloud project %q is a project number. Give its project ID instead, such as "+
			"my-project-123.", wanted)}
	}
	load, err := a.LoadCodeAssist(ctx, env, token, wanted)
	if err != nil {
		return Account{}, a.setupFailure(err)
	}
	if load.ProjectError != "" {
		return Account{}, &SetupError{Message: "Google refused the project for Code Assist: " + strings.TrimSuffix(load.ProjectError, ".") + "."}
	}
	if load.Current == nil {
		if invalid := validation(load); invalid != nil {
			return Account{}, invalid
		}
	}
	account := Account{Project: cmp.Or(load.Project, wanted)}
	if load.Current != nil {
		account.Tier, account.TierName = load.Current.ID, load.Current.Name
	} else {
		tier := onboardTier(load, rules.Fallback)
		project := wanted
		if tier.ID == FreeTier && rules.FreeWithoutProject {
			project = ""
		}
		setup := a
		if endpoint := safeEndpoint(load.Endpoint); endpoint != "" {
			setup.Base = endpoint
		}
		onboarded, err := setup.Onboard(ctx, env, token, tier.ID, project)
		if err != nil {
			return Account{}, a.setupFailure(err)
		}
		account.Project, account.Tier, account.TierName = cmp.Or(onboarded, wanted), tier.ID, tier.Name
	}
	if slices.Contains(rules.Placeholders, account.Project) {
		account.Project = wanted
	}
	if account.Project == "" {
		return Account{}, a.ineligible(load)
	}
	paid := load.Paid
	// The plan of an account is only said once the project asked about is its own
	if paid == nil && account.Project != wanted {
		if again, err := a.LoadCodeAssist(ctx, env, token, account.Project); err == nil {
			paid = again.Paid
			if account.TierName == "" && again.Current != nil {
				account.Tier, account.TierName = cmp.Or(account.Tier, again.Current.ID), again.Current.Name
			}
		}
	}
	if paid != nil {
		account.Tier, account.Plan, account.Credits = cmp.Or(paid.ID, account.Tier), paid.Name, paid.Credits
	}
	account.Plan = cmp.Or(account.Plan, account.TierName)
	return account, nil
}

// The tier an account without one joins: the one Google offers it first, else the program's fallback, else the legacy tier, in which the
// user names the project
func onboardTier(load Load, fallback string) Tier {
	for _, tier := range load.Allowed {
		if tier.Default {
			return tier
		}
	}
	if fallback != "" && fallback != LegacyTier {
		return Tier{ID: fallback}
	}
	return Tier{ID: LegacyTier, UserProject: true}
}

// Error of an account Google asks to verify first, nil for any other
func validation(load Load) *SetupError {
	for _, tier := range load.Ineligible {
		if tier.ReasonCode == "VALIDATION_REQUIRED" && tier.ValidationURL != "" {
			return &SetupError{Message: "Google asks you to verify this account before it serves it: " + strings.TrimSuffix(cmp.Or(tier.Reason,
				"account validation required"), ".") + ". Open " + tier.ValidationURL + ", finish there, then sign in again.", Link: tier.ValidationURL}
		}
	}
	return nil
}

// Error of an account that has no project and can't be given one: the reasons Google gives for each tier it can't join, or that it needs a
// project of the user's own
func (a API) ineligible(load Load) error {
	var reasons []string
	for _, tier := range load.Ineligible {
		if reason := strings.TrimSuffix(strings.TrimSpace(tier.Reason), "."); reason != "" && !slices.Contains(reasons, reason) {
			reasons = append(reasons, reason)
		}
	}
	text := "This account needs a Google Cloud project of your own for Code Assist. Set the provider's Project setting to its project ID, " +
		"then sign in again."
	if len(reasons) > 0 {
		text = "Google won't serve this account through " + a.Program + ": " + strings.Join(reasons, "; ") + ". If it is a Google Workspace or " +
			"Google Cloud account, set the provider's Project setting to your project ID, then sign in again."
	}
	return &SetupError{Message: text}
}

// setupFailure words a refused setup call: an account Google asks to verify, one whose access Google turned off, or the call's own failure
func (a API) setupFailure(err error) error {
	var refusal *Refusal
	if !errors.As(err, &refusal) {
		return err
	}
	switch refusal.Reason {
	case "VALIDATION_REQUIRED":
		text := "Google asks you to verify this account before it serves it."
		if refusal.Link != "" {
			text += " Open " + refusal.Link + ", finish there, then sign in again."
		}
		return &SetupError{Message: text, Link: refusal.Link, Err: err}
	case "TOS_VIOLATION":
		text := "Google has turned off " + a.Program + " for this account, saying its terms of service were broken."
		if refusal.Link != "" {
			text += " Google takes appeals at " + refusal.Link + "."
		}
		return &SetupError{Message: text, Link: refusal.Link, Err: err}
	}
	if refusal.Status == 403 && strings.Contains(strings.ToLower(refusal.Message), "has not been used in project") {
		return &SetupError{Message: "Google refused the project, because the Gemini for Google Cloud API isn't turned on in it. Turn it on in the " +
			"Google Cloud console, or clear the provider's Project setting, then sign in again.", Err: err}
	}
	return fmt.Errorf("Google's Code Assist API refused to set up this account: %w", err)
}

// The address loadCodeAssist asks setup calls to go to, used only when it is Google's own over HTTPS, empty otherwise
func safeEndpoint(address string) string {
	address = strings.TrimRight(strings.TrimSpace(address), "/")
	host, ok := strings.CutPrefix(address, "https://")
	if !ok || host == "" || strings.ContainsAny(host, "/?#@") {
		return ""
	}
	name, port, hasPort := strings.Cut(host, ":")
	if hasPort && port != "443" || !strings.HasSuffix(strings.ToLower(name), ".googleapis.com") {
		return ""
	}
	return "https://" + name
}
