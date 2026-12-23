package codeassist

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/lotekrelay/icebath/v2/pkg/httpx"
)

// Standard Code Assist tier identifiers.
const (
	FreeTier     = "free-tier"
	LegacyTier   = "legacy-tier"
	StandardTier = "standard-tier"
)

// Rules controls provider-specific onboarding behavior during Code Assist setup.
type Rules struct {
	// Onboard the free tier without specifying a project ID (used by Gemini CLI).
	FreeWithoutProject bool
	// Placeholder project IDs treated as unset.
	Placeholders []string
	// Fallback tier ID when no default tier is offered; empty defaults to LegacyTier.
	Fallback string
}

// Account contains the provisioned Code Assist project, tier, and plan details.
type Account struct {
	Project string
	Tier    string
	// Human-readable tier and subscription plan names.
	TierName, Plan string
	// Available AI credits keyed by credit type.
	Credits map[string]string
}

// SetupError is an actionable setup error that requires user intervention.
type SetupError struct {
	Message string
	// Optional URL where the user can resolve the issue (e.g., account verification).
	Link string
	Err  error
}

func (e *SetupError) Error() string { return e.Message }

func (e *SetupError) Unwrap() error { return e.Err }

// Setup resolves or provisions the account's Code Assist project, tier, and plan.
func (a API) Setup(ctx context.Context, env httpx.Env, token, wanted string, rules Rules) (Account, error) {
	wanted = strings.TrimSpace(wanted)
	if wanted != "" && strings.Trim(wanted, "0123456789") == "" {
		return Account{}, &SetupError{Message: fmt.Sprintf("%q is a Google Cloud project number. Provide the project ID instead (for example, "+
			"my-project-123).", wanted)}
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
	// Plan details are only returned when querying with the account's assigned project.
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

// onboardTier selects the tier to onboard: the default allowed tier, the configured fallback, or LegacyTier.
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

// validation returns a SetupError if any ineligible tier requires account verification.
func validation(load Load) *SetupError {
	for _, tier := range load.Ineligible {
		if tier.ReasonCode == "VALIDATION_REQUIRED" && tier.ValidationURL != "" {
			return &SetupError{Message: "Google requires account verification before enabling Code Assist: " + strings.TrimSuffix(cmp.Or(tier.Reason,
				"account validation required"), ".") + ". Open " + tier.ValidationURL + ", finish there, then sign in again.", Link: tier.ValidationURL}
		}
	}
	return nil
}

// ineligible builds an error explaining why the account could not be provisioned with a Code Assist project.
func (a API) ineligible(load Load) error {
	var reasons []string
	for _, tier := range load.Ineligible {
		if reason := strings.TrimSuffix(strings.TrimSpace(tier.Reason), "."); reason != "" && !slices.Contains(reasons, reason) {
			reasons = append(reasons, reason)
		}
	}
	text := "This account requires your own Google Cloud project for Code Assist. Set the provider's Project setting to your project ID " +
		"and sign in again."
	if len(reasons) > 0 {
		text = "Google cannot enable " + a.Program + " for this account: " + strings.Join(reasons, "; ") + ". For Google Workspace or " +
			"Google Cloud accounts, set the provider's Project setting to your project ID and sign in again."
	}
	return &SetupError{Message: text}
}

// setupFailure translates API refusal errors into actionable SetupError messages when possible.
func (a API) setupFailure(err error) error {
	var refusal *Refusal
	if !errors.As(err, &refusal) {
		return err
	}
	switch refusal.Reason {
	case "VALIDATION_REQUIRED":
		text := "Google requires account verification before enabling Code Assist."
		if refusal.Link != "" {
			text += " Open " + refusal.Link + ", finish there, then sign in again."
		}
		return &SetupError{Message: text, Link: refusal.Link, Err: err}
	case "TOS_VIOLATION":
		text := "Google has disabled " + a.Program + " for this account due to a terms-of-service violation."
		if refusal.Link != "" {
			text += " Submit an appeal at " + refusal.Link + "."
		}
		return &SetupError{Message: text, Link: refusal.Link, Err: err}
	}
	if refusal.Status == 403 && strings.Contains(strings.ToLower(refusal.Message), "has not been used in project") {
		return &SetupError{Message: "The Gemini for Google Cloud API is not enabled in this project. Enable it in the " +
			"Google Cloud console or clear the provider's Project setting, then sign in again.", Err: err}
	}
	return fmt.Errorf("Google Code Assist setup failed: %w", err)
}

// safeEndpoint validates an alternate endpoint URL, allowing only HTTPS *.googleapis.com hosts.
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
